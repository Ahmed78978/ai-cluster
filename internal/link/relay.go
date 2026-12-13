package link

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"
)

func (relay RelayConfig) endpoint() (*url.URL, error) {
	base, err := parseEndpoint(relay.URL)
	if err != nil {
		return nil, fmt.Errorf("relay URL: %w", err)
	}
	if base.Scheme != "wss" && (base.Scheme != "ws" || !loopback(base.Hostname())) {
		return nil, errors.New("relay URL requires wss, except ws on loopback")
	}
	if err := validateToken(relay.Token); err != nil {
		return nil, err
	}
	return base, nil
}

func validateToken(token string) error {
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return errors.New("relay token must be nonempty and contain no whitespace")
	}
	return nil
}

func newRelayClient(plaintext bool) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}},
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 5 * time.Second,
		IdleConnTimeout:       30 * time.Second,
	}
	if plaintext {
		transport.Proxy = nil
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			if !conn.RemoteAddr().(*net.TCPAddr).IP.IsLoopback() {
				_ = conn.Close()
				return nil, errors.New("plaintext relay resolved outside loopback")
			}
			return conn, nil
		}
	}
	return &http.Client{Transport: transport, CheckRedirect: noRedirect}
}

func (relay RelayConfig) dial(handshake, lifetime context.Context, client *http.Client, base *url.URL, operation, worker string) (net.Conn, error) {
	socket, _, err := websocket.Dial(handshake, base.JoinPath("v1", operation, worker).String(), &websocket.DialOptions{
		HTTPClient: client,
		HTTPHeader: http.Header{"Authorization": {"Bearer " + relay.Token}},
	})
	if err != nil {
		return nil, err
	}
	return streamWebSocket(lifetime, socket), nil
}

type relayState struct {
	ctx     context.Context
	token   string
	mu      sync.Mutex
	workers map[string]*yamux.Session
}

// ServeRelay accepts worker sessions and forwards streams addressed to those
// workers. The cluster TLS session stays between controller and worker.
func ServeRelay(ctx context.Context, listen, token, certFile, keyFile string) error {
	if err := validateToken(token); err != nil {
		return err
	}
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("relay listen address: %w", err)
	}
	var config *tls.Config
	switch {
	case certFile != "" && keyFile != "":
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return fmt.Errorf("load relay TLS key pair: %w", err)
		}
		config = &tls.Config{
			MinVersion:   tls.VersionTLS12,
			NextProtos:   []string{"http/1.1"},
			Certificates: []tls.Certificate{cert},
		}
	case certFile != "" || keyFile != "":
		return errors.New("relay requires both a TLS certificate and key")
	case !loopback(host):
		return errors.New("relay without TLS may listen on loopback only")
	}
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return fmt.Errorf("listen for relay connections: %w", err)
	}
	if config == nil && !listener.Addr().(*net.TCPAddr).IP.IsLoopback() {
		_ = listener.Close()
		return errors.New("relay without TLS resolved outside loopback")
	}
	relay := &relayState{ctx: ctx, token: token, workers: make(map[string]*yamux.Session)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/worker/{worker}", relay.register)
	mux.HandleFunc("GET /v1/connect/{worker}", relay.connect)
	return serveHTTP(ctx, listener, config, mux)
}

func (relay *relayState) authorize(w http.ResponseWriter, r *http.Request, registering bool) (string, bool) {
	name := r.PathValue("worker")
	if !validWorker(name) {
		http.Error(w, "invalid worker ID", http.StatusBadRequest)
		return "", false
	}
	token := relay.token
	if expiry, isInvite := remoteInviteExpiry(name); isInvite {
		now := time.Now()
		if !expiry.After(now) || expiry.Sub(now) > MaxRemoteInviteTTL+time.Minute {
			http.Error(w, "invalid relay credentials", http.StatusUnauthorized)
			return "", false
		}
		if !registering {
			token = remoteInviteToken(relay.token, name)
		}
	}
	auth := r.Header.Values("Authorization")
	if len(auth) != 1 || subtle.ConstantTimeCompare([]byte(auth[0]), []byte("Bearer "+token)) != 1 {
		http.Error(w, "invalid relay credentials", http.StatusUnauthorized)
		return "", false
	}
	return name, true
}

func (relay *relayState) register(w http.ResponseWriter, r *http.Request) {
	name, ok := relay.authorize(w, r, true)
	if !ok {
		return
	}
	relay.mu.Lock()
	_, exists := relay.workers[name]
	if !exists {
		relay.workers[name] = nil
	}
	relay.mu.Unlock()
	if exists {
		http.Error(w, "worker already connected", http.StatusConflict)
		return
	}
	defer func() {
		relay.mu.Lock()
		delete(relay.workers, name)
		relay.mu.Unlock()
	}()

	socket, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	ctx := relay.ctx
	if expiry, isInvite := remoteInviteExpiry(name); isInvite {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, expiry)
		defer cancel()
	}
	// The worker accepts streams; the relay can only open them on this session.
	conn := streamWebSocket(ctx, socket)
	defer conn.Close()
	session, err := yamux.Client(conn, muxConfig())
	if err != nil {
		return
	}
	defer session.Close()
	relay.mu.Lock()
	relay.workers[name] = session
	relay.mu.Unlock()
	select {
	case <-ctx.Done():
	case <-session.CloseChan():
	}
}

func (relay *relayState) connect(w http.ResponseWriter, r *http.Request) {
	name, ok := relay.authorize(w, r, false)
	if !ok {
		return
	}
	relay.mu.Lock()
	session := relay.workers[name]
	relay.mu.Unlock()
	if session == nil {
		http.Error(w, "worker is not connected", http.StatusServiceUnavailable)
		return
	}
	socket, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	conn := streamWebSocket(relay.ctx, socket)
	defer conn.Close()
	stream, err := session.Open()
	if err != nil {
		return
	}
	defer stream.Close()
	done := make(chan error, 2)
	go func() {
		_, err := io.Copy(stream, conn)
		done <- err
	}()
	go func() {
		_, err := io.Copy(conn, stream)
		done <- err
	}()
	if err := <-done; err != nil && relay.ctx.Err() == nil {
		slog.Warn("relay stream interrupted", "worker", name, "error", err)
	}
	_ = stream.SetDeadline(time.Now())
	_ = conn.Close()
	<-done
}

func muxConfig() *yamux.Config {
	config := yamux.DefaultConfig()
	config.EnableKeepAlive = true
	config.KeepAliveInterval = 15 * time.Second
	// Ping responses share the data connection. A slow tunneled upload can
	// queue a healthy peer's response behind file data for several seconds.
	config.ConnectionWriteTimeout = 60 * time.Second
	config.StreamOpenTimeout = 30 * time.Second
	config.StreamCloseTimeout = 10 * time.Second
	config.LogOutput = log.Writer()
	return config
}

type webSocketStream struct {
	net.Conn
	socket *websocket.Conn
}

func streamWebSocket(ctx context.Context, socket *websocket.Conn) net.Conn {
	return &webSocketStream{
		Conn:   websocket.NetConn(ctx, socket, websocket.MessageBinary),
		socket: socket,
	}
}

func (conn *webSocketStream) Close() error {
	err := conn.socket.CloseNow()
	_ = conn.Conn.Close()
	return err
}

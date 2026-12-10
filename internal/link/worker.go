package link

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/hashicorp/yamux"
)

// ServeWorker serves the provided HTTP handler over authenticated direct
// connections, the relay, or both. An empty listen address enables relay only.
func ServeWorker(ctx context.Context, id Identity, name, listen string, relay RelayConfig, handler http.Handler) error {
	return ServeWorkerReady(ctx, id, name, listen, relay, handler, func() {})
}

// ServeWorkerReady calls ready once the first route is listening or registered.
func ServeWorkerReady(ctx context.Context, id Identity, name, listen string, relay RelayConfig, handler http.Handler, ready func()) error {
	ready = sync.OnceFunc(ready)
	if !validWorker(name) {
		return fmt.Errorf("invalid worker ID %q", name)
	}
	if handler == nil {
		return errors.New("worker HTTP handler is required")
	}
	cert, roots, err := parseIdentity(id)
	if err != nil {
		return err
	}
	if err := cert.Leaf.VerifyHostname(name); err != nil {
		return fmt.Errorf("worker identity: %w", err)
	}
	config := &tls.Config{
		MinVersion:   tls.VersionTLS12,
		NextProtos:   []string{"http/1.1"},
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    roots,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.VerifiedChains) == 0 || state.VerifiedChains[0][0].Subject.CommonName != controllerName {
				return errors.New("client does not have the cluster controller identity")
			}
			return nil
		},
	}
	var relayURL *url.URL
	if relay.URL != "" {
		relayURL, err = relay.endpoint()
		if err != nil {
			return err
		}
	}
	if listen == "" {
		if relayURL == nil {
			return errors.New("worker requires a listen address or relay URL")
		}
		runWorkerRelay(ctx, name, relay, relayURL, config, handler, ready)
		return nil
	}

	if relayURL != nil {
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			runWorkerRelay(runCtx, name, relay, relayURL, config, handler, ready)
		}()
		defer func() {
			cancel()
			<-done
		}()
	}
	runWorkerDirect(ctx, listen, config, handler, ready)
	return nil
}

func runWorkerDirect(ctx context.Context, listen string, config *tls.Config, handler http.Handler, ready func()) {
	var listenerConfig net.ListenConfig
	backoff := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		listener, err := listenerConfig.Listen(ctx, "tcp", listen)
		if err == nil {
			ready()
			err = serveHTTP(ctx, listener, config, handler)
		}
		if ctx.Err() != nil || err == nil {
			return
		}
		slog.Warn("worker direct listener unavailable", "listen", listen, "error", err)
		backoff = waitForNetwork(ctx, start, backoff)
	}
}

func runWorkerRelay(ctx context.Context, name string, relay RelayConfig, base *url.URL, config *tls.Config, handler http.Handler, ready func()) {
	httpClient := newRelayClient(base.Scheme == "ws")
	defer httpClient.CloseIdleConnections()
	backoff := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		handshake, cancel := context.WithTimeout(ctx, 5*time.Second)
		conn, err := relay.dial(handshake, ctx, httpClient, base, "worker", name)
		cancel()
		if err == nil {
			err = serveRelaySession(ctx, conn, config, handler, ready)
		}
		if ctx.Err() != nil {
			return
		}
		slog.Warn("worker relay disconnected", "worker", name, "error", err)
		backoff = waitForNetwork(ctx, start, backoff)
	}
}

func waitForNetwork(ctx context.Context, start time.Time, backoff time.Duration) time.Duration {
	if time.Since(start) >= 30*time.Second {
		backoff = time.Second
	}
	timer := time.NewTimer(backoff + rand.N(backoff/2))
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
	return min(backoff*2, 15*time.Second)
}

func serveRelaySession(ctx context.Context, conn net.Conn, config *tls.Config, handler http.Handler, ready func()) error {
	session, err := yamux.Server(conn, muxConfig())
	if err != nil {
		_ = conn.Close()
		return err
	}
	defer session.Close()
	ready()
	return serveHTTP(ctx, session, config, handler)
}

func serveHTTP(ctx context.Context, listener net.Listener, config *tls.Config, handler http.Handler) error {
	tracked := &trackedListener{Listener: listener, open: make(map[*trackedConn]struct{})}
	defer tracked.Close()
	listener = tracked
	if config != nil {
		listener = tls.NewListener(listener, config)
	}
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       45 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	closed := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(closed)
		_ = server.Close()
	})
	defer func() {
		if !stop() {
			<-closed
		}
	}()
	err := server.Serve(listener)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// HTTP servers don't manage connections after an upgrade. Track their
// underlying connections so stopping a worker or relay closes those, too.
type trackedListener struct {
	net.Listener
	mu   sync.Mutex
	open map[*trackedConn]struct{}
}

func (l *trackedListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	if l.open == nil {
		l.mu.Unlock()
		_ = conn.Close()
		return nil, net.ErrClosed
	}
	tracked := &trackedConn{Conn: conn, listener: l}
	l.open[tracked] = struct{}{}
	l.mu.Unlock()
	return tracked, nil
}

func (l *trackedListener) Close() error {
	l.mu.Lock()
	open := l.open
	l.open = nil
	l.mu.Unlock()
	if open == nil {
		return nil
	}
	err := l.Listener.Close()
	for conn := range open {
		_ = conn.Close()
	}
	return err
}

type trackedConn struct {
	net.Conn
	listener *trackedListener
}

func (c *trackedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	// net/http interrupts a pending read during a WebSocket upgrade. Present
	// yamux's deadline error as temporary, as on a regular socket, so TLS
	// leaves the connection usable after net/http clears the deadline.
	if errors.Is(err, yamux.ErrTimeout) {
		err = os.ErrDeadlineExceeded
	}
	return n, err
}

func (c *trackedConn) Close() error {
	c.listener.mu.Lock()
	delete(c.listener.open, c)
	c.listener.mu.Unlock()
	return c.Conn.Close()
}

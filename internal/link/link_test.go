package link

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestDirectConnectionAndIdentity(t *testing.T) {
	controller, worker := testIdentities(t)
	addr := testAddress(t)
	startServer(t, func(ctx context.Context) error {
		return ServeWorker(ctx, worker, "worker-1", addr, RelayConfig{}, testHandler())
	})
	peer := Peer{ID: "worker-1", Direct: "https://" + addr}
	client := awaitConnection(t, controller, peer, RelayConfig{URL: "wss://unused.example"})
	if client.Route != "direct" {
		t.Fatalf("route = %q, want direct", client.Route)
	}
	upgrade(t, client)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	wrongName := Peer{ID: "worker-2", Direct: peer.Direct}
	if _, err := Connect(ctx, controller, wrongName, RelayConfig{}); err == nil {
		t.Fatal("direct connection accepted a certificate for a different worker")
	}
	if _, err := Connect(ctx, worker, peer, RelayConfig{}); err == nil {
		t.Fatal("worker certificate was accepted as the controller identity")
	}
}

func TestRelayConnectionAndReconnect(t *testing.T) {
	controller, worker := testIdentities(t)
	addr := testAddress(t)
	config := RelayConfig{URL: "ws://" + addr, Token: "test-relay-token"}
	startRelay := func() func() {
		return startServer(t, func(ctx context.Context) error {
			return ServeRelay(ctx, addr, config.Token, "", "")
		})
	}
	stopRelay := startRelay()
	startServer(t, func(ctx context.Context) error {
		return ServeWorker(ctx, worker, "worker-1", "", config, testHandler())
	})

	peer := Peer{ID: "worker-1"}
	client := awaitConnection(t, controller, peer, config)
	if client.Route != "relay" {
		t.Fatalf("route = %q, want relay", client.Route)
	}
	upgrade(t, client)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	wrongToken := RelayConfig{URL: config.URL, Token: "invalid-token"}
	if _, err := Connect(ctx, controller, peer, wrongToken); err == nil {
		t.Fatal("relay accepted an invalid token")
	}
	otherController, _, err := NewCluster()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Connect(ctx, otherController, peer, config); err == nil {
		t.Fatal("relay connection accepted a controller from another cluster")
	}

	client.HTTP.CloseIdleConnections()
	stopRelay()
	startRelay()
	client = awaitConnection(t, controller, peer, config)
	upgrade(t, client)
}

func TestFallbackAfterDirectConnectionFailure(t *testing.T) {
	controller, worker := testIdentities(t)
	addr := testAddress(t)
	config := RelayConfig{URL: "ws://" + addr, Token: "test-relay-token"}
	startServer(t, func(ctx context.Context) error {
		return ServeRelay(ctx, addr, config.Token, "", "")
	})
	startServer(t, func(ctx context.Context) error {
		return ServeWorker(ctx, worker, "worker-1", "", config, testHandler())
	})
	client := awaitConnection(t, controller, Peer{ID: "worker-1", Direct: "https://" + testAddress(t)}, config)
	if client.Route != "relay" {
		t.Fatalf("route = %q, want relay", client.Route)
	}
}

func TestRelayWhileDirectListenerIsUnavailable(t *testing.T) {
	controller, worker := testIdentities(t)
	relayAddr := testAddress(t)
	relay := RelayConfig{URL: "ws://" + relayAddr, Token: "test-relay-token"}
	startServer(t, func(ctx context.Context) error {
		return ServeRelay(ctx, relayAddr, relay.Token, "", "")
	})

	blocked, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = blocked.Close() })
	directAddr := blocked.Addr().String()
	startServer(t, func(ctx context.Context) error {
		return ServeWorker(ctx, worker, "worker-1", directAddr, relay, testHandler())
	})
	peer := Peer{ID: "worker-1", Direct: "https://" + directAddr}
	viaRelay := awaitConnection(t, controller, peer, relay)
	if viaRelay.Route != "relay" {
		t.Fatalf("route = %q while direct port is occupied", viaRelay.Route)
	}
	if err := blocked.Close(); err != nil {
		t.Fatal(err)
	}
	viaDirect := awaitConnection(t, controller, peer, RelayConfig{})
	if viaDirect.Route != "direct" {
		t.Fatalf("route = %q after direct port becomes available", viaDirect.Route)
	}
}

func TestRejectPlaintextRelayOutsideLoopback(t *testing.T) {
	if err := ServeRelay(context.Background(), "0.0.0.0:0", "test", "", ""); err == nil {
		t.Fatal("relay admitted a plaintext listener on all interfaces")
	}
	if _, err := (RelayConfig{URL: "ws://example.test:1234", Token: "test"}).endpoint(); err == nil {
		t.Fatal("relay admitted a non-loopback ws URL")
	}
}

func TestRelayTLSListener(t *testing.T) {
	controller, caKey, err := NewCluster()
	if err != nil {
		t.Fatal(err)
	}
	relayCert, err := NewWorker(controller, caKey, "localhost")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cert := filepath.Join(dir, "cert.pem")
	key := filepath.Join(dir, "key.pem")
	if err := os.WriteFile(cert, []byte(relayCert.Cert), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, []byte(relayCert.Key), 0600); err != nil {
		t.Fatal(err)
	}
	addr := testAddress(t)
	config := RelayConfig{URL: "wss://" + addr, Token: "test-relay-token"}
	startServer(t, func(ctx context.Context) error {
		return ServeRelay(ctx, addr, config.Token, cert, key)
	})
	base, err := config.endpoint()
	if err != nil {
		t.Fatal(err)
	}
	_, roots, err := parseIdentity(relayCert)
	if err != nil {
		t.Fatal(err)
	}
	client := newRelayClient(false)
	defer client.CloseIdleConnections()
	tlsConfig := client.Transport.(*http.Transport).TLSClientConfig
	tlsConfig.RootCAs = roots
	tlsConfig.ServerName = "localhost"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		conn, err := config.dial(ctx, ctx, client, base, "worker", "worker-1")
		if err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("WSS worker registration did not succeed")
}

func testIdentities(t *testing.T) (Identity, Identity) {
	t.Helper()
	controller, key, err := NewCluster()
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewWorker(controller, key, "worker-1")
	if err != nil {
		t.Fatal(err)
	}
	return controller, worker
}

func testAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

func testHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/ping", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /v1/rpc", func(w http.ResponseWriter, r *http.Request) {
		socket, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer socket.CloseNow()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		socket.SetReadLimit(256 << 10)
		kind, data, err := socket.Read(ctx)
		if err == nil {
			_ = socket.Write(ctx, kind, data)
		}
	})
	return mux
}

func startServer(t *testing.T, serve func(context.Context) error) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx) }()
	stopped := false
	stop := func() {
		t.Helper()
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("server returned: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("server did not stop")
		}
	}
	t.Cleanup(stop)
	return stop
}

func awaitConnection(t *testing.T, controller Identity, peer Peer, config RelayConfig) *Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var err error
	for ctx.Err() == nil {
		var client *Client
		client, err = Connect(ctx, controller, peer, config)
		if err == nil {
			t.Cleanup(client.HTTP.CloseIdleConnections)
			return client
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("connect to %s: %v", peer.ID, err)
	return nil
}

func upgrade(t *testing.T, client *Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	endpoint := "wss://" + strings.TrimPrefix(client.BaseURL, "https://") + "/v1/rpc"
	socket, _, err := websocket.Dial(ctx, endpoint, &websocket.DialOptions{HTTPClient: client.HTTP})
	if err != nil {
		t.Fatal(err)
	}
	defer socket.CloseNow()
	socket.SetReadLimit(256 << 10)
	want := bytes.Repeat([]byte{1, 0, 255, 7}, 24<<10)
	if err := socket.Write(ctx, websocket.MessageBinary, want); err != nil {
		t.Fatal(err)
	}
	kind, got, err := socket.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if kind != websocket.MessageBinary || !bytes.Equal(got, want) {
		t.Fatalf("echo returned message kind %v and %d bytes", kind, len(got))
	}
}

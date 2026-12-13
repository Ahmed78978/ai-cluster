package link

import (
	"net"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
)

type pausedRelayConn struct {
	net.Conn
	resume <-chan struct{}
}

func (conn pausedRelayConn) Read(buffer []byte) (int, error) {
	<-conn.resume
	return conn.Conn.Read(buffer)
}

func TestRelaySessionSurvivesUploadBackpressure(t *testing.T) {
	left, right := net.Pipe()
	resume := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	t.Cleanup(release)
	t.Cleanup(func() { _ = left.Close(); _ = right.Close() })
	client, err := yamux.Client(left, muxConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := yamux.Server(pausedRelayConn{Conn: right, resume: resume}, muxConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	// A six-second data backlog used to exceed the five-second safety
	// timeout and destroy every stream on this otherwise healthy session.
	timer := time.AfterFunc(6*time.Second, release)
	defer func() { timer.Stop(); release() }()
	if _, err := client.Ping(); err != nil {
		t.Fatalf("healthy relay session was closed by upload backpressure: %v", err)
	}
	if client.IsClosed() || server.IsClosed() {
		t.Fatal("relay session closed after the backlog cleared")
	}
}

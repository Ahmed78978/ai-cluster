package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"time"
)

const loopback = "127.0.0.1"

// Process owns a single runtime subprocess. Done closes after the child exits
// and its output has been collected.
type Process struct {
	Addr string
	Done <-chan struct{}

	cmd      *exec.Cmd
	waitErr  error
	stopOnce sync.Once
	stopErr  error
}

// Err returns the exit error once Done has closed.
func (p *Process) Err() error {
	select {
	case <-p.Done:
		return p.waitErr
	default:
		return nil
	}
}

// Stop terminates the child and waits until it has been reaped.
func (p *Process) Stop() error {
	p.stopOnce.Do(func() {
		select {
		case <-p.Done:
			return
		default:
		}
		err := p.cmd.Process.Kill()
		if err != nil && !errors.Is(err, os.ErrProcessDone) {
			p.stopErr = err
			return
		}
		<-p.Done
	})
	return p.stopErr
}

// WaitTCP waits for the RPC process to accept a loopback connection.
func (p *Process) WaitTCP(ctx context.Context) error {
	dialer := &net.Dialer{Timeout: 500 * time.Millisecond}
	return p.waitReady(ctx, func() bool {
		conn, err := dialer.DialContext(ctx, "tcp4", p.Addr)
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	})
}

// WaitModel waits until llama-server reports that its model has loaded.
func (p *Process) WaitModel(ctx context.Context) error {
	client := &http.Client{
		Timeout:   time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+p.Addr+"/health", nil)
	if err != nil {
		return err
	}
	return p.waitReady(ctx, func() bool {
		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return false
		}
		var body struct {
			Status string `json:"status"`
		}
		return json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&body) == nil && body.Status == "ok"
	})
}

func (p *Process) waitReady(ctx context.Context, probe func() bool) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-p.Done:
			if err := p.Err(); err != nil {
				return fmt.Errorf("runtime exited before becoming ready: %w", err)
			}
			return errors.New("runtime exited before becoming ready")
		case <-ctx.Done():
			return fmt.Errorf("wait for runtime at %s: %w", p.Addr, ctx.Err())
		default:
		}
		if probe() {
			select {
			case <-p.Done:
				continue
			default:
				return nil
			}
		}
		select {
		case <-p.Done:
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

type processWriter struct {
	writer io.Writer
	mu     *sync.Mutex
}

func (w processWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.writer.Write(data)
}

func startProcess(cmd *exec.Cmd, addr string, stdout, stderr io.Writer) (*Process, error) {
	// Both streams may share a caller-supplied writer.
	var outputMu sync.Mutex
	if stdout != nil {
		cmd.Stdout = processWriter{writer: stdout, mu: &outputMu}
	}
	if stderr != nil {
		cmd.Stderr = processWriter{writer: stderr, mu: &outputMu}
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	done := make(chan struct{})
	p := &Process{Addr: addr, Done: done, cmd: cmd}
	go func() {
		p.waitErr = cmd.Wait()
		close(done)
	}()
	return p, nil
}

package workerupdate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"
)

type workerChild struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	done  chan struct{}
	err   error
}

func startChild(path, readyPath string, opts launchOptions) (*workerChild, error) {
	cmd := exec.Command(path, "worker", "--config", opts.config, "--runtime", opts.runtimeDir,
		"--data", opts.data, "--update-child", "--update-ready", readyPath)
	backgroundChild(cmd)
	cmd.Stdout, cmd.Stderr = opts.stdout, opts.stderr
	// Bound cleanup if a runtime subprocess inherited an output pipe.
	cmd.WaitDelay = 2 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, err
	}
	child := &workerChild{cmd: cmd, stdin: stdin, done: make(chan struct{})}
	go func() {
		child.err = cmd.Wait()
		close(child.done)
	}()
	return child, nil
}

func (c *workerChild) waitReady(ctx context.Context, path, version string, ready, stable time.Duration) error {
	deadline := time.NewTimer(ready)
	defer deadline.Stop()
	poll := time.NewTicker(50 * time.Millisecond)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.done:
			return fmt.Errorf("child exited before readiness: %v", c.err)
		case <-deadline.C:
			return errors.New("child did not report readiness before the timeout")
		case <-poll.C:
			info, err := os.Lstat(path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() || info.Size() > 128 {
				return errors.New("invalid readiness file")
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if len(data) == 0 {
				continue
			}
			if string(data) != version+"\n" {
				return errors.New("child reported an unexpected version")
			}
			return c.waitStable(ctx, stable)
		}
	}
}

func (c *workerChild) waitStable(ctx context.Context, stable time.Duration) error {
	timer := time.NewTimer(stable)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return fmt.Errorf("child exited during the stability window: %v", c.err)
	case <-timer.C:
		select {
		case <-c.done:
			return fmt.Errorf("child exited during the stability window: %v", c.err)
		default:
			return nil
		}
	}
}

func (c *workerChild) wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return c.err
	}
}

func (c *workerChild) stop(grace time.Duration) {
	_ = c.stdin.Close()
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-c.done:
	case <-timer.C:
		_ = c.cmd.Process.Kill()
		<-c.done
	}
}

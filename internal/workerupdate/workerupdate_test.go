package workerupdate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"aicluster/internal/link"
	"aicluster/internal/updatepkg"
)

func TestWorkerUpdates(t *testing.T) {
	dir := t.TempDir()
	bootstrap, binary := buildFixture(t, dir)
	controller, caKey, err := link.NewCluster()
	if err != nil {
		t.Fatal(err)
	}
	newStore := func(t *testing.T) (Store, launchOptions) {
		t.Helper()
		data := t.TempDir()
		return Store{Dir: filepath.Join(data, "updates"), CA: controller.CA, Worker: "test-worker"}, launchOptions{
			data: data, ready: 3 * time.Second, stable: 200 * time.Millisecond, stop: 2 * time.Second,
		}
	}
	approval := func(t *testing.T, version string) updatepkg.Approval {
		t.Helper()
		m := updatepkg.Manifest{
			App: "aicluster", Version: version, OS: runtime.GOOS, Arch: runtime.GOARCH,
			Size: int64(len(binary)), SHA256: fmt.Sprintf("%x", sha256.Sum256(binary)),
		}
		a, err := updatepkg.Sign(m, "test-worker", controller.CA, caKey)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}

	t.Run("activates a staged update and reaps the child", func(t *testing.T) {
		store, opts := newStore(t)
		stop := startSupervisor(t, store, bootstrap, opts)
		awaitFile(t, filepath.Join(opts.data, "started-1.0.0"))
		if err := store.Stage(context.Background(), "1.0.0", approval(t, "1.1.0"), bytes.NewReader(binary)); err != nil {
			t.Fatal(err)
		}
		assertStatus(t, store, "1.1.0", "1.0.0", "")
		if err := os.WriteFile(filepath.Join(opts.data, "activate"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		assertStatus(t, store, "", "1.1.0", "")
		stop()
		awaitFile(t, filepath.Join(opts.data, "stopped-1.1.0"))

		if err := os.Remove(filepath.Join(opts.data, "started-1.1.0")); err != nil {
			t.Fatal(err)
		}
		startSupervisor(t, store, bootstrap, opts)
		awaitFile(t, filepath.Join(opts.data, "started-1.1.0"))
	})

	t.Run("rolls back the trial and clears failure on restage", func(t *testing.T) {
		store, opts := newStore(t)
		opts.config = "wrong-version"
		if err := store.Stage(context.Background(), "1.0.0", approval(t, "1.1.0"), bytes.NewReader(binary)); err != nil {
			t.Fatal(err)
		}
		startSupervisor(t, store, bootstrap, opts)
		assertStatus(t, store, "", "1.0.0", "1.1.0 rolled back: child reported an unexpected version")
		awaitFile(t, filepath.Join(opts.data, "started-1.0.0"))
		if err := store.Stage(context.Background(), "1.0.0", approval(t, "1.1.0"), bytes.NewReader(binary)); err != nil {
			t.Fatal(err)
		}
		assertStatus(t, store, "1.1.0", "1.0.0", "")
	})

	t.Run("rejects a tampered staged binary", func(t *testing.T) {
		store, opts := newStore(t)
		a := approval(t, "1.1.0")
		if err := store.Stage(context.Background(), "1.0.0", a, bytes.NewReader(binary)); err != nil {
			t.Fatal(err)
		}
		path := store.slot(a)
		if err := os.Chmod(path, 0700); err != nil {
			t.Fatal(err)
		}
		tampered := bytes.Clone(binary)
		tampered[len(tampered)-1] ^= 1
		if err := os.WriteFile(path, tampered, 0700); err != nil {
			t.Fatal(err)
		}
		startSupervisor(t, store, bootstrap, opts)
		assertStatus(t, store, "", "1.0.0", "SHA-256 does not match")
		awaitFile(t, filepath.Join(opts.data, "started-1.0.0"))
		if _, err := os.Stat(filepath.Join(opts.data, "started-1.1.0")); !os.IsNotExist(err) {
			t.Fatalf("tampered candidate ran or could not be checked: %v", err)
		}
	})

	t.Run("retains current after restart during trial", func(t *testing.T) {
		store, opts := newStore(t)
		a := approval(t, "1.1.0")
		if err := store.Stage(context.Background(), "1.0.0", a, bytes.NewReader(binary)); err != nil {
			t.Fatal(err)
		}
		st, err := store.readState()
		if err != nil {
			t.Fatal(err)
		}
		st.Trial = true
		if err := store.writeState(st); err != nil {
			t.Fatal(err)
		}
		startSupervisor(t, store, bootstrap, opts)
		assertStatus(t, store, "", "1.0.0", "1.1.0 rolled back: supervisor stopped")
		awaitFile(t, filepath.Join(opts.data, "started-1.0.0"))
	})
}

func assertStatus(t *testing.T, store Store, wantPending, wantCurrent, wantError string) {
	t.Helper()
	until := time.Now().Add(8 * time.Second)
	for {
		pending, current, lastError := store.Status()
		matchesError := lastError == "" && wantError == "" || wantError != "" && strings.Contains(lastError, wantError)
		if pending == wantPending && current == wantCurrent && matchesError {
			return
		}
		if time.Now().After(until) {
			t.Fatalf("status = %q, %q, %q; want %q, %q, %q", pending, current, lastError, wantPending, wantCurrent, wantError)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func awaitFile(t *testing.T, path string) {
	t.Helper()
	until := time.Now().Add(8 * time.Second)
	for {
		_, err := os.Stat(path)
		if err == nil {
			return
		}
		if time.Now().After(until) {
			t.Fatal(err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func startSupervisor(t *testing.T, store Store, bootstrap string, opts launchOptions) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- store.supervise(ctx, bootstrap, "1.0.0", opts) }()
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
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Error("supervisor did not reap the child")
		}
	}
	t.Cleanup(stop)
	return stop
}

func buildFixture(t *testing.T, dir string) (string, []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module aicluster\n\ngo 1.23.0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(fixtureProgram), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "bootstrap")
	goPath := filepath.Join(runtime.GOROOT(), "bin", "go")
	if runtime.GOOS == "windows" {
		path += ".exe"
		goPath += ".exe"
	}
	build := exec.Command(goPath, "build", "-o", path, ".")
	build.Dir = dir
	build.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build worker test fixture: %v\n%s", err, output)
	}
	binary, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, binary
}

const fixtureProgram = `
package main

import (
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	flags := flag.NewFlagSet("worker", flag.ExitOnError)
	config := flags.String("config", "", "")
	data := flags.String("data", "", "")
	ready := flags.String("update-ready", "", "")
	flags.String("runtime", "", "")
	flags.Bool("update-child", false, "")
	flags.Parse(os.Args[2:])

	program, _ := os.Executable()
	name := filepath.Base(program)
	version := "1.0.0"
	if strings.HasPrefix(name, "aicluster-") {
		version = strings.Split(name, "-")[1]
	}
	report := version
	if *config == "wrong-version" && version != "1.0.0" {
		report = "0.0.0"
	}
	touch := func(file, body string) {
		if err := os.WriteFile(file, []byte(body), 0600); err != nil {
			panic(err)
		}
	}
	touch(filepath.Join(*data, "started-"+version), "")
	touch(*ready, report+"\n")
	eof := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		close(eof)
	}()
	poll := time.NewTicker(25 * time.Millisecond)
	defer poll.Stop()
	for {
		select {
		case <-eof:
			touch(filepath.Join(*data, "stopped-"+version), "")
			return
		case <-poll.C:
			if version == "1.0.0" && os.Remove(filepath.Join(*data, "activate")) == nil {
				return
			}
		}
	}
}
`

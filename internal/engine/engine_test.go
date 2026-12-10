package engine

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestModelArgs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test weight.gguf")
	if err := os.WriteFile(path, []byte("GGUF"), 0600); err != nil {
		t.Fatal(err)
	}
	opt := ModelOptions{
		Path: path, GPULayers: -2,
		RPC:         []string{"127.0.0.1:43210"},
		Devices:     []string{"Vulkan1", "RPC0"},
		TensorSplit: []float64{3, 1},
	}
	args, err := modelArgs(opt)
	want := []string{"--rpc", "127.0.0.1:43210", "--model", path, "--ctx-size", "4096",
		"--split-mode", "layer", "--gpu-layers", "all", "--no-ui",
		"--cors-origins", "localhost", "--no-cors-credentials", "--fit", "off",
		"--device", "Vulkan1,RPC0", "--tensor-split", "3,1"}
	if err != nil || !reflect.DeepEqual(args, want) {
		t.Fatalf("got args %q and error %v, want %q", args, err, want)
	}
	for _, rpc := range [][]string{{"0.0.0.0:50052"}, {"127.0.0.1:0"}, {"127.0.0.1:1,127.0.0.1:2"}, {"127.0.0.1:42", "127.0.0.1:042"}} {
		opt.RPC = rpc
		if _, err := modelArgs(opt); err == nil {
			t.Errorf("accepted unsafe endpoints %q", rpc)
		}
	}
	opt.RPC = nil
	opt.TensorSplit = []float64{1, math.NaN()}
	if _, err := modelArgs(opt); err == nil {
		t.Fatal("accepted nonfinite tensor split")
	}
}

func TestParseDevices(t *testing.T) {
	got, err := parseDevices("load_backend: Vulkan\r\nAvailable devices:\r\n" +
		"  Vulkan1: NVIDIA GeForce RTX (5921 MiB, 5153 MiB free)\r\n" +
		"  RPC0: 127.0.0.1:50052 (32768 MiB, 12345 MiB free)\r\n")
	want := []DeviceInfo{
		{Name: "Vulkan1", Description: "NVIDIA GeForce RTX", TotalMiB: 5921, FreeMiB: 5153},
		{Name: "RPC0", Description: "127.0.0.1:50052", TotalMiB: 32768, FreeMiB: 12345},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v and error %v, want %+v", got, err, want)
	}
	if devices, err := parseDevices("Available devices:\n  (none)\n"); err != nil || len(devices) != 0 {
		t.Fatalf("CPU-only listing: got %+v, %v", devices, err)
	}
}

func TestParseGPUs(t *testing.T) {
	gpus := parseGPUs("0, RTX 4050 Laptop GPU, 6144, 3072, 3072, 78\r\n" +
		"invalid row\r\n1, GTX 1050 Ti, 4096, [N/A], 112, N/A\r\n")
	if len(gpus) != 2 {
		t.Fatalf("got %+v", gpus)
	}
	if gpus[0] != (GPU{Index: 0, Name: "RTX 4050 Laptop GPU", TotalMiB: 6144, FreeMiB: 3072, UsedMiB: 3072, Utilization: 78}) {
		t.Fatalf("unexpected first GPU: %+v", gpus[0])
	}
	if gpus[1].FreeMiB != -1 || gpus[1].Utilization != -1 {
		t.Fatalf("unavailable counters must remain unknown: %+v", gpus[1])
	}
}

func TestWaitModelChecksReadiness(t *testing.T) {
	var checks atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			t.Errorf("unexpected health path %q", r.URL.Path)
		}
		if checks.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer server.Close()
	p := &Process{Addr: strings.TrimPrefix(server.URL, "http://"), Done: make(chan struct{})}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := p.WaitModel(ctx); err != nil {
		t.Fatal(err)
	}
	if checks.Load() < 2 {
		t.Fatal("reported ready while the model was loading")
	}
	canceled, cancelNow := context.WithCancel(ctx)
	cancelNow()
	if err := p.WaitModel(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
}

func TestProcessHelper(t *testing.T) {
	if os.Getenv("AICLUSTER_TEST_PROCESS") != "1" {
		return
	}
	time.Sleep(time.Minute)
}

func TestConcurrentStop(t *testing.T) {
	t.Setenv("AICLUSTER_TEST_PROCESS", "1")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := runtimeCommand(ctx, executable, []string{"-test.run=^TestProcessHelper$"})
	p, err := startProcess(cmd, "127.0.0.1:0", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Stop() })
	var stops sync.WaitGroup
	for range 4 {
		stops.Go(func() {
			if err := p.Stop(); err != nil {
				t.Errorf("stop runtime process: %v", err)
			}
			_ = p.Err()
		})
	}
	stops.Wait()
	select {
	case <-p.Done:
	default:
		t.Fatal("process not reaped")
	}
	if err := p.Err(); err == nil {
		t.Fatal("expected nonzero exit when process was terminated")
	}
}

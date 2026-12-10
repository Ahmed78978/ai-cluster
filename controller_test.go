package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"aicluster/internal/engine"
	"aicluster/internal/link"
)

func TestCapacityAndWeights(t *testing.T) {
	if requiredMiB(2<<20, 256) != 18 {
		t.Fatal("unexpected model and context memory estimate")
	}
	if got := splitWeights([]float64{1000, 300}, 200); !reflect.DeepEqual(got, []float64{1, 1}) {
		t.Fatalf("small split: %v", got)
	}
	if got := splitWeights([]float64{1000, 300}, 700); !reflect.DeepEqual(got, []float64{1000, 300}) {
		t.Fatalf("capacity-weighted split: %v", got)
	}
}

func TestRepeatedGPUNamesUseSeparateRuntimeReadings(t *testing.T) {
	stats := engine.Stats{GPUs: []engine.GPU{{Name: "RTX", FreeMiB: 7000}, {Name: "RTX", FreeMiB: 2500}}}
	device := engine.DeviceInfo{Name: "Vulkan0", Description: "NVIDIA RTX", FreeMiB: 2700}
	if got := deviceFree(device, stats); got != 2700 {
		t.Fatalf("ambiguous name should keep the device reading, got %d", got)
	}
	stats.GPUs = stats.GPUs[1:]
	if got := deviceFree(device, stats); got != 2500 {
		t.Fatalf("unambiguous name should use live free VRAM, got %d", got)
	}
}

func TestStatusOfUnreachableWorker(t *testing.T) {
	identity, _, err := link.NewCluster()
	if err != nil {
		t.Fatal(err)
	}
	w := openWorker(context.Background(), controllerConfig{Identity: identity}, link.Peer{ID: "offline"}, false)
	if w.Err == nil || w.Client != nil {
		t.Fatalf("expected an unreachable worker, got %+v", w)
	}
}

func TestModelUploadPublishesOnlyVerifiedFiles(t *testing.T) {
	w := &worker{data: t.TempDir()}
	os.Mkdir(filepath.Join(w.data, "models"), 0700)
	handler := w.routes()
	model := []byte("GGUF-test payload")
	digest := fmt.Sprintf("%x", sha256.Sum256(model))
	url := "/v1/models/" + digest
	for _, tc := range []struct {
		method string
		body   []byte
		status int
	}{
		{http.MethodHead, nil, http.StatusNotFound},
		{http.MethodPut, []byte("GGUF-wrong bytes"), http.StatusBadRequest},
		{http.MethodHead, nil, http.StatusNotFound},
		{http.MethodPut, model, http.StatusCreated},
		{http.MethodHead, nil, http.StatusNoContent},
	} {
		req := httptest.NewRequest(tc.method, url, bytes.NewReader(tc.body))
		r := httptest.NewRecorder()
		handler.ServeHTTP(r, req)
		if r.Code != tc.status {
			t.Fatalf("%s returned %d, want %d: %s", tc.method, r.Code, tc.status, r.Body)
		}
	}
	entries, err := os.ReadDir(filepath.Join(w.data, "models"))
	if err != nil || len(entries) != 1 || entries[0].Name() != digest+".gguf" {
		t.Fatalf("expected one verified model and no partial files: %v, %v", entries, err)
	}
}

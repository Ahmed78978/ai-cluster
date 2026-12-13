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
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"aicluster/internal/link"
)

func TestModelUploadResumesAfterLostAcknowledgement(t *testing.T) {
	data := append([]byte("GGUF"), bytes.Repeat([]byte("model-data"), int(modelChunkBytes)/2)...)
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	w := &worker{data: t.TempDir()}
	if err := os.Mkdir(filepath.Join(w.data, "models"), 0700); err != nil {
		t.Fatal(err)
	}
	model := filepath.Join(t.TempDir(), "model.gguf")
	if err := os.WriteFile(model, data, 0600); err != nil {
		t.Fatal(err)
	}
	var chunks atomic.Int32
	var resumed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodHead && req.Header.Get("Upload-Length") != "" && chunks.Load() >= 2 {
			resumed.Store(true)
		}
		if req.Method == http.MethodPut && chunks.Add(1) == 2 {
			w.routes().ServeHTTP(httptest.NewRecorder(), req)
			conn, _, err := rw.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
			return
		}
		w.routes().ServeHTTP(rw, req)
	}))
	defer server.Close()
	peer := onlineWorker{Client: &link.Client{HTTP: server.Client(), BaseURL: server.URL}, Status: workerStatus{UploadChunkBytes: modelChunkBytes}}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := uploadModel(ctx, peer, model); err != nil {
		t.Fatal(err)
	}
	if !resumed.Load() {
		t.Fatal("client did not query the persisted upload offset after disconnection")
	}
	actual, err := os.ReadFile(w.modelPath(digest))
	if err != nil || !bytes.Equal(actual, data) {
		t.Fatalf("published model differs after resume: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(w.data, "models"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("unexpected upload remnants: %v, %v", entries, err)
	}
}

func TestModelChunkRecoveryAfterWorkerRestart(t *testing.T) {
	data := []byte("GGUF model after a worker restart")
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	w := &worker{data: t.TempDir()}
	if err := os.Mkdir(filepath.Join(w.data, "models"), 0700); err != nil {
		t.Fatal(err)
	}
	partial := filepath.Join(w.data, "models", fmt.Sprintf(".upload-%s-%d.part", digest, len(data)))
	if err := os.WriteFile(partial, data, 0600); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodHead, "/v1/model-uploads/"+digest, nil)
	req.Header.Set("Upload-Length", strconv.Itoa(len(data)))
	rw := httptest.NewRecorder()
	w.routes().ServeHTTP(rw, req)
	if rw.Code != http.StatusCreated {
		t.Fatalf("recovery status %d: %s", rw.Code, rw.Body)
	}
	actual, err := os.ReadFile(w.modelPath(digest))
	if err != nil || !bytes.Equal(actual, data) {
		t.Fatalf("recovered model differs: %v", err)
	}
	if err := os.WriteFile(partial, bytes.Repeat([]byte{'x'}, len(data)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(w.modelPath(digest)); err != nil {
		t.Fatal(err)
	}
	rw = httptest.NewRecorder()
	w.routes().ServeHTTP(rw, req)
	if rw.Code != http.StatusBadRequest {
		t.Fatalf("corrupt upload was accepted: %d", rw.Code)
	}
	if _, err := os.Stat(w.modelPath(digest)); !os.IsNotExist(err) {
		t.Fatal("corrupt model was published")
	}
}

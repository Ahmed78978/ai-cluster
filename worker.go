package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"time"

	"aicluster/internal/engine"
	"aicluster/internal/link"
	"aicluster/internal/workerupdate"
	"github.com/coder/websocket"
)

type workerStatus struct {
	ID               string
	Version          string
	Architecture     string
	RemoteUpdates    bool
	UploadChunkBytes int64
	UpdatePending    string
	UpdateApplied    string
	UpdateError      string
	Hardware         engine.Stats
	Devices          []string
	DeviceDetails    []engine.DeviceInfo
	DeviceError      string
	Model            string
	ModelReady       bool
	RPCSessions      map[string]int
	SplitModels      map[string]map[string]int
}

type modelRequest struct {
	Digest    string
	Name      string
	Context   int
	GPULayers int
}

type worker struct {
	ctx     context.Context
	cfg     workerConfig
	runtime engine.Runtime
	data    string
	updates *workerupdate.Store
	restart context.CancelFunc

	mu          sync.Mutex
	uploadMu    sync.Mutex
	modelMu     sync.Mutex
	rpcMu       sync.Mutex
	deviceMu    sync.Mutex
	devices     []string
	details     []engine.DeviceInfo
	deviceErr   string
	deviceAt    time.Time
	model       *engine.Process
	modelConfig modelRequest
	modelReady  bool
	rpc         map[string]*engine.Process
	sessions    map[string]int
	splitModels map[string]map[string]int
	updating    bool
	uploads     int
}

func runWorker(ctx context.Context, configPath, runtimeDir, data, readyPath string) error {
	var config workerConfig
	if err := loadConfig(configPath, &config); err != nil {
		return err
	}
	runtimeDir, err := filepath.Abs(runtimeDir)
	if err != nil {
		return err
	}
	data, err = filepath.Abs(data)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(data, "models"), 0700); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w := &worker{
		ctx: ctx, cfg: config, runtime: engine.Runtime{Dir: runtimeDir, CacheDir: filepath.Join(data, "tensors")}, data: data,
		rpc: make(map[string]*engine.Process), sessions: make(map[string]int),
		splitModels: make(map[string]map[string]int),
	}
	ready := func() {}
	if readyPath != "" {
		w.updates = &workerupdate.Store{Dir: filepath.Join(data, "updates"), CA: config.Identity.CA, Worker: config.ID}
		w.restart = cancel
		ready = func() {
			if err := writeFile(readyPath, []byte(version+"\n"), true); err != nil {
				fmt.Fprintln(os.Stderr, "report worker readiness:", err)
			}
		}
		go func() {
			// The boot supervisor owns the other side of this pipe.
			var signal [1]byte
			_, _ = os.Stdin.Read(signal[:])
			cancel()
		}()
	}
	err = link.ServeWorkerReady(ctx, config.Identity, config.ID, config.Listen, config.Relay, w.routes(), ready)
	cancel()
	w.modelMu.Lock()
	if w.model != nil {
		err = errors.Join(err, w.model.Stop())
	}
	w.modelMu.Unlock()
	w.rpcMu.Lock()
	defer w.rpcMu.Unlock()
	for _, process := range w.rpc {
		err = errors.Join(err, process.Stop())
	}
	return err
}

func (w *worker) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/ping", func(rw http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(rw, "ok")
	})
	mux.HandleFunc("GET /v1/status", w.status)
	mux.HandleFunc("GET /v1/probe", func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Type", "application/octet-stream")
		_, _ = rw.Write(probePayload[:])
	})
	mux.HandleFunc("GET /v1/models/{digest}", w.hasModel)
	mux.HandleFunc("PUT /v1/models/{digest}", w.putModel)
	mux.HandleFunc("HEAD /v1/model-uploads/{digest}", w.uploadChunk)
	mux.HandleFunc("PUT /v1/model-uploads/{digest}", w.uploadChunk)
	mux.HandleFunc("POST /v1/model/start", w.startModel)
	mux.HandleFunc("POST /v1/model/stop", w.stopModel)
	mux.HandleFunc("POST /v1/chat/completions", w.forwardInference)
	mux.HandleFunc("POST /v1/completions", w.forwardInference)
	mux.HandleFunc("GET /v1/models", w.forwardInference)
	mux.HandleFunc("GET /v1/rpc", w.openRPC)
	if w.updates != nil {
		mux.HandleFunc("POST /v1/update", w.stageUpdate)
	}
	return mux
}

var probePayload [256 << 10]byte

func active(p *engine.Process) bool {
	if p == nil {
		return false
	}
	select {
	case <-p.Done:
		return false
	default:
		return true
	}
}

func (w *worker) availableDevices(ctx context.Context) ([]string, []engine.DeviceInfo, string) {
	w.deviceMu.Lock()
	defer w.deviceMu.Unlock()
	if time.Since(w.deviceAt) > 5*time.Second {
		details, err := w.runtime.DeviceDetails(ctx, nil)
		if err != nil {
			w.deviceErr = err.Error()
		} else {
			w.deviceErr = ""
		}
		w.details = nil
		w.devices = nil
		for _, device := range details {
			if len(w.cfg.Devices) == 0 || slices.Contains(w.cfg.Devices, device.Name) {
				w.devices = append(w.devices, device.Name)
				w.details = append(w.details, device)
			}
		}
		if err == nil && (len(details) == 0 && len(w.cfg.Devices) == 0 || slices.Contains(w.cfg.Devices, "CPU")) {
			w.devices = append(w.devices, "CPU")
		}
		if err == nil && len(w.devices) == 0 && len(w.cfg.Devices) != 0 {
			w.deviceErr = "paired runtime devices are unavailable"
		}
		w.deviceAt = time.Now()
	}
	return w.devices, w.details, w.deviceErr
}

func (w *worker) status(rw http.ResponseWriter, req *http.Request) {
	devices, details, deviceErr := w.availableDevices(req.Context())
	info := workerStatus{
		ID: w.cfg.ID, Version: version, Architecture: runtime.GOARCH,
		Hardware: engine.Measure(req.Context()), Devices: devices, DeviceDetails: details, DeviceError: deviceErr,
		UploadChunkBytes: modelChunkBytes,
	}
	if w.updates != nil {
		info.RemoteUpdates = true
		info.UpdatePending, info.UpdateApplied, info.UpdateError = w.updates.Status()
	}
	w.mu.Lock()
	if active(w.model) {
		info.Model = w.modelConfig.Name
		info.ModelReady = w.modelReady
	}
	info.RPCSessions = make(map[string]int, len(w.sessions))
	for device, count := range w.sessions {
		if count > 0 {
			info.RPCSessions[device] = count
		}
	}
	info.SplitModels = make(map[string]map[string]int, len(w.splitModels))
	for model, devices := range w.splitModels {
		info.SplitModels[model] = make(map[string]int, len(devices))
		for device, count := range devices {
			info.SplitModels[model][device] = count
		}
	}
	w.mu.Unlock()
	rw.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(rw).Encode(info)
}

func (w *worker) modelPath(digest string) string {
	return filepath.Join(w.data, "models", digest+".gguf")
}

func (w *worker) hasModel(rw http.ResponseWriter, req *http.Request) {
	digest := req.PathValue("digest")
	if !hashPattern.MatchString(digest) {
		http.Error(rw, "invalid model digest", http.StatusBadRequest)
		return
	}
	if _, err := os.Stat(w.modelPath(digest)); err != nil {
		http.NotFound(rw, req)
		return
	}
	rw.WriteHeader(http.StatusNoContent)
}

func (w *worker) putModel(rw http.ResponseWriter, req *http.Request) {
	digest := req.PathValue("digest")
	if !hashPattern.MatchString(digest) || req.ContentLength < 4 {
		http.Error(rw, "invalid model digest or length", http.StatusBadRequest)
		return
	}
	w.mu.Lock()
	if w.updating {
		w.mu.Unlock()
		http.Error(rw, "worker is applying an update", http.StatusConflict)
		return
	}
	w.uploads++
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.uploads--
		w.mu.Unlock()
	}()
	path := w.modelPath(digest)
	temp, err := os.CreateTemp(filepath.Dir(path), ".upload-*")
	if err != nil {
		http.Error(rw, err.Error(), http.StatusInternalServerError)
		return
	}
	defer os.Remove(temp.Name())
	h := sha256.New()
	writer := io.MultiWriter(temp, h)
	var magic [4]byte
	_, headerErr := io.ReadFull(req.Body, magic[:])
	if headerErr != nil || string(magic[:]) != "GGUF" {
		_ = temp.Close()
		http.Error(rw, "expected a GGUF model", http.StatusBadRequest)
		return
	}
	_, headerErr = writer.Write(magic[:])
	size, copyErr := io.Copy(writer, req.Body)
	if err := errors.Join(headerErr, copyErr, temp.Close()); err != nil {
		http.Error(rw, err.Error(), http.StatusBadRequest)
		return
	}
	if size+4 != req.ContentLength || hex.EncodeToString(h.Sum(nil)) != digest {
		http.Error(rw, "model upload digest or length mismatch", http.StatusBadRequest)
		return
	}
	if err := os.Rename(temp.Name(), path); err != nil {
		if _, statErr := os.Stat(path); statErr != nil {
			http.Error(rw, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	rw.WriteHeader(http.StatusCreated)
}

func (w *worker) startModel(rw http.ResponseWriter, req *http.Request) {
	var request modelRequest
	input := json.NewDecoder(http.MaxBytesReader(rw, req.Body, 8192))
	input.DisallowUnknownFields()
	if err := input.Decode(&request); err != nil || !hashPattern.MatchString(request.Digest) || request.Name == "" || len(request.Name) > 255 || request.Context < 128 || request.Context > 262144 || request.GPULayers < -2 || request.GPULayers > 9999 {
		http.Error(rw, "invalid model configuration", http.StatusBadRequest)
		return
	}
	path := w.modelPath(request.Digest)
	if _, err := os.Stat(path); err != nil {
		http.NotFound(rw, req)
		return
	}
	w.modelMu.Lock()
	w.mu.Lock()
	if w.updating {
		w.mu.Unlock()
		w.modelMu.Unlock()
		http.Error(rw, "worker is applying an update", http.StatusConflict)
		return
	}
	current := w.model
	same := active(current) && w.modelConfig == request && w.modelReady
	w.mu.Unlock()
	if same {
		w.modelMu.Unlock()
		rw.WriteHeader(http.StatusNoContent)
		return
	}
	if active(current) {
		w.modelMu.Unlock()
		http.Error(rw, "another model is running on this worker; stop it before replacing it", http.StatusConflict)
		return
	}
	options := engine.ModelOptions{Path: path, Context: request.Context, GPULayers: request.GPULayers}
	if len(w.cfg.Devices) != 0 {
		devices, _, deviceErr := w.availableDevices(req.Context())
		if len(devices) == 0 {
			w.modelMu.Unlock()
			http.Error(rw, deviceErr, http.StatusServiceUnavailable)
			return
		}
		for _, device := range devices {
			if device != "CPU" {
				options.Devices = append(options.Devices, device)
			}
		}
		if len(options.Devices) == 0 {
			options.GPULayers = 0
		}
	}
	proc, err := w.runtime.Model(w.ctx, os.Stderr, os.Stderr, options)
	if err != nil {
		w.modelMu.Unlock()
		http.Error(rw, err.Error(), http.StatusBadGateway)
		return
	}
	w.mu.Lock()
	w.model, w.modelConfig, w.modelReady = proc, request, false
	w.mu.Unlock()
	w.modelMu.Unlock()
	ctx, cancel := context.WithTimeout(req.Context(), 15*time.Minute)
	defer cancel()
	if err := proc.WaitModel(ctx); err != nil {
		_ = proc.Stop()
		http.Error(rw, err.Error(), http.StatusBadGateway)
		return
	}
	w.mu.Lock()
	if w.model != proc || !active(proc) {
		w.mu.Unlock()
		http.Error(rw, "model was stopped before becoming ready", http.StatusConflict)
		return
	}
	w.modelReady = true
	w.mu.Unlock()
	rw.WriteHeader(http.StatusNoContent)
}

func (w *worker) stopModel(rw http.ResponseWriter, _ *http.Request) {
	w.modelMu.Lock()
	defer w.modelMu.Unlock()
	w.mu.Lock()
	current := w.model
	w.mu.Unlock()
	if active(current) {
		if err := current.Stop(); err != nil {
			http.Error(rw, err.Error(), http.StatusBadGateway)
			return
		}
	}
	rw.WriteHeader(http.StatusNoContent)
}

func (w *worker) forwardInference(rw http.ResponseWriter, req *http.Request) {
	w.mu.Lock()
	proc, ready := w.model, w.modelReady
	w.mu.Unlock()
	if !active(proc) || !ready {
		http.Error(rw, "no model is ready on this worker", http.StatusServiceUnavailable)
		return
	}
	target := &url.URL{Scheme: "http", Host: proc.Addr}
	proxy := &httputil.ReverseProxy{Rewrite: func(request *httputil.ProxyRequest) {
		request.SetURL(target)
	}}
	proxy.ServeHTTP(rw, req)
}

func (w *worker) ensureRPC(ctx context.Context, device string) (*engine.Process, error) {
	w.rpcMu.Lock()
	defer w.rpcMu.Unlock()
	if current := w.rpc[device]; active(current) {
		return current, nil
	}
	proc, err := w.runtime.RPC(w.ctx, os.Stderr, os.Stderr, device)
	if err != nil {
		return nil, err
	}
	ready, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := proc.WaitTCP(ready); err != nil {
		_ = proc.Stop()
		return nil, err
	}
	w.rpc[device] = proc
	return proc, nil
}

func (w *worker) openRPC(rw http.ResponseWriter, req *http.Request) {
	device := req.URL.Query().Get("device")
	model := req.URL.Query().Get("model")
	if model == "" || len(model) > 255 {
		http.Error(rw, "invalid split model name", http.StatusBadRequest)
		return
	}
	devices, _, _ := w.availableDevices(req.Context())
	if !slices.Contains(devices, device) {
		http.Error(rw, "inference device is unavailable", http.StatusBadRequest)
		return
	}
	w.mu.Lock()
	if w.updating {
		w.mu.Unlock()
		http.Error(rw, "worker is applying an update", http.StatusConflict)
		return
	}
	w.sessions[device]++
	if w.splitModels[model] == nil {
		w.splitModels[model] = make(map[string]int)
	}
	w.splitModels[model][device]++
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.sessions[device]--
		w.splitModels[model][device]--
		if w.splitModels[model][device] == 0 {
			delete(w.splitModels[model], device)
		}
		if len(w.splitModels[model]) == 0 {
			delete(w.splitModels, model)
		}
		w.mu.Unlock()
	}()
	proc, err := w.ensureRPC(req.Context(), device)
	if err != nil {
		http.Error(rw, err.Error(), http.StatusBadGateway)
		return
	}
	raw, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(req.Context(), "tcp", proc.Addr)
	if err != nil {
		http.Error(rw, err.Error(), http.StatusBadGateway)
		return
	}
	defer raw.Close()
	ws, err := websocket.Accept(rw, req, nil)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	copyDuplex(websocket.NetConn(req.Context(), ws, websocket.MessageBinary), raw)
}

func copyDuplex(left, right net.Conn) {
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(left, right)
		_ = left.Close()
		_ = right.Close()
		close(done)
	}()
	_, _ = io.Copy(right, left)
	_ = right.Close()
	_ = left.Close()
	<-done
}

func responseError(response *http.Response) error {
	detail, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
	return fmt.Errorf("%s: %s", response.Status, detail)
}

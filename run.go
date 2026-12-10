package main

import (
	"bufio"
	"bytes"
	"context"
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
	"slices"
	"strings"
	"time"

	"aicluster/internal/engine"
	"aicluster/internal/placement"
)

type runOptions struct {
	Path, Mode, Worker, Workers, Runtime, Prompt string
	Context, GPULayers, MaxTokens, Serve         int
	IncludeLocal, AllowCPU                       bool
}

type inferenceEndpoint struct {
	URL    string
	Client *http.Client
	Stop   func() error
}

func runModel(ctx context.Context, config controllerConfig, options runOptions) error {
	if options.Context < 128 || options.Context > 262144 || options.MaxTokens <= 0 || options.GPULayers < -2 || options.GPULayers > 9999 || options.Serve < 0 || options.Serve > 65535 {
		return errors.New("invalid context length, token count, GPU layer count or API port")
	}
	if options.Worker != "" && options.Workers != "" {
		return errors.New("choose either --on or --workers")
	}
	if options.Prompt != "" && options.Serve != 0 {
		return errors.New("use either --prompt or --serve for a run")
	}
	if options.OnLocal() && (options.Worker != "" || options.Workers != "") {
		return errors.New("--mode local cannot use --on or --workers")
	}
	if options.Mode != "local" && options.Mode != "auto" && options.Mode != "split" {
		return fmt.Errorf("unsupported mode %q", options.Mode)
	}
	path, err := filepath.Abs(options.Path)
	if err != nil {
		return err
	}
	options.Path = path
	size, err := inspectModel(path)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var endpoint inferenceEndpoint
	if options.Worker != "" {
		if options.Mode == "split" {
			return errors.New("use --workers to split a model")
		}
		workers, err := discover(ctx, config, []string{options.Worker}, false)
		if err != nil {
			return err
		}
		endpoint, err = runOnWorker(ctx, workers[0], options)
		if err != nil {
			return err
		}
	} else {
		endpoint, err = placeModel(ctx, config, options, size)
		if err != nil {
			return err
		}
	}
	if endpoint.Stop != nil {
		defer endpoint.Stop()
	}
	defer endpoint.Client.CloseIdleConnections()
	if options.Serve != 0 {
		return serveModel(ctx, endpoint, options.Serve)
	}
	if options.Prompt != "" {
		answer, err := sendPrompt(ctx, endpoint, []chatMessage{{Role: "user", Content: options.Prompt}}, options.MaxTokens)
		if err == nil {
			fmt.Println(answer)
		}
		return err
	}
	return chat(ctx, endpoint, options.MaxTokens)
}

func (o runOptions) OnLocal() bool { return o.Mode == "local" }

func inspectModel(path string) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil || string(magic[:]) != "GGUF" {
		return 0, errors.New("expected a single-file GGUF model")
	}
	return info.Size(), nil
}

func runOnWorker(ctx context.Context, w onlineWorker, options runOptions) (inferenceEndpoint, error) {
	if w.Err != nil {
		return inferenceEndpoint{}, fmt.Errorf("%s: %w", w.Peer.ID, w.Err)
	}
	fmt.Fprintf(os.Stderr, "Placement: %s (%s)\n", w.Peer.ID, w.Client.Route)
	if err := startRemote(ctx, w, options.Path, options.Context, options.GPULayers); err != nil {
		return inferenceEndpoint{}, err
	}
	return inferenceEndpoint{URL: w.Client.BaseURL, Client: w.Client.HTTP}, nil
}

func placeModel(ctx context.Context, config controllerConfig, options runOptions, size int64) (inferenceEndpoint, error) {
	var endpoint inferenceEndpoint
	runtime := engine.Runtime{Dir: options.Runtime}
	model := engine.ModelOptions{Path: options.Path, Context: options.Context, GPULayers: options.GPULayers}
	if options.OnLocal() {
		fmt.Fprintln(os.Stderr, "Placement: this PC")
		return startLocal(ctx, runtime, model, os.Stderr)
	}
	minimum := requiredMiB(size, options.Context)
	names, err := workerNames(options.Workers)
	if err != nil {
		return endpoint, err
	}
	forced := options.Mode == "split" || len(names) > 0
	var locals []engine.DeviceInfo
	if !forced || options.IncludeLocal {
		localContext, cancel := context.WithTimeout(ctx, 6*time.Second)
		locals, _ = runtime.DeviceDetails(localContext, nil)
		cancel()
	}
	if !forced && options.GPULayers != 0 && deviceGroupCapacity(locals, options.Context) >= minimum {
		fmt.Fprintln(os.Stderr, "Placement: this PC has enough GPU memory")
		return startLocal(ctx, runtime, model, os.Stderr)
	}
	workers, err := discover(ctx, config, names, true)
	if err != nil {
		return endpoint, err
	}
	context.AfterFunc(ctx, func() { closeWorkers(workers) })
	if len(names) > 0 {
		for _, w := range workers {
			if w.Err != nil {
				return endpoint, fmt.Errorf("%s: %w", w.Peer.ID, w.Err)
			}
		}
	}
	if !forced && options.GPULayers != 0 {
		if w, ok := bestWholeWorker(workers, minimum, options.Context); ok {
			return runOnWorker(ctx, w, options)
		}
	}
	shards := pickShards(workers, options.Context, len(names) > 0, options.AllowCPU)
	if len(names) > 0 {
		for _, w := range workers {
			if !slices.ContainsFunc(shards, func(s shard) bool { return s.Worker.Peer.ID == w.Peer.ID }) {
				return endpoint, fmt.Errorf("%s has no usable shard device; check status --details", w.Peer.ID)
			}
		}
	}
	var localShards []engine.DeviceInfo
	if options.IncludeLocal || (!forced && len(shards) > 0) {
		for _, device := range locals {
			if gpuCapacity(device.FreeMiB, options.Context) > 0 {
				localShards = append(localShards, device)
			}
		}
	}
	localFree := deviceGroupCapacity(localShards, options.Context)
	sum := localFree
	if !forced {
		n := 0
		for ; n < len(shards); n++ {
			sum += shards[n].Free
			if sum >= minimum && n+1+len(localShards) >= 2 {
				n++
				break
			}
		}
		shards = shards[:n]
	} else {
		for _, s := range shards {
			sum += s.Free
		}
	}
	if len(shards) > 0 && len(shards)+len(localShards) >= 2 && (sum >= minimum || forced) && options.GPULayers != 0 {
		if forced && sum < minimum {
			fmt.Fprintf(os.Stderr, "Estimated memory for this run: %d MiB available / %d MiB needed\n", sum, minimum)
		}
		return startSplit(ctx, runtime, model, shards, localShards, options.Context, minimum)
	}
	if forced {
		return endpoint, errors.New("split requires at least two usable devices, one on a paired worker; check status --details")
	}
	if len(locals) == 0 && len(config.Workers) > 0 {
		for _, w := range workers {
			if w.Err == nil && w.Status.Model == "" && w.Status.Hardware.RAMFreeMiB >= minimum {
				return runOnWorker(ctx, w, options)
			}
		}
	}
	fmt.Fprintln(os.Stderr, "Placement: this PC (CPU or partial GPU offload if needed)")
	return startLocal(ctx, runtime, model, os.Stderr)
}

func deviceGroupCapacity(devices []engine.DeviceInfo, contextSize int) int64 {
	var free int64
	for _, device := range devices {
		free += gpuCapacity(device.FreeMiB, contextSize)
	}
	return free
}

func bestWholeWorker(workers []onlineWorker, needed int64, contextSize int) (onlineWorker, bool) {
	var result onlineWorker
	var best int64
	for _, w := range workers {
		if w.Err != nil || w.Status.Model != "" {
			continue
		}
		var available int64
		for _, device := range w.Status.DeviceDetails {
			available += gpuCapacity(deviceFree(device, w.Status.Hardware), contextSize)
		}
		if available >= needed && (result.Client == nil || available > best || (available == best && w.Mbps > result.Mbps)) {
			result, best = w, available
		}
	}
	return result, result.Client != nil
}

func workerNames(value string) ([]string, error) {
	if value == "" {
		return nil, nil
	}
	var names []string
	for _, part := range strings.Split(value, ",") {
		name := strings.TrimSpace(part)
		if !namePattern.MatchString(name) || slices.Contains(names, name) {
			return nil, fmt.Errorf("invalid or duplicate worker name %q", name)
		}
		names = append(names, name)
	}
	return names, nil
}

func startLocal(ctx context.Context, runtime engine.Runtime, model engine.ModelOptions, log io.Writer) (inferenceEndpoint, error) {
	proc, err := runtime.Model(ctx, log, log, model)
	if err != nil {
		return inferenceEndpoint{}, err
	}
	ready, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	if err := proc.WaitModel(ready); err != nil {
		_ = proc.Stop()
		return inferenceEndpoint{}, err
	}
	return inferenceEndpoint{URL: "http://" + proc.Addr, Client: &http.Client{}, Stop: proc.Stop}, nil
}

func startSplit(ctx context.Context, runtime engine.Runtime, model engine.ModelOptions, shards []shard, locals []engine.DeviceInfo, contextSize int, minimum int64) (inferenceEndpoint, error) {
	var endpoint inferenceEndpoint
	var weights []float64
	var names []string
	for _, local := range locals {
		weights = append(weights, float64(gpuCapacity(local.FreeMiB, contextSize)))
		names = append(names, "this PC/"+local.Name)
		fmt.Fprintf(os.Stderr, "Shard: this PC/%s\n", local.Name)
	}
	for _, s := range shards {
		listener, err := startTunnel(ctx, s, filepath.Base(model.Path))
		if err != nil {
			return endpoint, err
		}
		model.RPC = append(model.RPC, listener.Addr().String())
		weights = append(weights, float64(s.Free))
		names = append(names, s.Worker.Peer.ID+"/"+s.Device)
		fmt.Fprintf(os.Stderr, "Shard: %s/%s (%s, %.1f GiB usable)\n", s.Worker.Peer.ID, s.Device, s.Worker.Client.Route, float64(s.Free)/1024)
	}
	check, cancel := context.WithTimeout(ctx, 60*time.Second)
	devices, err := runtime.DeviceDetails(check, model.RPC)
	cancel()
	if err != nil {
		return endpoint, fmt.Errorf("inspect split devices: %w", err)
	}
	for _, local := range locals {
		model.Devices = append(model.Devices, local.Name)
	}
	for _, address := range model.RPC {
		index := slices.IndexFunc(devices, func(device engine.DeviceInfo) bool {
			return strings.Contains(device.Description, "["+address+"]") || strings.Contains(device.Description, address)
		})
		if index < 0 {
			return endpoint, fmt.Errorf("inference engine did not find RPC device for %s (discovered: %v)", address, devices)
		}
		model.Devices = append(model.Devices, devices[index].Name)
	}
	model.TensorSplit = splitWeights(weights, minimum)
	model.GPULayers = -2
	model.Verbose = true
	logger := placement.New(os.Stderr)
	endpoint, err = startLocal(ctx, runtime, model, logger)
	if err != nil {
		return endpoint, err
	}
	counts := logger.Counts()
	for i, device := range model.Devices {
		fmt.Fprintf(os.Stderr, "Placement: %s loaded %d layers\n", names[i], counts[device])
	}
	return endpoint, nil
}

func splitWeights(capacities []float64, needed int64) []float64 {
	for _, capacity := range capacities {
		if capacity < float64(needed) {
			return capacities
		}
	}
	even := make([]float64, len(capacities))
	for i := range even {
		even[i] = 1
	}
	return even
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

func sendPrompt(ctx context.Context, endpoint inferenceEndpoint, messages []chatMessage, maxTokens int) (string, error) {
	payload, err := json.Marshal(map[string]any{"messages": messages, "max_tokens": maxTokens, "stream": false})
	if err != nil {
		return "", err
	}
	r, err := exchange(ctx, endpoint.Client, "POST", endpoint.URL+"/v1/chat/completions", bytes.NewReader(payload), int64(len(payload)))
	if err != nil {
		return "", err
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		return "", responseError(r)
	}
	var parsed struct {
		Choices []struct {
			Message chatMessage
		}
		Timings struct {
			Decode float64 `json:"predicted_per_second"`
		}
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 32<<20)).Decode(&parsed); err != nil {
		return "", err
	}
	if len(parsed.Choices) == 0 {
		return "", errors.New("model returned no choices")
	}
	if parsed.Timings.Decode > 0 {
		fmt.Fprintf(os.Stderr, "Decode: %.2f tokens/sec\n", parsed.Timings.Decode)
	}
	return parsed.Choices[0].Message.Content, nil
}

func chat(ctx context.Context, endpoint inferenceEndpoint, maxTokens int) error {
	type line struct {
		text string
		err  error
	}
	lines := make(chan line)
	go func() {
		defer close(lines)
		input := bufio.NewScanner(os.Stdin)
		input.Buffer(make([]byte, 4096), 1<<20)
		for input.Scan() {
			select {
			case lines <- line{text: input.Text()}:
			case <-ctx.Done():
				return
			}
		}
		if err := input.Err(); err != nil {
			select {
			case lines <- line{err: err}:
			case <-ctx.Done():
			}
		}
	}()
	var messages []chatMessage
	for {
		fmt.Print("> ")
		var entry line
		select {
		case <-ctx.Done():
			return ctx.Err()
		case next, ok := <-lines:
			if !ok || next.err != nil {
				return next.err
			}
			entry = next
		}
		prompt := strings.TrimSpace(entry.text)
		if prompt == "/exit" {
			return nil
		}
		if prompt == "/clear" {
			messages = nil
			continue
		}
		if prompt == "" {
			continue
		}
		messages = append(messages, chatMessage{Role: "user", Content: prompt})
		answer, err := sendPrompt(ctx, endpoint, messages, maxTokens)
		if err != nil {
			return err
		}
		fmt.Println(answer)
		messages = append(messages, chatMessage{Role: "assistant", Content: answer})
	}
}

func serveModel(ctx context.Context, endpoint inferenceEndpoint, port int) error {
	target, err := url.Parse(endpoint.URL)
	if err != nil {
		return err
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	rewrite := proxy.Director
	proxy.Director = func(req *http.Request) {
		rewrite(req)
		req.Host = target.Host
	}
	if endpoint.Client.Transport != nil {
		proxy.Transport = endpoint.Client.Transport
	}
	mux := http.NewServeMux()
	mux.Handle("POST /v1/chat/completions", proxy)
	mux.Handle("POST /v1/completions", proxy)
	mux.Handle("GET /v1/models", proxy)
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return err
	}
	defer listener.Close()
	stop := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer stop()
	fmt.Fprintf(os.Stderr, "API: http://%s/v1\n", listener.Addr())
	err = server.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"aicluster/internal/engine"
	"aicluster/internal/link"
	"github.com/coder/websocket"
)

type onlineWorker struct {
	Peer   link.Peer
	Client *link.Client
	Status workerStatus
	RTT    time.Duration
	Mbps   float64
	Err    error
}

type shard struct {
	Worker onlineWorker
	Device string
	Free   int64
}

func exchange(ctx context.Context, client *http.Client, method, address string, body io.Reader, size int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, address, body)
	if err != nil {
		return nil, err
	}
	req.ContentLength = size
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return client.Do(req)
}

func openWorker(ctx context.Context, config controllerConfig, peer link.Peer, probe bool) onlineWorker {
	w := onlineWorker{Peer: peer}
	ctx, cancel := context.WithTimeout(ctx, 18*time.Second)
	defer cancel()
	start := time.Now()
	client, err := link.Connect(ctx, config.Identity, peer, config.Relay)
	w.RTT = time.Since(start)
	if err != nil {
		w.Err = err
		return w
	}
	w.Client = client
	response, err := exchange(ctx, client.HTTP, "GET", client.BaseURL+"/v1/status", nil, 0)
	if err != nil {
		w.Err = err
		client.HTTP.CloseIdleConnections()
		return w
	}
	if response.StatusCode == 200 {
		w.Err = json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&w.Status)
		if w.Err == nil && w.Status.ID != peer.ID {
			w.Err = errors.New("worker returned a different ID")
		}
	} else {
		w.Err = responseError(response)
	}
	_ = response.Body.Close()
	if probe && w.Err == nil {
		w.RTT, w.Mbps = linkSpeed(ctx, client)
	}
	if w.Err != nil {
		client.HTTP.CloseIdleConnections()
	}
	return w
}

func linkSpeed(ctx context.Context, client *link.Client) (time.Duration, float64) {
	start := time.Now()
	ping, err := exchange(ctx, client.HTTP, "GET", client.BaseURL+"/v1/ping", nil, 0)
	if err != nil {
		return 0, 0
	}
	_, _ = io.Copy(io.Discard, ping.Body)
	_ = ping.Body.Close()
	rtt := time.Since(start)
	response, err := exchange(ctx, client.HTTP, "GET", client.BaseURL+"/v1/probe", nil, 0)
	if err != nil {
		return rtt, 0
	}
	defer response.Body.Close()
	n, err := io.Copy(io.Discard, io.LimitReader(response.Body, (256<<10)+1))
	elapsed := time.Since(start) - rtt
	if err != nil || response.StatusCode != 200 || n != 256<<10 || elapsed <= 0 {
		return rtt, 0
	}
	return rtt, float64(n*8) / elapsed.Seconds() / 1e6
}

func discover(ctx context.Context, config controllerConfig, names []string, probe bool) ([]onlineWorker, error) {
	selected := config.Workers
	if len(names) != 0 {
		selected = make([]link.Peer, 0, len(names))
		for _, name := range names {
			found := false
			for _, peer := range config.Workers {
				if peer.ID == name {
					selected = append(selected, peer)
					found = true
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("worker %q is not paired", name)
			}
		}
	}
	found := make([]onlineWorker, len(selected))
	var wg sync.WaitGroup
	for i, peer := range selected {
		wg.Add(1)
		go func() {
			defer wg.Done()
			found[i] = openWorker(ctx, config, peer, probe)
		}()
	}
	wg.Wait()
	return found, nil
}

func deviceFree(device engine.DeviceInfo, stats engine.Stats) int64 {
	var matching *engine.GPU
	for _, gpu := range stats.GPUs {
		if gpu.Name != "" && strings.Contains(strings.ToLower(device.Description), strings.ToLower(gpu.Name)) {
			if matching != nil {
				return device.FreeMiB
			}
			matching = &gpu
		}
	}
	if matching != nil {
		return matching.FreeMiB
	}
	return device.FreeMiB
}

func closeWorkers(workers []onlineWorker) {
	for _, worker := range workers {
		if worker.Client != nil {
			worker.Client.HTTP.CloseIdleConnections()
		}
	}
}

func printStatus(workers []onlineWorker, detailed bool) {
	if len(workers) == 0 {
		fmt.Println("No paired workers. Run 'aicluster pair' to add a PC.")
	}
	for _, w := range workers {
		if w.Err != nil {
			fmt.Printf("%s  offline or unavailable  %v\n", w.Peer.ID, w.Err)
			continue
		}
		model := w.Status.Model
		if model == "" {
			model = "idle"
		} else if !w.Status.ModelReady {
			model += " (loading)"
		}
		if len(w.Status.SplitModels) > 0 {
			names := make([]string, 0, len(w.Status.SplitModels))
			for name := range w.Status.SplitModels {
				names = append(names, name)
			}
			sort.Strings(names)
			model += " | split: " + strings.Join(names, ", ")
		}
		hw := w.Status.Hardware
		release := ""
		if w.Status.Version != "" {
			release = " v" + w.Status.Version
		}
		fmt.Printf("%s%s  %s  %s  RAM %d/%d MiB free  %s\n", w.Peer.ID, release, w.Client.Route, hw.OS, hw.RAMFreeMiB, hw.RAMTotalMiB, model)
		if !detailed {
			continue
		}
		fmt.Printf("  %d logical cores, %.1f%% CPU  |  RTT %s  |  probe %.1f Mbps\n", hw.CPUs, hw.CPUPercent, w.RTT.Round(time.Microsecond), w.Mbps)
		for _, gpu := range hw.GPUs {
			fmt.Printf("  GPU %d %s  VRAM %d/%d MiB free  utilization %d%%\n", gpu.Index, gpu.Name, gpu.FreeMiB, gpu.TotalMiB, gpu.Utilization)
		}
		for _, device := range w.Status.DeviceDetails {
			fmt.Printf("  Engine %-8s %s  VRAM %d/%d MiB free  shard streams %d\n", device.Name, device.Description, deviceFree(device, hw), device.TotalMiB, w.Status.RPCSessions[device.Name])
		}
		if count := w.Status.RPCSessions["CPU"]; count > 0 {
			fmt.Printf("  CPU shard streams %d\n", count)
		}
		if w.Status.DeviceError != "" {
			fmt.Printf("  Engine: %s\n", w.Status.DeviceError)
		}
		if w.Status.RemoteUpdates {
			fmt.Println("  Remote updates: enabled")
		}
		if w.Status.UpdatePending != "" {
			fmt.Printf("  Update in progress: %s\n", w.Status.UpdatePending)
		}
		if w.Status.UpdateError != "" {
			fmt.Printf("  Last update: %s\n", w.Status.UpdateError)
		}
	}
}

func uploadModel(ctx context.Context, w onlineWorker, path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	fi, err := file.Stat()
	if err != nil {
		return "", err
	}
	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return "", err
	}
	id := hex.EncodeToString(digest.Sum(nil))
	address := w.Client.BaseURL + "/v1/models/" + id
	r, err := exchange(ctx, w.Client.HTTP, "HEAD", address, nil, 0)
	if err != nil {
		return "", err
	}
	if r.StatusCode == http.StatusNoContent {
		_ = r.Body.Close()
		return id, nil
	}
	if r.StatusCode != http.StatusNotFound {
		defer r.Body.Close()
		return "", responseError(r)
	}
	_ = r.Body.Close()
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	fmt.Fprintf(os.Stderr, "Uploading %s to %s (%d MiB)\n", filepath.Base(path), w.Peer.ID, fi.Size()>>20)
	if w.Status.UploadChunkBytes > 0 {
		return id, uploadModelChunks(ctx, w.Client, file, id, fi.Size(), min(w.Status.UploadChunkBytes, modelChunkBytes))
	}
	r, err = exchange(ctx, w.Client.HTTP, "PUT", address, file, fi.Size())
	if err != nil {
		return "", err
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusCreated {
		return "", responseError(r)
	}
	return id, nil
}

func startRemote(ctx context.Context, w onlineWorker, path string, contextSize, gpuLayers int) error {
	digest, err := uploadModel(ctx, w, path)
	if err != nil {
		return err
	}
	return postRemote(ctx, w, "/v1/model/start", modelRequest{
		Digest: digest, Name: filepath.Base(path), Context: contextSize, GPULayers: gpuLayers,
	})
}

func postRemote(ctx context.Context, w onlineWorker, path string, body any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	response, err := exchange(ctx, w.Client.HTTP, "POST", w.Client.BaseURL+path, bytes.NewReader(payload), int64(len(payload)))
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return responseError(response)
	}
	return nil
}

func gpuCapacity(free int64, layersContext int) int64 {
	return max(0, free-384-int64(layersContext)/16)
}

func pickShards(workers []onlineWorker, contextSize int, manual bool, allowCPU bool) []shard {
	var picked []shard
	for _, w := range workers {
		if w.Err != nil {
			continue
		}
		for _, device := range w.Status.DeviceDetails {
			free := gpuCapacity(deviceFree(device, w.Status.Hardware), contextSize)
			if free > 0 {
				picked = append(picked, shard{Worker: w, Device: device.Name, Free: free})
			}
		}
		if allowCPU && len(w.Status.DeviceDetails) == 0 && len(w.Status.Devices) == 1 && w.Status.Devices[0] == "CPU" {
			free := w.Status.Hardware.RAMFreeMiB - 128 - int64(contextSize)/16
			if free > 0 {
				picked = append(picked, shard{Worker: w, Device: "CPU", Free: free})
			}
		}
	}
	if !manual {
		sort.SliceStable(picked, func(i, j int) bool {
			left, right := picked[i], picked[j]
			if left.Worker.Client.Route != right.Worker.Client.Route {
				return left.Worker.Client.Route == "direct"
			}
			// Capacity is the primary local constraint. Link measurements order equally capable peers.
			if left.Free/512 != right.Free/512 {
				return left.Free/512 > right.Free/512
			}
			return left.Worker.Mbps > right.Worker.Mbps
		})
	}
	return picked
}

func requiredMiB(bytes int64, contextSize int) int64 {
	return (bytes+(1<<20)-1)>>20 + int64(contextSize)/16
}

func startTunnel(ctx context.Context, s shard, model string) (net.Listener, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	go func() {
		defer stop()
		for {
			socket, err := listener.Accept()
			if err != nil {
				return
			}
			go tunnelRPC(ctx, s, model, socket)
		}
	}()
	return listener, nil
}

func tunnelRPC(ctx context.Context, s shard, model string, socket net.Conn) {
	defer socket.Close()
	client := s.Worker.Client
	query := url.Values{"device": {s.Device}, "model": {model}}
	ws, response, err := websocket.Dial(ctx, client.BaseURL+"/v1/rpc?"+query.Encode(), &websocket.DialOptions{HTTPClient: client.HTTP})
	if err != nil {
		if response != nil {
			err = errors.Join(err, responseError(response))
			_ = response.Body.Close()
		}
		fmt.Fprintf(os.Stderr, "%s/%s RPC: %v\n", s.Worker.Peer.ID, s.Device, err)
		return
	}
	defer ws.CloseNow()
	copyDuplex(websocket.NetConn(ctx, ws, websocket.MessageBinary), socket)
}

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"aicluster/internal/updatepkg"
)

const approvalHeader = "X-AICluster-Update"

func (w *worker) stageUpdate(rw http.ResponseWriter, req *http.Request) {
	var approval updatepkg.Approval
	encoded := req.Header.Get(approvalHeader)
	if len(encoded) == 0 || len(encoded) > 4096 {
		http.Error(rw, "missing signed update approval", http.StatusBadRequest)
		return
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || json.Unmarshal(raw, &approval) != nil {
		http.Error(rw, "invalid signed update approval", http.StatusBadRequest)
		return
	}
	size := approval.Manifest.Size
	if size <= 0 || size > updatepkg.MaxBinarySize || req.ContentLength != size {
		http.Error(rw, "invalid update body length", http.StatusBadRequest)
		return
	}

	w.modelMu.Lock()
	w.mu.Lock()
	busy := w.updating || active(w.model) || w.uploads != 0
	for _, sessions := range w.sessions {
		busy = busy || sessions != 0
	}
	if !busy {
		w.updating = true
	}
	w.mu.Unlock()
	w.modelMu.Unlock()
	if busy {
		http.Error(rw, "worker is busy; stop its model or wait for running jobs to finish", http.StatusConflict)
		return
	}

	err = w.updates.Stage(req.Context(), version, approval, http.MaxBytesReader(rw, req.Body, size))
	if err != nil {
		w.mu.Lock()
		w.updating = false
		w.mu.Unlock()
		http.Error(rw, err.Error(), http.StatusBadRequest)
		return
	}
	rw.WriteHeader(http.StatusAccepted)
	_ = http.NewResponseController(rw).Flush()
	time.AfterFunc(750*time.Millisecond, w.restart)
}

func pushUpdate(ctx context.Context, config controllerConfig, name, path string, timeout time.Duration) error {
	if timeout <= 0 {
		return errors.New("update timeout must be positive")
	}
	manifest, binary, err := updatepkg.Load(path)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	workers, err := discover(ctx, config, []string{name}, false)
	if err != nil {
		return err
	}
	defer closeWorkers(workers)
	worker := workers[0]
	if worker.Err != nil {
		return worker.Err
	}
	if !worker.Status.RemoteUpdates {
		return fmt.Errorf("%s needs the managed worker installer once before it can receive remote updates", name)
	}
	if manifest.OS != worker.Status.Hardware.OS || manifest.Arch != worker.Status.Architecture {
		return fmt.Errorf("%s needs a %s/%s release", name, worker.Status.Hardware.OS, worker.Status.Architecture)
	}
	newer, err := updatepkg.CompareVersion(manifest.Version, worker.Status.Version)
	if err != nil {
		return err
	}
	if newer <= 0 {
		return fmt.Errorf("%s runs %s; select a newer release", name, worker.Status.Version)
	}
	signed, err := updatepkg.Sign(manifest, name, config.Identity.CA, config.CAKey)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(signed)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, "POST", worker.Client.BaseURL+"/v1/update", bytes.NewReader(binary))
	if err != nil {
		return err
	}
	request.Header.Set(approvalHeader, base64.RawURLEncoding.EncodeToString(payload))
	request.Header.Set("Content-Type", "application/octet-stream")
	fmt.Fprintf(os.Stderr, "Sending worker update %s → %s (%s)\n", worker.Status.Version, manifest.Version, name)
	response, err := worker.Client.HTTP.Do(request)
	if err != nil {
		return fmt.Errorf("update upload interrupted: %w; check status to learn whether the worker received it", err)
	}
	if response.StatusCode != http.StatusAccepted {
		defer response.Body.Close()
		return responseError(response)
	}
	_ = response.Body.Close()
	fmt.Fprintln(os.Stderr, "Update staged. Waiting for the worker to restart and confirm its version.")
	return awaitUpdate(ctx, config, worker, manifest.Version)
}

func awaitUpdate(ctx context.Context, config controllerConfig, previous onlineWorker, target string) error {
	timer := time.NewTicker(time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("worker accepted %s, but confirmation is unavailable: %w", target, ctx.Err())
		case <-timer.C:
			current := openWorker(ctx, config, previous.Peer, false)
			closeWorkers([]onlineWorker{current})
			if current.Err != nil {
				continue
			}
			if current.Status.Version == target && current.Status.UpdateApplied == target && current.Status.UpdatePending == "" {
				fmt.Printf("%s now runs %s\n", current.Peer.ID, target)
				return nil
			}
			if current.Status.UpdatePending == "" && strings.Contains(current.Status.UpdateError, target) {
				return fmt.Errorf("%s reports %s (running %s)", current.Peer.ID, current.Status.UpdateError, current.Status.Version)
			}
		}
	}
}

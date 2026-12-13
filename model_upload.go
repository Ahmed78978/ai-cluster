package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"aicluster/internal/link"
)

const modelChunkBytes int64 = 256 << 10

// Each acknowledged chunk bounds queued tunnel data and survives a reconnect.
// The final cache entry appears only after the complete model hash is checked.
func (w *worker) uploadChunk(rw http.ResponseWriter, req *http.Request) {
	digest := req.PathValue("digest")
	total, totalErr := strconv.ParseInt(req.Header.Get("Upload-Length"), 10, 64)
	if !hashPattern.MatchString(digest) || totalErr != nil || total < 4 {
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
	w.uploadMu.Lock()
	defer w.uploadMu.Unlock()
	final := w.modelPath(digest)
	if info, err := os.Stat(final); err == nil && info.Size() == total {
		rw.Header().Set("Upload-Offset", strconv.FormatInt(total, 10))
		rw.WriteHeader(http.StatusNoContent)
		return
	}
	partial := filepath.Join(w.data, "models", fmt.Sprintf(".upload-%s-%d.part", digest, total))
	var saved int64
	if info, err := os.Stat(partial); err == nil {
		saved = info.Size()
	} else if !errors.Is(err, os.ErrNotExist) {
		http.Error(rw, "cannot inspect model upload", http.StatusInternalServerError)
		return
	}
	rw.Header().Set("Upload-Offset", strconv.FormatInt(saved, 10))
	if saved == total {
		if err := finishModelUpload(partial, final, digest); err != nil {
			http.Error(rw, err.Error(), http.StatusBadRequest)
			return
		}
		rw.WriteHeader(http.StatusCreated)
		return
	}
	if req.Method == http.MethodHead {
		rw.WriteHeader(http.StatusNoContent)
		return
	}
	offset, err := strconv.ParseInt(req.Header.Get("Upload-Offset"), 10, 64)
	if err != nil || offset < 0 || offset > total || req.ContentLength < 1 ||
		req.ContentLength > modelChunkBytes || req.ContentLength > total-offset {
		http.Error(rw, "invalid model chunk offset or length", http.StatusBadRequest)
		return
	}
	if offset != saved {
		http.Error(rw, "model upload offset changed", http.StatusConflict)
		return
	}
	data, err := io.ReadAll(io.LimitReader(req.Body, modelChunkBytes+1))
	if err != nil || int64(len(data)) != req.ContentLength ||
		(offset == 0 && (len(data) < 4 || string(data[:4]) != "GGUF")) {
		http.Error(rw, "invalid or incomplete GGUF chunk", http.StatusBadRequest)
		return
	}
	file, err := os.OpenFile(partial, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		http.Error(rw, "cannot open model upload", http.StatusInternalServerError)
		return
	}
	defer file.Close()
	_, seekErr := file.Seek(saved, io.SeekStart)
	if seekErr != nil {
		http.Error(rw, "cannot seek model upload", http.StatusInternalServerError)
		return
	}
	if n, err := file.Write(data); err != nil || n != len(data) {
		_ = file.Truncate(saved)
		http.Error(rw, "cannot save model chunk", http.StatusInternalServerError)
		return
	}
	saved += int64(len(data))
	rw.Header().Set("Upload-Offset", strconv.FormatInt(saved, 10))
	if saved < total {
		rw.WriteHeader(http.StatusNoContent)
		return
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		http.Error(rw, "cannot verify model upload", http.StatusInternalServerError)
		return
	}
	if err := finishModelUpload(partial, final, digest); err != nil {
		http.Error(rw, err.Error(), http.StatusBadRequest)
		return
	}
	rw.WriteHeader(http.StatusCreated)
}

func finishModelUpload(partial, final, digest string) error {
	file, err := os.Open(partial)
	if err != nil {
		return err
	}
	hash := sha256.New()
	_, copyErr := io.Copy(hash, file)
	if err := errors.Join(copyErr, file.Close()); err != nil {
		return err
	}
	if hex.EncodeToString(hash.Sum(nil)) != digest {
		_ = os.Remove(partial)
		return errors.New("model upload digest mismatch")
	}
	if err := os.Rename(partial, final); err != nil {
		if _, statErr := os.Stat(final); statErr != nil {
			return err
		}
		_ = os.Remove(partial)
	}
	return nil
}

func modelUploadRequest(ctx context.Context, client *link.Client, method, digest string, total, offset int64, data []byte) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, method, client.BaseURL+"/v1/model-uploads/"+digest, bytes.NewReader(data))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Upload-Length", strconv.FormatInt(total, 10))
	req.Header.Set("Upload-Offset", strconv.FormatInt(offset, 10))
	req.Header.Set("Content-Type", "application/octet-stream")
	response, err := client.HTTP.Do(req)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent && response.StatusCode != http.StatusCreated {
		return 0, responseError(response)
	}
	next, err := strconv.ParseInt(response.Header.Get("Upload-Offset"), 10, 64)
	if err != nil || next < 0 || next > total {
		return 0, errors.New("worker returned an invalid model upload offset")
	}
	return next, nil
}

func uploadModelChunks(ctx context.Context, client *link.Client, file *os.File, digest string, total, chunkSize int64) error {
	if chunkSize < 4 || chunkSize > modelChunkBytes {
		return errors.New("worker returned an invalid model upload chunk size")
	}
	buffer := make([]byte, chunkSize)
	var lastErr error
	for failures := 0; failures < 6; failures++ {
		if failures > 0 {
			client.HTTP.CloseIdleConnections()
			timer := time.NewTimer(time.Second << min(failures-1, 3))
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
		offset, err := modelUploadRequest(ctx, client, http.MethodHead, digest, total, 0, nil)
		if err != nil {
			lastErr = err
			continue
		}
		for offset < total {
			chunk := buffer[:min(chunkSize, total-offset)]
			if _, err := file.ReadAt(chunk, offset); err != nil {
				return err
			}
			next, err := modelUploadRequest(ctx, client, http.MethodPut, digest, total, offset, chunk)
			if err != nil {
				lastErr = err
				break
			}
			if next <= offset {
				return errors.New("worker did not acknowledge model upload progress")
			}
			offset = next
			failures = 0
		}
		if offset == total {
			return nil
		}
	}
	return fmt.Errorf("model upload could not resume after retries: %w", lastErr)
}

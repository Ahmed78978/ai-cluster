package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestServeEnrollment(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "controller.json")
	invitePath := filepath.Join(dir, "invite.json")
	if err := initController(configPath, "wss://relay.example.test"); err != nil {
		t.Fatal(err)
	}
	var original controllerConfig
	if err := loadConfig(configPath, &original); err != nil {
		t.Fatal(err)
	}
	original.Models = map[string]assignment{"saved": {Path: "model.gguf"}}
	if err := saveConfig(configPath, original, true); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	var log bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- serveEnrollment(ctx, configPath, "127.0.0.1:0", invitePath, time.Minute, 2, &log)
	}()
	var invite enrollmentInvite
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := loadConfig(invitePath, &invite); err == nil && invite.URL != "" {
			break
		}
		select {
		case <-ticker.C:
		case err := <-done:
			t.Fatalf("start enrollment: %v", err)
		case <-ctx.Done():
			t.Fatal("enrollment did not create invite")
		}
	}
	if !strings.HasPrefix(invite.URL, "https://127.0.0.1:") || !strings.HasSuffix(invite.URL, enrollRoute) ||
		!hashPattern.MatchString(invite.Fingerprint) || !hashPattern.MatchString(invite.Token) {
		t.Fatal("invalid enrollment invite")
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{
		// Match the installer's private certificate pin against the actual TLS leaf.
		InsecureSkipVerify: true,
		VerifyConnection: func(connection tls.ConnectionState) error {
			sum := sha256.Sum256(connection.PeerCertificates[0].Raw)
			if hex.EncodeToString(sum[:]) != invite.Fingerprint {
				return errors.New("incorrect invite certificate")
			}
			return nil
		},
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second}
	request := func(token, key string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, invite.URL, strings.NewReader(`{"hostname":"PC-WIN"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("X-Forwarded-For", "192.168.1.25")
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return response.StatusCode, data
	}
	retryKey := strings.Repeat("1", 64)
	if status, _ := request("incorrect", retryKey); status != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d", status)
	}
	status, response := request(invite.Token, retryKey)
	if status != http.StatusOK {
		t.Fatalf("enrollment status = %d", status)
	}
	var worker workerConfig
	if err := json.Unmarshal(response, &worker); err != nil {
		t.Fatal(err)
	}
	if worker.ID != "pc-win" || worker.Listen != "0.0.0.0:7443" || worker.Identity.CA != original.Identity.CA ||
		worker.Identity.Cert == "" || worker.Identity.Key == "" || worker.Relay.URL != "" || worker.Relay.Token != "" {
		t.Fatal("worker configuration does not match LAN pairing")
	}
	status, repeated := request(invite.Token, retryKey)
	if status != http.StatusOK || !bytes.Equal(response, repeated) {
		t.Fatal("same request did not return original enrollment")
	}
	if status, _ := request(invite.Token, strings.Repeat("2", 64)); status != http.StatusConflict {
		t.Fatalf("duplicate request with a different key returned %d", status)
	}
	var updated controllerConfig
	if err := loadConfig(configPath, &updated); err != nil {
		t.Fatal(err)
	}
	if len(updated.Workers) != 1 || updated.Workers[0].ID != "pc-win" ||
		updated.Workers[0].Direct != "https://127.0.0.1:7443" || updated.Identity != original.Identity ||
		updated.CAKey != original.CAKey || updated.Relay != original.Relay || updated.Models["saved"] != original.Models["saved"] {
		t.Fatal("enrollment did not retain the controller config or learn the actual remote IP")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if strings.Contains(log.String(), invite.Token) || strings.Contains(log.String(), original.CAKey) {
		t.Fatal("enrollment log included credentials")
	}
}

func TestEnrollmentRejectsOutsideLANAndExpiry(t *testing.T) {
	h := &enrollmentHandler{
		token: "Bearer test-token", scope: netip.MustParsePrefix("192.168.10.0/24"),
		deadline: time.Now().Add(-time.Second), maxWorkers: 2,
	}
	check := func(addr string, want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, enrollRoute, strings.NewReader(`{"hostname":"pc-win"}`))
		req.RemoteAddr = addr
		req.Header.Set("Authorization", h.token)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.enroll(w, req)
		if w.Code != want {
			t.Fatalf("source %q: got %d, want %d", addr, w.Code, want)
		}
	}
	check("192.168.11.50:39000", http.StatusForbidden)
	check("192.168.10.50:39000", http.StatusGone)
	for _, value := range []string{"0.0.0.0:7991", "8.8.8.8:7991", "localhost:7991", "[::1]:7991"} {
		if _, _, err := enrollmentScope(value); err == nil {
			t.Errorf("accepted non-explicit private IPv4 listener %q", value)
		}
	}
}

func TestControllerWritesSerialize(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "controller.json")
	var active atomic.Int32
	var writes sync.WaitGroup
	for range 4 {
		writes.Go(func() {
			if err := withControllerWrite(configPath, func() error {
				if active.Add(1) != 1 {
					t.Error("two controller writers acquired the configuration lock")
				}
				time.Sleep(5 * time.Millisecond)
				active.Add(-1)
				return nil
			}); err != nil {
				t.Errorf("controller write lock: %v", err)
			}
		})
	}
	writes.Wait()
}

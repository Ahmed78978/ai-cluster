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
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"aicluster/internal/link"
	"github.com/coder/websocket"
)

func TestRemoteInvitationThroughRelay(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	configPath := filepath.Join(dir, "controller.json")
	invitePath := filepath.Join(dir, "remote-invite.json")
	if err := initController(configPath, "ws://"+addr); err != nil {
		t.Fatal(err)
	}
	var original controllerConfig
	if err := loadConfig(configPath, &original); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	relayDone := make(chan error, 1)
	go func() { relayDone <- link.ServeRelay(ctx, addr, original.Relay.Token, "", "") }()
	issuerDone := make(chan error, 1)
	go func() {
		issuerDone <- serveRemoteInvitation(ctx, configPath, "PC-REMOTE", invitePath, time.Minute, io.Discard)
	}()
	var invite enrollmentInvite
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := loadConfig(invitePath, &invite); err == nil && invite.URL != "" {
			break
		}
		select {
		case err := <-issuerDone:
			t.Fatalf("start remote invitation: %v", err)
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("remote invitation file was not created")
		}
	}
	if invite.Token == original.Relay.Token || invite.Claim == original.Relay.Token || invite.Claim == invite.Token ||
		!hashPattern.MatchString(invite.Fingerprint) || !hashPattern.MatchString(invite.Token) || !hashPattern.MatchString(invite.Claim) {
		t.Fatal("invitation did not separate and validate its credentials")
	}
	dial := func(ctx context.Context, endpoint, bearer string) (*websocket.Conn, *http.Response, error) {
		return websocket.Dial(ctx, endpoint, &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": {"Bearer " + bearer}},
		})
	}
	for _, denied := range []struct{ url, token string }{
		{invite.URL, original.Relay.Token},
		{strings.Replace(invite.URL, "/v1/connect/", "/v1/worker/", 1), invite.Token},
		{original.Relay.URL + "/v1/connect/pc-remote", invite.Token},
	} {
		socket, response, err := dial(ctx, denied.url, denied.token)
		if socket != nil {
			_ = socket.CloseNow()
		}
		if err == nil || response == nil || response.StatusCode != http.StatusUnauthorized {
			t.Fatal("relay accepted an invitation outside its assigned channel and connect role")
		}
	}
	transport := &http.Transport{
		DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
			socket, _, err := dial(dialCtx, invite.URL, invite.Token)
			if err != nil {
				return nil, err
			}
			return websocket.NetConn(ctx, socket, websocket.MessageBinary), nil
		},
		TLSClientConfig: &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: true, // The independent invitation pin authenticates the private TLS leaf.
			VerifyConnection: func(state tls.ConnectionState) error {
				sum := sha256.Sum256(state.PeerCertificates[0].Raw)
				if hex.EncodeToString(sum[:]) != invite.Fingerprint {
					return errors.New("unexpected invitation certificate")
				}
				return nil
			},
		},
	}
	defer transport.CloseIdleConnections()
	httpClient := &http.Client{Transport: transport, Timeout: 3 * time.Second}
	register := func(hostname, claim, key string, want int) []byte {
		t.Helper()
		data, err := json.Marshal(map[string]string{"hostname": hostname})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://127.0.0.1"+enrollRoute, bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		req.Close = true
		req.Header.Set("Authorization", "Bearer "+claim)
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		reply, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want {
			t.Fatalf("registration response HTTP %d, expected %d: %v", resp.StatusCode, want, err)
		}
		if want == http.StatusOK && (resp.Header.Get("Content-Length") != strconv.Itoa(len(reply)) ||
			resp.Header.Get("Content-Encoding") != "") {
			t.Fatal("successful enrollment did not use a fixed uncompressed Content-Length")
		}
		return reply
	}
	retryKey := strings.Repeat("a", 64)
	register("PC-REMOTE", invite.Token, retryKey, http.StatusUnauthorized)
	register("OTHER-PC", invite.Claim, retryKey, http.StatusForbidden)
	first := register("PC-REMOTE", invite.Claim, retryKey, http.StatusOK)
	repeated := register("pc-remote", invite.Claim, retryKey, http.StatusOK)
	if !bytes.Equal(first, repeated) {
		t.Fatal("same invitation retry did not recover the original credentials")
	}
	register("PC-REMOTE", invite.Claim, strings.Repeat("b", 64), http.StatusConflict)
	var paired workerConfig
	if err := json.Unmarshal(first, &paired); err != nil {
		t.Fatal(err)
	}
	if paired.ID != "pc-remote" || paired.Listen != "" || paired.Relay != original.Relay ||
		paired.Identity.CA != original.Identity.CA || paired.Identity.Key == original.CAKey || paired.Identity.Key == "" {
		t.Fatal("claim did not return the intended worker-only configuration")
	}
	var updated controllerConfig
	if err := loadConfig(configPath, &updated); err != nil {
		t.Fatal(err)
	}
	if len(updated.Workers) != 1 || updated.Workers[0].ID != paired.ID || updated.Workers[0].Direct != "" ||
		updated.Identity != original.Identity || updated.CAKey != original.CAKey {
		t.Fatal("remote registration did not preserve controller and add only the approved peer")
	}

	workerReady := make(chan struct{})
	workerDone := make(chan error, 1)
	handler := http.NewServeMux()
	handler.HandleFunc("GET /v1/ping", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	go func() {
		workerDone <- link.ServeWorkerReady(ctx, paired.Identity, paired.ID, paired.Listen, paired.Relay, handler,
			func() { close(workerReady) })
	}()
	select {
	case <-workerReady:
	case err := <-workerDone:
		t.Fatalf("enrolled worker did not register: %v", err)
	case <-ctx.Done():
		t.Fatal("enrolled worker did not register before the deadline")
	}
	client, err := link.Connect(ctx, updated.Identity, updated.Workers[0], updated.Relay)
	if err != nil || client.Route != "relay" {
		t.Fatalf("controller could not authenticate and reach enrolled worker over relay: %v", err)
	}
	client.HTTP.CloseIdleConnections()
	cancel()
	for _, done := range []chan error{workerDone, issuerDone, relayDone} {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

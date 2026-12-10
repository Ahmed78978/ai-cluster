package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"aicluster/internal/link"
)

func serveRemoteInvitation(ctx context.Context, configPath, workerName, invitePath string, ttl time.Duration, out io.Writer) error {
	name := strings.ToLower(strings.TrimSpace(workerName))
	if !namePattern.MatchString(name) || name == "controller" || invitePath == "" {
		return errors.New("enroll-remote requires --worker NAME (the target PC name) and --invite FILE")
	}
	if ttl < time.Second || ttl > link.MaxRemoteInviteTTL {
		return errors.New("remote invitation lifetime must be between 1 second and 30 minutes")
	}
	var config controllerConfig
	if err := loadConfig(configPath, &config); err != nil {
		return err
	}
	if config.Identity.CA == "" || config.CAKey == "" || config.Relay.URL == "" || config.Relay.Token == "" {
		return errors.New("initialize the controller and configure its relay before inviting remote workers")
	}
	for _, peer := range config.Workers {
		if peer.ID == name {
			return fmt.Errorf("worker %q already paired", name)
		}
	}
	deadline := time.Now().Add(ttl).Truncate(time.Second)
	channel, endpoint, scopedToken, err := link.NewRemoteInvite(config.Relay, deadline)
	if err != nil {
		return err
	}
	cert, fingerprint, err := enrollmentCertificate(netip.MustParseAddr("127.0.0.1"), deadline)
	if err != nil {
		return err
	}
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	claim := hex.EncodeToString(nonce[:])
	approved := &remoteEnrollmentHandler{
		configPath: configPath, name: name, expectedRelay: config.Relay,
		authorization: "Bearer " + claim, expiry: deadline,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+enrollRoute, approved.enroll)
	window, cancel := context.WithDeadline(ctx, deadline)
	ready := make(chan struct{})
	done := make(chan struct{})
	var serveErr error
	go func() {
		serveErr = link.ServeRemoteEnrollment(window, config.Relay, channel, cert, mux,
			sync.OnceFunc(func() { close(ready) }))
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()
	connectTimeout := time.NewTimer(45 * time.Second)
	defer connectTimeout.Stop()
	select {
	case <-ready:
	case <-done:
		if serveErr != nil {
			return serveErr
		}
		return errors.New("remote enrollment session stopped before connecting")
	case <-connectTimeout.C:
		return errors.New("controller did not register the temporary enrollment channel with the relay")
	case <-window.Done():
		return window.Err()
	}
	invite := enrollmentInvite{URL: endpoint, Fingerprint: fingerprint, Token: scopedToken, Claim: claim}
	if err := saveEnrollmentInvite(invitePath, invite); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "Remote invitation for %s expires at %s. Private invitation file %s\n",
		name, deadline.Format(time.RFC3339), invitePath); err != nil {
		return err
	}
	<-done
	return serveErr
}

type remoteEnrollmentHandler struct {
	configPath    string
	name          string
	expectedRelay link.RelayConfig
	authorization string
	expiry        time.Time

	mu    sync.Mutex
	key   string
	reply []byte
}

func (h *remoteEnrollmentHandler) enroll(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	auth := r.Header.Values("Authorization")
	if len(auth) != 1 || subtle.ConstantTimeCompare([]byte(auth[0]), []byte(h.authorization)) != 1 {
		http.Error(w, "valid enrollment claim required", http.StatusUnauthorized)
		return
	}
	keys := r.Header.Values("Idempotency-Key")
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if len(keys) != 1 || !validEnrollmentKey(keys[0]) || err != nil || kind != "application/json" ||
		r.URL.ForceQuery || r.URL.RawQuery != "" {
		http.Error(w, "invalid enrollment request", http.StatusBadRequest)
		return
	}
	var body struct {
		Hostname string `json:"hostname"`
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(5 * time.Second))
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		http.Error(w, "invalid enrollment request", http.StatusBadRequest)
		return
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		http.Error(w, "invalid enrollment request", http.StatusBadRequest)
		return
	}
	if strings.ToLower(body.Hostname) != h.name {
		http.Error(w, "this invitation belongs to a different computer", http.StatusForbidden)
		return
	}
	reply, status, err := h.issue(r.Context(), keys[0])
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(reply)))
	_, _ = w.Write(reply)
}

func (h *remoteEnrollmentHandler) issue(ctx context.Context, key string) ([]byte, int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !time.Now().Before(h.expiry) {
		return nil, http.StatusGone, errors.New("invitation expired")
	}
	if h.reply != nil {
		if subtle.ConstantTimeCompare([]byte(key), []byte(h.key)) == 1 {
			return h.reply, http.StatusOK, nil
		}
		return nil, http.StatusConflict, errors.New("invitation already used")
	}
	var reply []byte
	err := withControllerWrite(h.configPath, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var config controllerConfig
		if err := loadConfig(h.configPath, &config); err != nil {
			return err
		}
		if config.Relay != h.expectedRelay {
			return errors.New("relay configuration changed during enrollment")
		}
		worker, err := prepareWorker(config, h.name, "", "", nil)
		if err != nil {
			return err
		}
		reply, err = json.Marshal(worker)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		config.Workers = append(config.Workers, link.Peer{ID: h.name})
		return saveConfig(h.configPath, config, true)
	})
	if errors.Is(err, errPairConflict) {
		return nil, http.StatusConflict, errors.New("computer already paired")
	}
	if err != nil {
		return nil, http.StatusInternalServerError, errors.New("could not save remote enrollment")
	}
	h.key, h.reply = key, reply
	return reply, http.StatusOK, nil
}

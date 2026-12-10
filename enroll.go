package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"aicluster/internal/link"
)

const enrollRoute = "/v1/enroll"
const enrollmentWorkerPort = "7443"

type enrollmentInvite struct {
	URL         string `json:"url"`
	Fingerprint string `json:"fingerprint"`
	Token       string `json:"token"`
	Claim       string `json:"claim,omitempty"`
}

func serveEnrollment(ctx context.Context, configPath, listen, invitePath string, ttl time.Duration, maxWorkers int, out io.Writer) error {
	if listen == "" || invitePath == "" {
		return errors.New("enroll requires --listen IPv4:PORT and --invite FILE")
	}
	if ttl <= 0 || ttl > 24*time.Hour || maxWorkers < 1 || maxWorkers > 64 {
		return errors.New("enrollment requires a positive --ttl of at most 24h and --max-workers between 1 and 64")
	}
	ip, scope, err := enrollmentScope(listen)
	if err != nil {
		return err
	}
	var config controllerConfig
	if err := loadConfig(configPath, &config); err != nil {
		return err
	}
	if config.Identity.CA == "" || config.CAKey == "" {
		return errors.New("initialize the controller before opening enrollment")
	}
	ln, err := net.Listen("tcp4", listen)
	if err != nil {
		return fmt.Errorf("listen for LAN enrollment: %w", err)
	}
	defer ln.Close()

	deadline := time.Now().Add(ttl)
	cert, fingerprint, err := enrollmentCertificate(ip, deadline)
	if err != nil {
		return err
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return err
	}
	invite := enrollmentInvite{
		URL:         "https://" + ln.Addr().String() + enrollRoute,
		Fingerprint: fingerprint,
		Token:       hex.EncodeToString(secret[:]),
	}
	if err := saveEnrollmentInvite(invitePath, invite); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "LAN enrollment open until %s for up to %d workers. Private invitation file %s\n",
		deadline.Format(time.RFC3339), maxWorkers, invitePath); err != nil {
		return err
	}

	mux := http.NewServeMux()
	handler := &enrollmentHandler{
		configPath: configPath, scope: scope, token: "Bearer " + invite.Token,
		deadline: deadline, maxWorkers: maxWorkers, issued: make(map[string]issuedWorker),
	}
	mux.HandleFunc("POST "+enrollRoute, handler.enroll)
	server := &http.Server{
		Handler: mux, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 8 * time.Second,
		WriteTimeout: 10 * time.Second, IdleTimeout: 12 * time.Second, MaxHeaderBytes: 8 << 10,
		ErrorLog:  log.New(io.Discard, "", 0),
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
	}
	window, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	shutdown := make(chan struct{})
	stop := context.AfterFunc(window, func() {
		defer close(shutdown)
		grace, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := server.Shutdown(grace); err != nil {
			_ = server.Close()
		}
	})
	err = server.ServeTLS(ln, "", "")
	if !stop() {
		<-shutdown
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve LAN enrollment: %w", err)
	}
	return nil
}

func enrollmentScope(listen string) (netip.Addr, netip.Prefix, error) {
	host, port, err := net.SplitHostPort(listen)
	ip, ipErr := netip.ParseAddr(host)
	_, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || ipErr != nil || portErr != nil || !ip.Is4() || !(ip.IsPrivate() || ip.IsLoopback()) {
		return netip.Addr{}, netip.Prefix{}, errors.New("enrollment listen address must be a private or loopback IPv4 address and port")
	}
	if ip.IsLoopback() {
		return ip, netip.PrefixFrom(ip, 8).Masked(), nil
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return netip.Addr{}, netip.Prefix{}, fmt.Errorf("inspect controller network interfaces: %w", err)
	}
	for _, addr := range addrs {
		prefix, err := netip.ParsePrefix(addr.String())
		if err == nil && prefix.Addr() == ip {
			return ip, prefix.Masked(), nil
		}
	}
	return netip.Addr{}, netip.Prefix{}, errors.New("enrollment IPv4 is not assigned to this controller")
}

func enrollmentCertificate(ip netip.Addr, deadline time.Time) (tls.Certificate, string, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	template := &x509.Certificate{
		Subject:   pkix.Name{CommonName: "AI Cluster LAN Enrollment"},
		NotBefore: time.Now().Add(-5 * time.Minute), NotAfter: deadline,
		IPAddresses: []net.IP{net.IP(ip.AsSlice())},
		KeyUsage:    x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, "", fmt.Errorf("create enrollment TLS certificate: %w", err)
	}
	fingerprint := sha256.Sum256(der)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, hex.EncodeToString(fingerprint[:]), nil
}

func saveEnrollmentInvite(path string, invite enrollmentInvite) error {
	data, err := json.MarshalIndent(invite, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	file, err := newPrivateInviteFile(path)
	if err != nil {
		return fmt.Errorf("create private invite file: %w", err)
	}
	_, writeErr := file.Write(append(data, '\n'))
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}

type issuedWorker struct {
	ip    netip.Addr
	key   string
	reply []byte
}

type enrollmentHandler struct {
	configPath string
	scope      netip.Prefix
	token      string
	deadline   time.Time
	maxWorkers int

	mu     sync.Mutex
	issued map[string]issuedWorker
}

func (h *enrollmentHandler) enroll(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	received := r.Header.Values("Authorization")
	if len(received) != 1 || subtle.ConstantTimeCompare([]byte(received[0]), []byte(h.token)) != 1 {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "valid invitation required", http.StatusUnauthorized)
		return
	}
	host, _, hostErr := net.SplitHostPort(r.RemoteAddr)
	ip, ipErr := netip.ParseAddr(host)
	if hostErr != nil || ipErr != nil || !h.scope.Contains(ip) || !(ip.IsPrivate() || ip.IsLoopback()) {
		http.Error(w, "enrollment connects only from the controller's LAN", http.StatusForbidden)
		return
	}
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || kind != "application/json" || r.URL.ForceQuery || r.URL.RawQuery != "" {
		http.Error(w, "send a JSON hostname to the enrollment endpoint", http.StatusBadRequest)
		return
	}
	var payload struct {
		Hostname string `json:"hostname"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil {
		http.Error(w, "invalid enrollment request", http.StatusBadRequest)
		return
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		http.Error(w, "invalid enrollment request", http.StatusBadRequest)
		return
	}
	name := strings.ToLower(payload.Hostname)
	if !namePattern.MatchString(name) || name == "controller" {
		http.Error(w, "computer name must be a DNS label other than controller", http.StatusBadRequest)
		return
	}
	keys := r.Header.Values("Idempotency-Key")
	key := ""
	if len(keys) != 0 {
		if len(keys) != 1 || !validEnrollmentKey(keys[0]) {
			http.Error(w, "invalid enrollment retry key", http.StatusBadRequest)
			return
		}
		key = keys[0]
	}
	reply, status, err := h.issue(r.Context(), name, ip, key)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(reply)
}

func validEnrollmentKey(key string) bool {
	if len(key) != 32 && len(key) != 64 {
		return false
	}
	_, err := hex.DecodeString(key)
	return err == nil
}

func (h *enrollmentHandler) issue(ctx context.Context, name string, ip netip.Addr, key string) ([]byte, int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !time.Now().Before(h.deadline) {
		return nil, http.StatusGone, errors.New("enrollment invitation has expired")
	}
	if issued, ok := h.issued[name]; ok {
		if key != "" && ip == issued.ip && subtle.ConstantTimeCompare([]byte(key), []byte(issued.key)) == 1 {
			return issued.reply, http.StatusOK, nil
		}
		return nil, http.StatusConflict, errors.New("this computer name is already enrolled")
	}
	if len(h.issued) >= h.maxWorkers {
		return nil, http.StatusTooManyRequests, errors.New("enrollment invitation has reached its worker limit")
	}

	direct := "https://" + net.JoinHostPort(ip.String(), enrollmentWorkerPort)
	var reply []byte
	err := withControllerWrite(h.configPath, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var config controllerConfig
		if err := loadConfig(h.configPath, &config); err != nil {
			return err
		}
		worker, err := prepareWorker(config, name, direct, "0.0.0.0:"+enrollmentWorkerPort, nil)
		if err != nil {
			return err
		}
		// LAN enrollment does not send relay credentials or activate a relay worker.
		worker.Relay = link.RelayConfig{}
		reply, err = json.Marshal(worker)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		config.Workers = append(config.Workers, link.Peer{ID: name, Direct: direct})
		return saveConfig(h.configPath, config, true)
	})
	if errors.Is(err, errPairConflict) {
		return nil, http.StatusConflict, errors.New("worker name or address is already paired")
	}
	if err != nil {
		return nil, http.StatusInternalServerError, errors.New("could not save controller enrollment")
	}
	h.issued[name] = issuedWorker{ip: ip, key: key, reply: reply}
	return reply, http.StatusOK, nil
}

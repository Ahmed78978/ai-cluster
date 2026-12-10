package updatepkg

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"regexp"
	"time"
)

const approvalDomain = "aicluster:worker-update-approval:v1\x00"

var workerIDPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

type Approval struct {
	Manifest  Manifest `json:"manifest"`
	Worker    string   `json:"worker"`
	Signature string   `json:"signature"`
}

// Sign authorizes one enrolled worker to install the identified release binary.
func Sign(m Manifest, worker, caPEM, caKeyPEM string) (Approval, error) {
	approval := Approval{Manifest: m, Worker: worker}
	sum, err := approval.digest()
	if err != nil {
		return Approval{}, err
	}
	public, err := approvalKey(caPEM)
	if err != nil {
		return Approval{}, err
	}
	block, rest := pem.Decode([]byte(caKeyPEM))
	if block == nil || block.Type != "PRIVATE KEY" || len(bytes.TrimSpace(rest)) != 0 {
		return Approval{}, errors.New("invalid cluster CA private key PEM")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return Approval{}, fmt.Errorf("parse cluster CA private key: %w", err)
	}
	private, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || !public.Equal(&private.PublicKey) {
		return Approval{}, errors.New("cluster CA private key does not match the pinned certificate")
	}
	signature, err := ecdsa.SignASN1(rand.Reader, private, sum[:])
	if err != nil {
		return Approval{}, fmt.Errorf("sign update approval: %w", err)
	}
	approval.Signature = base64.RawStdEncoding.EncodeToString(signature)
	return approval, nil
}

// Verify checks the approval against the worker's pinned CA and target identity.
// Callers enforce monotonic versions and validate the uploaded binary separately.
func Verify(a Approval, caPEM, worker, goos, goarch string) error {
	sum, err := a.digest()
	if err != nil {
		return err
	}
	if a.Worker != worker || a.Manifest.OS != goos || a.Manifest.Arch != goarch {
		return errors.New("update approval does not match this worker and platform")
	}
	public, err := approvalKey(caPEM)
	if err != nil {
		return err
	}
	if a.Signature == "" || len(a.Signature) > 96 {
		return errors.New("invalid update approval signature")
	}
	signature, err := base64.RawStdEncoding.Strict().DecodeString(a.Signature)
	if err != nil || base64.RawStdEncoding.EncodeToString(signature) != a.Signature ||
		!ecdsa.VerifyASN1(public, sum[:], signature) {
		return errors.New("invalid update approval signature")
	}
	return nil
}

func (a Approval) digest() ([sha256.Size]byte, error) {
	if err := a.Manifest.validate(); err != nil {
		return [sha256.Size]byte{}, err
	}
	if a.Worker == "controller" || !workerIDPattern.MatchString(a.Worker) {
		return [sha256.Size]byte{}, errors.New("invalid approval worker ID")
	}
	payload, err := json.Marshal(struct {
		Manifest Manifest `json:"manifest"`
		Worker   string   `json:"worker"`
	}{Manifest: a.Manifest, Worker: a.Worker})
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256(append([]byte(approvalDomain), payload...)), nil
}

func approvalKey(caPEM string) (*ecdsa.PublicKey, error) {
	block, rest := pem.Decode([]byte(caPEM))
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("invalid pinned cluster CA certificate PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse pinned cluster CA certificate: %w", err)
	}
	key, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !cert.IsCA || cert.KeyUsage&x509.KeyUsageCertSign == 0 || !ok || key.Curve != elliptic.P256() {
		return nil, errors.New("update approval requires the cluster's P-256 CA certificate")
	}
	now := time.Now()
	if now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
		return nil, errors.New("pinned cluster CA certificate is outside its validity period")
	}
	return key, nil
}

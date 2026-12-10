package link

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"time"
)

const controllerName = "controller"

var workerName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

type Identity struct {
	CA   string `json:"ca"`
	Cert string `json:"cert"`
	Key  string `json:"key"`
}

// NewCluster creates a private CA and an identity for authenticating to workers.
// The CA key belongs on the controller and is only used to issue identities.
func NewCluster() (controller Identity, caKey string, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return Identity{}, "", err
	}
	serial, err := serialNumber()
	if err != nil {
		return Identity{}, "", err
	}
	now := time.Now()
	ca := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "Local AI Cluster CA"},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, key.Public(), key)
	if err != nil {
		return Identity{}, "", err
	}
	ca, err = x509.ParseCertificate(caDER)
	if err != nil {
		return Identity{}, "", err
	}
	caPEM := pemString("CERTIFICATE", caDER)
	controller, err = issueIdentity(ca, key, caPEM, controllerName, x509.ExtKeyUsageClientAuth)
	if err != nil {
		return Identity{}, "", err
	}
	caKey, err = privatePEM(key)
	if err != nil {
		return Identity{}, "", err
	}
	return controller, caKey, nil
}

// NewWorker issues a TLS server identity for an enrolled worker.
func NewWorker(controller Identity, caKey, id string) (Identity, error) {
	if !validWorker(id) {
		return Identity{}, fmt.Errorf("invalid worker ID %q", id)
	}
	block, _ := pem.Decode([]byte(controller.CA))
	if block == nil || block.Type != "CERTIFICATE" {
		return Identity{}, errors.New("invalid cluster CA certificate PEM")
	}
	ca, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return Identity{}, fmt.Errorf("parse cluster CA: %w", err)
	}
	block, _ = pem.Decode([]byte(caKey))
	if block == nil || block.Type != "PRIVATE KEY" {
		return Identity{}, errors.New("invalid cluster CA key PEM")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return Identity{}, fmt.Errorf("parse cluster CA key: %w", err)
	}
	signer, ok := key.(crypto.Signer)
	if !ok || !ca.IsCA {
		return Identity{}, errors.New("cluster CA must be a signing certificate and key")
	}
	return issueIdentity(ca, signer, controller.CA, id, x509.ExtKeyUsageServerAuth)
}

func issueIdentity(ca *x509.Certificate, caKey crypto.Signer, caPEM, id string, usage x509.ExtKeyUsage) (Identity, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return Identity{}, err
	}
	serial, err := serialNumber()
	if err != nil {
		return Identity{}, err
	}
	now := time.Now()
	leaf := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: id},
		NotBefore:    now.Add(-5 * time.Minute),
		NotAfter:     minTime(now.AddDate(5, 0, 0), ca.NotAfter),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
	}
	if usage == x509.ExtKeyUsageServerAuth {
		leaf.DNSNames = []string{id}
	}
	certDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, key.Public(), caKey)
	if err != nil {
		return Identity{}, fmt.Errorf("sign identity: %w", err)
	}
	keyPEM, err := privatePEM(key)
	if err != nil {
		return Identity{}, err
	}
	return Identity{CA: caPEM, Cert: pemString("CERTIFICATE", certDER), Key: keyPEM}, nil
}

func validWorker(id string) bool {
	return id != controllerName && workerName.MatchString(id)
}

func serialNumber() (*big.Int, error) {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	return n.Add(n, big.NewInt(1)), nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func privatePEM(key crypto.Signer) (string, error) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", err
	}
	return pemString("PRIVATE KEY", der), nil
}

func pemString(kind string, der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}))
}

func parseIdentity(id Identity) (tls.Certificate, *x509.CertPool, error) {
	cert, err := tls.X509KeyPair([]byte(id.Cert), []byte(id.Key))
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("load identity: %w", err)
	}
	if cert.Leaf == nil {
		cert.Leaf, err = x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			return tls.Certificate{}, nil, fmt.Errorf("parse certificate: %w", err)
		}
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(id.CA)) {
		return tls.Certificate{}, nil, errors.New("load cluster CA: invalid certificate PEM")
	}
	return cert, roots, nil
}

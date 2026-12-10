package link

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"time"
)

const MaxRemoteInviteTTL = 30 * time.Minute

var remoteInviteName = regexp.MustCompile(`^enroll-v1-([a-f0-9]{8})-[a-f0-9]{32}$`)

// NewRemoteInvite creates the address and relay credential for a temporary
// connect-only channel. The controller must independently authorize enrollment
// inside this channel because holders of the relay key can derive its token.
func NewRemoteInvite(relay RelayConfig, expiry time.Time) (name, endpoint, token string, err error) {
	base, err := relay.endpoint()
	if err != nil {
		return "", "", "", err
	}
	now := time.Now()
	if expiry.Unix() > (1<<32)-1 || !expiry.After(now) || expiry.Sub(now) > MaxRemoteInviteTTL {
		return "", "", "", errors.New("invalid remote invitation expiry")
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", "", "", err
	}
	name = fmt.Sprintf("enroll-v1-%08x-%s", expiry.Unix(), hex.EncodeToString(nonce[:]))
	return name, base.JoinPath("v1", "connect", name).String(), remoteInviteToken(relay.Token, name), nil
}

func remoteInviteExpiry(name string) (time.Time, bool) {
	match := remoteInviteName.FindStringSubmatch(name)
	if match == nil {
		return time.Time{}, false
	}
	seconds, err := strconv.ParseInt(match[1], 16, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(seconds, 0), true
}

func remoteInviteToken(relayToken, name string) string {
	mac := hmac.New(sha256.New, []byte(relayToken))
	_, _ = mac.Write([]byte("aicluster:remote-enrollment:v1\x00" + name))
	return hex.EncodeToString(mac.Sum(nil))
}

// ServeRemoteEnrollment runs the controller's temporary enrollment handler
// through an outbound relay connection, without opening a local listener.
// The installer validates the supplied certificate through its invitation pin.
func ServeRemoteEnrollment(ctx context.Context, relay RelayConfig, name string, cert tls.Certificate, handler http.Handler, ready func()) error {
	expiry, ok := remoteInviteExpiry(name)
	if !ok || !expiry.After(time.Now()) || len(cert.Certificate) == 0 || cert.PrivateKey == nil || handler == nil {
		return errors.New("invalid remote enrollment session")
	}
	base, err := relay.endpoint()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithDeadline(ctx, expiry)
	defer cancel()
	config := &tls.Config{
		MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"},
		Certificates: []tls.Certificate{cert},
	}
	runWorkerRelay(ctx, name, relay, base, config, handler, ready)
	return nil
}

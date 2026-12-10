package link

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Peer struct {
	ID     string `json:"id"`
	Direct string `json:"direct,omitempty"`
}

type RelayConfig struct {
	URL   string `json:"url,omitempty"`
	Token string `json:"token,omitempty"`
}

type Client struct {
	HTTP    *http.Client
	BaseURL string
	Route   string
}

// Connect probes the worker over the direct route, then over the relay if
// configured. Either route authenticates the same worker and supports upgrades.
func Connect(ctx context.Context, controller Identity, peer Peer, relay RelayConfig) (*Client, error) {
	if !validWorker(peer.ID) {
		return nil, fmt.Errorf("invalid worker ID %q", peer.ID)
	}
	cert, roots, err := parseIdentity(controller)
	if err != nil {
		return nil, err
	}
	config := &tls.Config{
		MinVersion:   tls.VersionTLS12,
		NextProtos:   []string{"http/1.1"},
		ServerName:   peer.ID,
		RootCAs:      roots,
		Certificates: []tls.Certificate{cert},
	}
	var directErr error
	if peer.Direct != "" {
		endpoint, err := parseEndpoint(peer.Direct)
		switch {
		case err != nil:
			directErr = err
		case endpoint.Scheme != "https" || strings.TrimRight(endpoint.Path, "/") != "":
			directErr = errors.New("direct endpoint must be https://host:port")
		default:
			client := newClient(config, "direct", strings.TrimRight(endpoint.String(), "/"), nil)
			directErr = client.probe(ctx, 2*time.Second)
			if directErr == nil {
				return client, nil
			}
		}
		directErr = fmt.Errorf("direct: %w", directErr)
	}
	if relay.URL != "" {
		base, err := relay.endpoint()
		if err != nil {
			return nil, errors.Join(directErr, err)
		}
		relayClient := newRelayClient(base.Scheme == "ws")
		dial := func(ctx context.Context, _, addr string) (net.Conn, error) {
			if addr != net.JoinHostPort(peer.ID, "443") {
				return nil, fmt.Errorf("unexpected relay destination %q", addr)
			}
			handshake, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			return relay.dial(handshake, context.Background(), relayClient, base, "connect", peer.ID)
		}
		client := newClient(config, "relay", "https://"+peer.ID, dial)
		if err := client.probe(ctx, 6*time.Second); err != nil {
			return nil, errors.Join(directErr, fmt.Errorf("relay: %w", err))
		}
		return client, nil
	}
	if directErr != nil {
		return nil, directErr
	}
	return nil, errors.New("worker has no direct endpoint or relay")
}

func newClient(config *tls.Config, route, base string, dial func(context.Context, string, string) (net.Conn, error)) *Client {
	if dial == nil {
		dial = (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	transport := &http.Transport{
		DialContext:         dial,
		TLSClientConfig:     config,
		TLSHandshakeTimeout: 5 * time.Second,
		IdleConnTimeout:     30 * time.Second,
		MaxIdleConnsPerHost: 2,
	}
	return &Client{
		HTTP:    &http.Client{Transport: transport, CheckRedirect: noRedirect},
		BaseURL: base,
		Route:   route,
	}
}

func (client *Client) probe(ctx context.Context, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, client.BaseURL+"/v1/ping", nil)
	if err != nil {
		return err
	}
	resp, err := client.HTTP.Do(req)
	if err != nil {
		client.HTTP.CloseIdleConnections()
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_ = resp.Body.Close()
		client.HTTP.CloseIdleConnections()
		return fmt.Errorf("worker health check: HTTP %d", resp.StatusCode)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

func parseEndpoint(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("invalid endpoint URL")
	}
	if u.Hostname() == "" || u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("endpoint requires a host and accepts no credentials, query, or fragment")
	}
	return u, nil
}

func loopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func noRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

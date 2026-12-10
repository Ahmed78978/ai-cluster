package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"aicluster/internal/link"
)

type controllerConfig struct {
	Identity link.Identity
	CAKey    string
	Relay    link.RelayConfig
	Workers  []link.Peer
	Models   map[string]assignment
}

type workerConfig struct {
	ID       string           `json:"id"`
	Listen   string           `json:"listen"`
	Identity link.Identity    `json:"identity"`
	Relay    link.RelayConfig `json:"relay"`
	Devices  []string         `json:"devices,omitempty"`
}

type assignment struct {
	Path    string
	Worker  string
	Workers string
}

var namePattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
var hashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
var runtimeDevicePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)

func defaultConfigPath() string {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return "controller.json"
	}
	return filepath.Join(configDir, "AICluster", "controller.json")
}

func loadConfig(path string, config any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, config)
}

func writeFile(path string, data []byte, replace bool) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	if !replace {
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		_, writeErr := file.Write(data)
		return errors.Join(writeErr, file.Close())
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".aicluster-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, writeErr := temp.Write(data)
	if err := errors.Join(writeErr, temp.Close()); err != nil {
		return err
	}
	return os.Rename(temp.Name(), path)
}

func saveConfig(path string, config any, replace bool) error {
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(path, append(data, '\n'), replace)
}

func initController(path, relayURL string) error {
	var relay link.RelayConfig
	if relayURL != "" {
		var err error
		relay, err = relaySetting(relay, relayURL)
		if err != nil {
			return err
		}
	}
	identity, key, err := link.NewCluster()
	if err != nil {
		return err
	}
	return saveConfig(path, controllerConfig{Identity: identity, CAKey: key, Relay: relay}, false)
}

func relaySetting(current link.RelayConfig, raw string) (link.RelayConfig, error) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || parsed.ForceQuery ||
		parsed.RawQuery != "" || strings.Contains(raw, "#") || strings.HasSuffix(parsed.Host, ":") ||
		(parsed.Scheme != "wss" && (parsed.Scheme != "ws" || parsed.Hostname() != "127.0.0.1")) {
		return current, errors.New("relay URL must be wss://HOST[:PORT][/prefix] without credentials, query or fragment. Plaintext ws is allowed only for 127.0.0.1")
	}
	if port := parsed.Port(); port != "" {
		value, err := strconv.ParseUint(port, 10, 16)
		if err != nil || value == 0 {
			return current, errors.New("relay URL port must be between 1 and 65535")
		}
	}
	if current.Token == "" {
		var token [32]byte
		if _, err := rand.Read(token[:]); err != nil {
			return current, err
		}
		current.Token = hex.EncodeToString(token[:])
	}
	current.URL = parsed.String()
	return current, nil
}

func configureRelay(path, relayURL string, out io.Writer) error {
	var config controllerConfig
	if err := loadConfig(path, &config); err != nil {
		return err
	}
	if relayURL != "" {
		relay, err := relaySetting(config.Relay, relayURL)
		if err != nil {
			return err
		}
		if relay != config.Relay {
			config.Relay = relay
			if err := saveConfig(path, config, true); err != nil {
				return err
			}
		}
	}
	if config.Relay.URL == "" {
		_, err := fmt.Fprintln(out, "No relay configured")
		return err
	}
	// Earlier releases accepted URLs with userinfo, queries and fragments.
	parsed, err := url.Parse(config.Relay.URL)
	if err != nil || parsed.Hostname() == "" {
		return errors.New("stored relay URL is invalid")
	}
	parsed.User = nil
	parsed.RawQuery, parsed.Fragment, parsed.RawFragment = "", "", ""
	parsed.ForceQuery = false
	_, err = fmt.Fprintln(out, parsed.String())
	return err
}

func pair(path, name, direct, output, listen string, devices []string) error {
	var config controllerConfig
	if err := loadConfig(path, &config); err != nil {
		return err
	}
	worker, err := prepareWorker(config, name, direct, listen, devices)
	if err != nil {
		return err
	}
	if err := saveConfig(output, worker, false); err != nil {
		return err
	}
	config.Workers = append(config.Workers, link.Peer{ID: name, Direct: direct})
	if err := saveConfig(path, config, true); err != nil {
		return errors.Join(err, os.Remove(output))
	}
	return nil
}

var errPairConflict = errors.New("worker is already paired")

func prepareWorker(config controllerConfig, name, direct, listen string, devices []string) (workerConfig, error) {
	if !namePattern.MatchString(name) || name == "controller" {
		return workerConfig{}, errors.New("worker name must be a lowercase DNS label other than controller")
	}
	if direct == "" && config.Relay.URL == "" {
		return workerConfig{}, errors.New("specify --direct or configure a relay before pairing")
	}
	if direct != "" {
		parsed, err := url.Parse(direct)
		if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Path != "" {
			return workerConfig{}, errors.New("direct address must be https://HOST[:PORT] with no path")
		}
	}
	if listen != "" {
		if _, _, err := net.SplitHostPort(listen); err != nil {
			return workerConfig{}, fmt.Errorf("invalid worker listen address: %w", err)
		}
	}
	if direct != "" && listen == "" {
		return workerConfig{}, errors.New("a direct address requires a worker listen address")
	}
	seen := make(map[string]bool)
	for _, device := range devices {
		if !runtimeDevicePattern.MatchString(device) || seen[device] {
			return workerConfig{}, fmt.Errorf("invalid or duplicate runtime device %q", device)
		}
		seen[device] = true
	}
	for _, peer := range config.Workers {
		if peer.ID == name {
			return workerConfig{}, fmt.Errorf("%w: %q", errPairConflict, name)
		}
		if direct != "" && peer.Direct == direct {
			return workerConfig{}, fmt.Errorf("%w: direct address already used by %q", errPairConflict, peer.ID)
		}
	}
	identity, err := link.NewWorker(config.Identity, config.CAKey, name)
	if err != nil {
		return workerConfig{}, err
	}
	return workerConfig{ID: name, Listen: listen, Identity: identity, Relay: config.Relay, Devices: devices}, nil
}

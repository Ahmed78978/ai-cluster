package main

import (
	"bytes"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"aicluster/internal/link"
)

func TestConfigureRelayPreservesControllerAndPairing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "controller.json")
	oldPairing := filepath.Join(dir, "gpu-one.json")
	if err := initController(path, ""); err != nil {
		t.Fatal(err)
	}
	if err := pair(path, "gpu-one", "https://192.168.1.10:7443", oldPairing, "0.0.0.0:7443", []string{"Vulkan1"}); err != nil {
		t.Fatal(err)
	}
	var original controllerConfig
	if err := loadConfig(path, &original); err != nil {
		t.Fatal(err)
	}
	original.Models = map[string]assignment{"chat": {Worker: "gpu-one", Path: "chat.gguf"}}
	if err := saveConfig(path, original, true); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := configureRelay(path, "", &out); err != nil || out.String() != "No relay configured\n" {
		t.Fatalf("initial status = %q, %v", out.String(), err)
	}
	firstURL := "ws://127.0.0.1:7444"
	out.Reset()
	if err := configureRelay(path, firstURL, &out); err != nil || out.String() != firstURL+"\n" {
		t.Fatalf("configured URL = %q, %v", out.String(), err)
	}
	var first controllerConfig
	if err := loadConfig(path, &first); err != nil {
		t.Fatal(err)
	}
	if first.Relay.URL != firstURL || !hashPattern.MatchString(first.Relay.Token) {
		t.Fatal("first relay did not receive a valid token")
	}
	if first.Identity != original.Identity || first.CAKey != original.CAKey ||
		!reflect.DeepEqual(first.Workers, original.Workers) || !reflect.DeepEqual(first.Models, original.Models) {
		t.Fatal("configuring a relay changed existing controller data")
	}
	publicURL := "wss://relay.example.com:8443/cluster"
	out.Reset()
	if err := configureRelay(path, publicURL, &out); err != nil || out.String() != publicURL+"\n" {
		t.Fatalf("changed URL = %q, %v", out.String(), err)
	}
	var changed controllerConfig
	if err := loadConfig(path, &changed); err != nil {
		t.Fatal(err)
	}
	first.Relay.URL = publicURL
	if !reflect.DeepEqual(first, changed) {
		t.Fatal("changing the relay URL modified its existing token or controller data")
	}
	newPairing := filepath.Join(dir, "gpu-two.json")
	if err := pair(path, "gpu-two", "", newPairing, "", nil); err != nil {
		t.Fatal(err)
	}
	var before, after workerConfig
	if err := loadConfig(oldPairing, &before); err != nil {
		t.Fatal(err)
	}
	if err := loadConfig(newPairing, &after); err != nil {
		t.Fatal(err)
	}
	if before.Relay.URL != "" || after.Relay != changed.Relay || after.Identity.CA != original.Identity.CA {
		t.Fatal("relay change did not preserve old pairing and propagate to the new pairing")
	}
}

func TestRelayStatusRedactsLegacyCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.json")
	config := controllerConfig{Relay: link.RelayConfig{
		URL:   "wss://private-user:private-password@relay.example.com/cluster?key=private-query#private-fragment",
		Token: "private-token",
	}}
	if err := saveConfig(path, config, false); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := configureRelay(path, "", &out); err != nil {
		t.Fatal(err)
	}
	if out.String() != "wss://relay.example.com/cluster\n" {
		t.Fatal("relay status did not return the sanitized URL")
	}
}

func TestRelayURLRejectsNonlocalPlaintextAndCredentials(t *testing.T) {
	for _, raw := range []string{
		"ws://example.com:7444", "ws://192.168.1.10:7444", "https://example.com",
		"wss://user:private-password@example.com", "wss://example.com/?key=private-token",
		"wss://example.com:0", "wss://example.com:65536", "wss://example.com/#fragment",
	} {
		_, err := relaySetting(link.RelayConfig{}, raw)
		if err == nil {
			t.Errorf("accepted invalid relay URL %q", raw)
		} else if strings.Contains(err.Error(), "private-password") || strings.Contains(err.Error(), "private-token") {
			t.Fatal("relay URL error exposed credentials")
		}
	}
}

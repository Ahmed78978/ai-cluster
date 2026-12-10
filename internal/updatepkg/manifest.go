// Package updatepkg validates AICluster release packages and their worker-specific approvals.
package updatepkg

import (
	"bytes"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const MaxBinarySize = 32 << 20

type Manifest struct {
	App     string `json:"app"`
	Version string `json:"version"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
}

func (m Manifest) validate() error {
	if m.App != "aicluster" {
		return errors.New("release manifest has the wrong app")
	}
	if m.OS != "windows" && m.OS != "linux" || m.Arch != "amd64" {
		return fmt.Errorf("unsupported release target %s/%s", m.OS, m.Arch)
	}
	if _, err := parseVersion(m.Version); err != nil {
		return err
	}
	if m.Size <= 0 || m.Size > MaxBinarySize {
		return errors.New("release binary size is outside the supported range")
	}
	digest, err := hex.DecodeString(m.SHA256)
	if err != nil || len(digest) != sha256.Size || hex.EncodeToString(digest) != m.SHA256 {
		return errors.New("release manifest requires a lowercase SHA-256 digest")
	}
	return nil
}

func readManifest(data []byte) (Manifest, error) {
	var m Manifest
	decoder := json.NewDecoder(bytes.NewReader(data))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return m, errors.New("release manifest must be a JSON object")
	}
	fields := map[string]any{
		"app": &m.App, "version": &m.Version, "os": &m.OS,
		"arch": &m.Arch, "sha256": &m.SHA256, "size": &m.Size,
	}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return m, fmt.Errorf("read release manifest field: %w", err)
		}
		name, _ := token.(string)
		field, ok := fields[name]
		if !ok {
			return m, fmt.Errorf("unknown or duplicate release manifest field %q", name)
		}
		delete(fields, name)
		if err := decoder.Decode(field); err != nil {
			return m, fmt.Errorf("read release manifest field %q: %w", name, err)
		}
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return m, errors.New("release manifest must end with a closing brace")
	}
	if len(fields) != 0 {
		return m, errors.New("release manifest is missing required fields")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return m, errors.New("unexpected content after release manifest")
	}
	return m, m.validate()
}

// ValidateBinary checks the digest, size and Go build identity of a worker binary.
func ValidateBinary(man Manifest, data []byte) error {
	if err := man.validate(); err != nil {
		return err
	}
	if int64(len(data)) != man.Size {
		return errors.New("release binary size does not match the manifest")
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != man.SHA256 {
		return errors.New("release binary SHA-256 does not match the manifest")
	}
	switch man.OS {
	case "windows":
		if !bytes.HasPrefix(data, []byte("MZ")) {
			return errors.New("Windows release binary is not a PE executable")
		}
	case "linux":
		if !bytes.HasPrefix(data, []byte("\x7fELF")) {
			return errors.New("Linux release binary is not an ELF executable")
		}
	}
	info, err := buildinfo.Read(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("read release binary Go build info: %w", err)
	}
	if info.Path != "aicluster" || info.Main.Path != "aicluster" {
		return errors.New("release binary is not built from the aicluster main module")
	}
	var goos, goarch string
	for _, setting := range info.Settings {
		switch setting.Key {
		case "GOOS":
			goos = setting.Value
		case "GOARCH":
			goarch = setting.Value
		}
	}
	if goos != man.OS || goarch != man.Arch {
		return fmt.Errorf("binary target %s/%s does not match release target %s/%s", goos, goarch, man.OS, man.Arch)
	}
	return nil
}

// CompareVersion compares three-component unsigned decimal release versions.
func CompareVersion(a, b string) (int, error) {
	left, err := parseVersion(a)
	if err != nil {
		return 0, err
	}
	right, err := parseVersion(b)
	if err != nil {
		return 0, err
	}
	for i, part := range left {
		if part < right[i] {
			return -1, nil
		}
		if part > right[i] {
			return 1, nil
		}
	}
	return 0, nil
}

func parseVersion(version string) ([3]uint64, error) {
	var number [3]uint64
	invalid := errors.New("version must contain exactly three uint32 decimal components")
	if len(version) < 5 || len(version) > 32 {
		return number, invalid
	}
	parts := strings.Split(version, ".")
	if len(parts) != len(number) {
		return number, invalid
	}
	for i, part := range parts {
		if part == "" || len(part) > 1 && part[0] == '0' {
			return number, invalid
		}
		value, err := strconv.ParseUint(part, 10, 32)
		if err != nil {
			return number, invalid
		}
		number[i] = value
	}
	return number, nil
}

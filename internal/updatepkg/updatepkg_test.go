package updatepkg

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"aicluster/internal/link"
)

func TestCompareVersion(t *testing.T) {
	for _, tc := range []struct {
		left, right string
		want        int
	}{{"1.2.9", "1.2.10", -1}, {"2.0.0", "1.43.0", 1}, {"0.0.0", "0.0.0", 0}} {
		got, err := CompareVersion(tc.left, tc.right)
		if err != nil || got != tc.want {
			t.Errorf("CompareVersion(%q, %q) = %d, %v, want %d", tc.left, tc.right, got, err, tc.want)
		}
	}
	for _, invalid := range []string{"1.2", "1.2.3.4", "1.2.3-rc", "01.2.3", "4294967296.1.1", "+1.2.3"} {
		if _, err := CompareVersion(invalid, "0.1.1"); err == nil {
			t.Errorf("accepted malformed version %q", invalid)
		}
	}
}

func TestSignedApprovalBindsReleaseAndWorker(t *testing.T) {
	cluster, key, err := link.NewCluster()
	if err != nil {
		t.Fatal(err)
	}
	otherCluster, otherKey, err := link.NewCluster()
	if err != nil {
		t.Fatal(err)
	}
	m := manifestFor([]byte("binary"), "windows")
	approval, err := Sign(m, "node-a", cluster.CA, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(approval, cluster.CA, "node-a", "windows", "amd64"); err != nil {
		t.Fatal(err)
	}
	if err := Verify(approval, otherCluster.CA, "node-a", "windows", "amd64"); err == nil {
		t.Fatal("accepted approval signed by an unpinned CA")
	}
	if err := Verify(approval, cluster.CA, "node-a", "linux", "amd64"); err == nil {
		t.Fatal("accepted approval for the wrong platform")
	}
	changedWorker := approval
	changedWorker.Worker = "node-b"
	if err := Verify(changedWorker, cluster.CA, "node-b", "windows", "amd64"); err == nil {
		t.Fatal("accepted approval retargeted to another worker")
	}
	approval.Manifest.Version = "2.0.0"
	if err := Verify(approval, cluster.CA, "node-a", "windows", "amd64"); err == nil {
		t.Fatal("accepted modified manifest")
	}
	if _, err := Sign(m, "node-a", cluster.CA, otherKey); err == nil {
		t.Fatal("signed with a key that does not match the CA")
	}
}

func TestArchiveValidatesPackagedBinary(t *testing.T) {
	for _, platform := range []string{"windows", "linux"} {
		t.Run(platform, func(t *testing.T) {
			t.Parallel()
			data := buildFixture(t, platform)
			m := manifestFor(data, platform)
			meta, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			binaryName := "aicluster"
			if platform == "windows" {
				binaryName += ".exe"
			}
			entries := []testEntry{
				{manifestName, meta}, {binaryName, data}, {"runtime/ignored.txt", []byte("not an update payload")},
			}
			path := writeArchive(t, platform, entries)
			got, loaded, err := Load(path)
			if err != nil || got != m || !bytes.Equal(loaded, data) {
				t.Fatalf("Load returned manifest %+v, %d bytes, error %v", got, len(loaded), err)
			}
			data[len(data)-1] ^= 1
			if err := ValidateBinary(m, data); err == nil {
				t.Fatal("accepted a modified binary")
			}
			entries = append(entries, testEntry{"./" + manifestName, meta})
			if _, _, err := Load(writeArchive(t, platform, entries)); err == nil || !strings.Contains(err.Error(), "duplicate") {
				t.Fatalf("duplicate manifest check returned %v", err)
			}
		})
	}
}

func TestManifestRejectsDuplicateKey(t *testing.T) {
	m := manifestFor([]byte("binary"), "linux")
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	duplicate := append([]byte(`{"app":"aicluster",`), data[1:]...)
	if _, err := readManifest(duplicate); err == nil {
		t.Fatal("accepted duplicate manifest field")
	}
}

func manifestFor(data []byte, platform string) Manifest {
	sum := sha256.Sum256(data)
	return Manifest{App: "aicluster", Version: "0.2.0", OS: platform, Arch: "amd64", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data))}
}

func buildFixture(t *testing.T, platform string) []byte {
	t.Helper()
	dir := t.TempDir()
	for filename, content := range map[string]string{
		"go.mod":  "module aicluster\n\ngo 1.26.0\n",
		"main.go": "package main\n\nfunc main() {}\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, filename), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	goName := "go"
	if runtime.GOOS == "windows" {
		goName += ".exe"
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	target := filepath.Join(dir, "fixture")
	cmd := exec.CommandContext(ctx, filepath.Join(runtime.GOROOT(), "bin", goName), "build", "-trimpath", "-o", target, ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS="+platform, "GOARCH=amd64", "CGO_ENABLED=0", "GOWORK=off", "GOFLAGS=", "GOTOOLCHAIN=local")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build %s fixture: %v: %s", platform, err, out)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

type testEntry struct {
	name string
	data []byte
}

func writeArchive(t *testing.T, platform string, entries []testEntry) string {
	t.Helper()
	extension := ".zip"
	if platform == "linux" {
		extension = ".tar.gz"
	}
	path := filepath.Join(t.TempDir(), "release"+extension)
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if platform == "windows" {
		zipFile := zip.NewWriter(file)
		for _, entry := range entries {
			writer, err := zipFile.Create(entry.name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := writer.Write(entry.data); err != nil {
				t.Fatal(err)
			}
		}
		if err := zipFile.Close(); err != nil {
			t.Fatal(err)
		}
	} else {
		zipped := gzip.NewWriter(file)
		tarFile := tar.NewWriter(zipped)
		for _, entry := range entries {
			header := &tar.Header{Name: entry.name, Size: int64(len(entry.data)), Mode: 0600}
			if err := tarFile.WriteHeader(header); err != nil {
				t.Fatal(err)
			}
			if _, err := tarFile.Write(entry.data); err != nil {
				t.Fatal(err)
			}
		}
		if err := tarFile.Close(); err != nil {
			t.Fatal(err)
		}
		if err := zipped.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

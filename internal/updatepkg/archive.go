package updatepkg

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

const (
	manifestName   = "aicluster-release.json"
	maxManifest    = 16 << 10
	maxArchive     = 128 << 20
	maxExpandedTar = 512 << 20
	maxEntries     = 4096
)

// Load reads the root manifest and binary without extracting archive members.
func Load(path string) (Manifest, []byte, error) {
	var platform, binary string
	switch name := strings.ToLower(path); {
	case strings.HasSuffix(name, ".zip"):
		platform, binary = "windows", "aicluster.exe"
	case strings.HasSuffix(name, ".tar.gz"):
		platform, binary = "linux", "aicluster"
	default:
		return Manifest{}, nil, errors.New("select an AICluster Windows .zip or Linux .tar.gz release")
	}
	file, err := os.Open(path)
	if err != nil {
		return Manifest{}, nil, fmt.Errorf("open release archive: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return Manifest{}, nil, fmt.Errorf("inspect release archive: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxArchive {
		return Manifest{}, nil, errors.New("release archive is not a regular file within the package size limit")
	}
	files := archiveFiles{binaryName: binary, seen: make(map[string]bool)}
	if platform == "windows" {
		err = loadZIP(file, info.Size(), &files)
	} else {
		err = loadTar(io.NewSectionReader(file, 0, info.Size()), &files)
	}
	if err != nil {
		return Manifest{}, nil, fmt.Errorf("read release archive: %w", err)
	}
	if len(files.manifest) == 0 || len(files.binary) == 0 {
		return Manifest{}, nil, fmt.Errorf("release archive requires root files %s and %s", manifestName, binary)
	}
	manifest, err := readManifest(files.manifest)
	if err != nil {
		return Manifest{}, nil, err
	}
	if manifest.OS != platform {
		return Manifest{}, nil, fmt.Errorf("release manifest target %s does not match the %s archive", manifest.OS, platform)
	}
	if err := ValidateBinary(manifest, files.binary); err != nil {
		return Manifest{}, nil, err
	}
	return manifest, files.binary, nil
}

type archiveFiles struct {
	binaryName       string
	manifest, binary []byte
	seen             map[string]bool
}

func (f *archiveFiles) member(name string) (string, error) {
	name = strings.TrimPrefix(name, "./")
	if len(f.seen) >= maxEntries {
		return "", errors.New("too many members in the release archive")
	}
	if f.seen[name] {
		return "", fmt.Errorf("duplicate release archive member %q", name)
	}
	f.seen[name] = true
	if name == manifestName || name == f.binaryName {
		return name, nil
	}
	return "", nil
}

func (f *archiveFiles) read(name string, size int64, r io.Reader) error {
	limit := int64(MaxBinarySize)
	if name == manifestName {
		limit = maxManifest
	}
	if size <= 0 || size > limit {
		return fmt.Errorf("release member %q is outside its size limit", name)
	}
	data, err := io.ReadAll(io.LimitReader(r, size+1))
	if err != nil {
		return fmt.Errorf("read release member %q: %w", name, err)
	}
	if int64(len(data)) != size {
		return fmt.Errorf("release member %q has an invalid size", name)
	}
	if name == manifestName {
		f.manifest = data
	} else {
		f.binary = data
	}
	return nil
}

func loadZIP(r io.ReaderAt, size int64, files *archiveFiles) error {
	archive, err := zip.NewReader(r, size)
	if err != nil {
		return err
	}
	if len(archive.File) > maxEntries {
		return errors.New("too many members in the release archive")
	}
	for _, member := range archive.File {
		name, err := files.member(member.Name)
		if err != nil {
			return err
		}
		if name == "" {
			continue
		}
		if !member.Mode().IsRegular() || member.UncompressedSize64 > MaxBinarySize {
			return fmt.Errorf("invalid release member %q", name)
		}
		reader, err := member.Open()
		if err != nil {
			return err
		}
		err = files.read(name, int64(member.UncompressedSize64), reader)
		closeErr := reader.Close()
		if err != nil || closeErr != nil {
			return errors.Join(err, closeErr)
		}
	}
	return nil
}

func loadTar(r io.Reader, files *archiveFiles) error {
	zipped, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer zipped.Close()
	stream := &io.LimitedReader{R: zipped, N: maxExpandedTar + 1}
	archive := tar.NewReader(stream)
	for {
		member, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name, err := files.member(member.Name)
		if err != nil {
			return err
		}
		if name == "" {
			continue
		}
		if member.Typeflag != tar.TypeReg {
			return fmt.Errorf("invalid release member %q", name)
		}
		if err := files.read(name, member.Size, archive); err != nil {
			return err
		}
	}
	// Read the remainder to check the gzip checksum even after the tar end marker.
	if _, err := io.Copy(io.Discard, stream); err != nil {
		return err
	}
	if stream.N == 0 {
		return errors.New("expanded tar stream exceeds the package size limit")
	}
	return nil
}

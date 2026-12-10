package workerupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sync"

	"aicluster/internal/updatepkg"
)

type Store struct {
	Dir    string
	CA     string
	Worker string
}

type state struct {
	Bootstrap string              `json:"bootstrap"`
	Current   *updatepkg.Approval `json:"current,omitempty"`
	Previous  *updatepkg.Approval `json:"previous,omitempty"`
	Pending   *updatepkg.Approval `json:"pending,omitempty"`
	Trial     bool                `json:"trial,omitempty"`
	LastError string              `json:"last_error,omitempty"`
}

func (s state) version() string {
	if s.Current != nil {
		return s.Current.Manifest.Version
	}
	return s.Bootstrap
}

var stageMu sync.Mutex
var slotVersion = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+-]{0,99}$`)
var slotHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Stage stores a signed update as an immutable executable slot before
// committing the pending pointer. The running child only stages updates.
func (s Store) Stage(ctx context.Context, current string, a updatepkg.Approval, body io.Reader) error {
	if err := s.verify(a); err != nil {
		return err
	}
	if err := requireNewer(a.Manifest.Version, current); err != nil {
		return err
	}
	stageMu.Lock()
	defer stageMu.Unlock()

	st, err := s.readState()
	if err != nil {
		return err
	}
	if st.Trial {
		return errors.New("an update is being verified")
	}
	if st.Pending != nil && (st.Pending.Manifest != a.Manifest || st.Pending.Worker != a.Worker) {
		return fmt.Errorf("update %s is already pending", st.Pending.Manifest.Version)
	}
	if st.version() != "" {
		if err := requireNewer(a.Manifest.Version, st.version()); err != nil {
			return err
		}
	}
	buf, err := readBinary(ctx, body)
	if err != nil {
		return err
	}
	if err := updatepkg.ValidateBinary(a.Manifest, buf); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	path := s.slot(a)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		if err := writeAtomic(path, buf, 0500); err != nil {
			return fmt.Errorf("stage worker executable: %w", err)
		}
	} else if err != nil {
		return err
	} else if _, err := s.validateSlot(ctx, a); err != nil {
		return fmt.Errorf("existing update slot is invalid: %w", err)
	}
	st.Pending = &a
	st.LastError = ""
	if err := s.writeState(st); err != nil {
		return fmt.Errorf("commit pending update: %w", err)
	}
	return nil
}

func requireNewer(candidate, current string) error {
	order, err := updatepkg.CompareVersion(candidate, current)
	if err != nil {
		return err
	}
	if order <= 0 {
		return fmt.Errorf("update %s must be newer than %s", candidate, current)
	}
	return nil
}

// Status reports the staged version, selected version, and last update error.
func (s Store) Status() (pending, current, lastError string) {
	st, err := s.readState()
	if err != nil {
		return "", "", err.Error()
	}
	if st.Pending != nil {
		pending = st.Pending.Manifest.Version
	}
	return pending, st.version(), st.LastError
}

func (s Store) verify(a updatepkg.Approval) error {
	if err := updatepkg.Verify(a, s.CA, s.Worker, runtime.GOOS, runtime.GOARCH); err != nil {
		return err
	}
	if !slotVersion.MatchString(a.Manifest.Version) || !slotHash.MatchString(a.Manifest.SHA256) {
		return errors.New("invalid update slot version or digest")
	}
	return nil
}

func (s Store) slot(a updatepkg.Approval) string {
	name := "aicluster-" + a.Manifest.Version + "-" + a.Manifest.SHA256
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(s.Dir, "slots", name)
}

func (s Store) validateSlot(ctx context.Context, a updatepkg.Approval) (string, error) {
	if err := s.verify(a); err != nil {
		return "", err
	}
	path := s.slot(a)
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() != a.Manifest.Size {
		return "", errors.New("staged executable is not a regular file of the approved size")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	buf, err := readBinary(ctx, file)
	if err != nil {
		return "", err
	}
	if err := updatepkg.ValidateBinary(a.Manifest, buf); err != nil {
		return "", err
	}
	return path, nil
}

func (s Store) readState() (state, error) {
	f, err := openState(filepath.Join(s.Dir, "state.json"))
	if errors.Is(err, os.ErrNotExist) {
		return state{}, nil
	}
	if err != nil {
		return state{}, err
	}
	defer f.Close()
	buf, err := io.ReadAll(io.LimitReader(f, (64<<10)+1))
	if err != nil {
		return state{}, err
	}
	if len(buf) > 64<<10 {
		return state{}, errors.New("worker update state exceeds the size limit")
	}
	var st state
	if err := json.Unmarshal(buf, &st); err != nil {
		return state{}, fmt.Errorf("read worker update state: %w", err)
	}
	return st, nil
}

func (s Store) writeState(st state) error {
	buf, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(s.Dir, "state.json"), append(buf, '\n'), 0600)
}

func readBinary(ctx context.Context, body io.Reader) ([]byte, error) {
	r := &contextReader{ctx: ctx, body: body}
	buf, err := io.ReadAll(io.LimitReader(r, updatepkg.MaxBinarySize+1))
	if err == nil && len(buf) > updatepkg.MaxBinarySize {
		err = errors.New("worker update exceeds the size limit")
	}
	return buf, err
}

type contextReader struct {
	ctx  context.Context
	body io.Reader
}

func (r *contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.body.Read(p)
}

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".update-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := errors.Join(f.Chmod(mode), f.Sync(), f.Close()); err != nil {
		return err
	}
	return replaceFile(f.Name(), path)
}

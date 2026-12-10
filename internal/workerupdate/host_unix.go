//go:build !windows

package workerupdate

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
)

func backgroundChild(*exec.Cmd) {}

func openState(path string) (*os.File, error) { return os.Open(path) }

func replaceFile(source, target string) error {
	if err := os.Rename(source, target); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(target))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

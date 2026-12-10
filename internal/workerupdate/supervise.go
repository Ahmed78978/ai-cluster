package workerupdate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"aicluster/internal/updatepkg"
)

type launchOptions struct {
	config, runtimeDir, data string
	stdout, stderr           io.Writer
	ready, stable, stop      time.Duration
}

// Supervise runs a child with the same OS identity. A signed update is only
// committed after the child reports its approved version and stays running.
func (s Store) Supervise(ctx context.Context, bootstrap, bootstrapVersion, configPath, runtimeDir, data string, stdout, stderr io.Writer) error {
	return s.supervise(ctx, bootstrap, bootstrapVersion, launchOptions{
		config: configPath, runtimeDir: runtimeDir, data: data,
		stdout: stdout, stderr: stderr,
		ready: 35 * time.Second, stable: 2 * time.Second, stop: 8 * time.Second,
	})
}

func (s Store) supervise(ctx context.Context, bootstrap, bootstrapVersion string, opts launchOptions) error {
	if _, err := updatepkg.CompareVersion(bootstrapVersion, bootstrapVersion); err != nil {
		return err
	}
	dir, err := filepath.Abs(s.Dir)
	if err != nil {
		return err
	}
	s.Dir = dir
	if err := os.MkdirAll(s.Dir, 0700); err != nil {
		return err
	}
	st, err := s.readState()
	if err != nil {
		st = state{LastError: err.Error()}
	}
	st.Bootstrap = bootstrapVersion
	if st.Trial {
		st.failTrial(errors.New("supervisor stopped before readiness was confirmed"))
	}
	if err := s.writeState(st); err != nil {
		return err
	}

	for ctx.Err() == nil {
		st, err = s.readState()
		if err != nil {
			return err
		}
		selected, selectedVersion := bootstrap, bootstrapVersion
		if st.Current != nil {
			if err := requireNewer(st.Current.Manifest.Version, bootstrapVersion); err != nil {
				st.Current, st.Previous = nil, nil
				if err := s.writeState(st); err != nil {
					return err
				}
			} else {
				selected, err = s.validateSlot(ctx, *st.Current)
				if ctx.Err() != nil {
					break
				}
				if err != nil {
					if err := s.failCurrent(st, err); err != nil {
						return err
					}
					continue
				}
				selectedVersion = st.Current.Manifest.Version
			}
		}

		trial := st.Pending != nil
		if trial {
			selected, err = s.validateSlot(ctx, *st.Pending)
			if ctx.Err() != nil {
				break
			}
			if err == nil {
				err = requireNewer(st.Pending.Manifest.Version, selectedVersion)
			}
			if err != nil {
				st.failTrial(err)
				if err := s.writeState(st); err != nil {
					return err
				}
				continue
			}
			selectedVersion = st.Pending.Manifest.Version
			st.Trial = true
			if err := s.writeState(st); err != nil {
				return err
			}
		}

		launchErr, persistErr := s.runChild(ctx, selected, selectedVersion, opts, &st)
		if persistErr != nil {
			return persistErr
		}
		if ctx.Err() != nil {
			return nil
		}
		if st.Trial {
			st.failTrial(launchErr)
			if err := s.writeState(st); err != nil {
				return err
			}
			continue
		}
		st, err = s.readState()
		if err != nil {
			return err
		}
		if st.Pending != nil && launchErr == nil {
			continue
		}
		if launchErr == nil {
			launchErr = errors.New("child exited without staging an update")
		}
		if st.Current == nil {
			return fmt.Errorf("bootstrap worker %s: %w", bootstrapVersion, launchErr)
		}
		if err := s.failCurrent(st, launchErr); err != nil {
			return err
		}
	}
	return nil
}

func (s Store) runChild(ctx context.Context, selected, version string, opts launchOptions, st *state) (launchErr, persistErr error) {
	runDir, err := os.MkdirTemp(s.Dir, ".run-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(runDir)
	readyPath := filepath.Join(runDir, "ready")
	defer os.Remove(readyPath)
	child, err := startChild(selected, readyPath, opts)
	if err != nil {
		return err, nil
	}
	defer child.stop(opts.stop)
	if st.Trial {
		if err := child.waitReady(ctx, readyPath, version, opts.ready, opts.stable); err != nil {
			return err, nil
		}
		if err := ctx.Err(); err != nil {
			return err, nil
		}
		st.Previous, st.Current, st.Pending, st.Trial = st.Current, st.Pending, nil, false
		st.LastError = ""
		if err := s.writeState(*st); err != nil {
			return nil, err
		}
	}
	return child.wait(ctx), nil
}

func (s *state) failTrial(err error) {
	attempt := "unknown"
	if s.Pending != nil {
		attempt = s.Pending.Manifest.Version
	}
	s.LastError = fmt.Sprintf("Update %s rolled back: %v", attempt, err)
	s.Pending, s.Trial = nil, false
}

func (s Store) failCurrent(st state, err error) error {
	st.LastError = fmt.Sprintf("Update %s rolled back: %v", st.Current.Manifest.Version, err)
	st.Current, st.Previous = st.Previous, nil
	return s.writeState(st)
}

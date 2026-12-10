//go:build !windows

package main

import (
	"context"
	"errors"
)

func platformService(string, func(context.Context) error) error {
	return errors.New("the --service flag is for Windows SCM; Linux systemd runs the foreground worker")
}

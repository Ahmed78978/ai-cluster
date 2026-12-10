package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows/svc"
)

type serviceWorker struct {
	run func(context.Context) error
}

func (s serviceWorker) Execute(_ []string, changes <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	status <- svc.Status{State: svc.StartPending}
	finished := make(chan error, 1)
	go func() { finished <- s.run(ctx) }()
	running := svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	status <- running
	for {
		select {
		case err := <-finished:
			if err != nil && !errors.Is(err, context.Canceled) {
				fmt.Fprintln(os.Stderr, "worker service:", err)
				return true, 1
			}
			return false, 0
		case request := <-changes:
			switch request.Cmd {
			case svc.Interrogate:
				status <- running
			case svc.Stop, svc.Shutdown:
				status <- svc.Status{State: svc.StopPending}
				cancel()
				<-finished
				return false, 0
			}
		}
	}
}

func platformService(data string, run func(context.Context) error) error {
	if err := os.MkdirAll(data, 0700); err != nil {
		return err
	}
	path := filepath.Join(data, "worker.log")
	if info, err := os.Stat(path); err == nil && info.Size() > 32<<20 {
		_ = os.Remove(path + ".previous")
		_ = os.Rename(path, path+".previous")
	}
	logFile, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	oldStderr := os.Stderr
	oldLog := log.Writer()
	os.Stderr = logFile
	log.SetOutput(logFile)
	defer func() {
		log.SetOutput(oldLog)
		os.Stderr = oldStderr
	}()
	return svc.Run("AIClusterWorker", serviceWorker{run: run})
}

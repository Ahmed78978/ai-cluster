package main

import (
	"context"
	"testing"
	"time"

	"golang.org/x/sys/windows/svc"
)

func TestServiceStartsWorkerAndStopsOnShutdown(t *testing.T) {
	started := make(chan struct{})
	status := make(chan svc.Status, 3)
	changes := make(chan svc.ChangeRequest, 1)
	result := make(chan uint32, 1)
	service := serviceWorker{run: func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		return nil
	}}
	go func() {
		_, exit := service.Execute(nil, changes, status)
		result <- exit
	}()
	defer func() {
		select {
		case changes <- svc.ChangeRequest{Cmd: svc.Shutdown}:
		default:
		}
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("service did not start its worker without a session event")
	}
	for _, state := range []svc.State{svc.StartPending, svc.Running} {
		select {
		case got := <-status:
			if got.State != state {
				t.Fatalf("status = %v, want %v", got.State, state)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("service never reported %v", state)
		}
	}
	changes <- svc.ChangeRequest{Cmd: svc.Shutdown}
	select {
	case exit := <-result:
		if exit != 0 {
			t.Fatalf("service exit = %d", exit)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not stop after service shutdown")
	}
}

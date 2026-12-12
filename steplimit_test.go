package linux_test

import (
	"context"
	"errors"
	"testing"

	linux "github.com/goccy/go-linux"
)

func TestStepLimit(t *testing.T) {
	base := boot(t, linux.Config{})
	snap := snapshot(t, base)

	vm, err := linux.Restore(snap, linux.Config{
		Limits: linux.Limits{StepLimit: 2_000_000},
	})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	t.Cleanup(func() {
		if err := vm.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	_, err = vm.Exec(context.Background(), "sh", "-c", "while :; do :; done")
	if !errors.Is(err, linux.ErrStepLimit) || !errors.Is(err, linux.ErrStopped) {
		t.Fatalf("busy loop err = %v, want ErrStepLimit & ErrStopped", err)
	}
	if steps := vm.Steps(); steps == 0 {
		t.Fatal("Steps() = 0 after hitting StepLimit")
	}

	// A fresh restore from the same snapshot gets a fresh step budget.
	vm2, err := linux.Restore(snap, linux.Config{
		Limits: linux.Limits{StepLimit: 2_000_000},
	})
	if err != nil {
		t.Fatalf("Restore second: %v", err)
	}
	t.Cleanup(func() {
		if err := vm2.Close(); err != nil {
			t.Errorf("Close second: %v", err)
		}
	})
	res, err := vm2.Exec(context.Background(), "echo", "ok")
	if err != nil || res.ExitCode != 0 || res.Stdout != "ok\n" {
		t.Fatalf("Exec on fresh restore: res=%+v err=%v", res, err)
	}
	if steps := vm2.Steps(); steps == 0 {
		t.Fatal("Steps() = 0 after Exec")
	}
}

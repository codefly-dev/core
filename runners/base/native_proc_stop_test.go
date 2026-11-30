package base

import (
	"context"
	"testing"
	"time"
)

// stopper is what the native and Nix processes share for these tests.
type stopper interface {
	Run(ctx context.Context) error
	Stop(ctx context.Context) error
	IsRunning(ctx context.Context) (bool, error)
}

func stoppedChannel(t *testing.T, proc stopper) <-chan interface{} {
	t.Helper()
	switch p := proc.(type) {
	case *NativeProc:
		return p.stopped
	case *NixProc:
		return p.stopped
	}
	t.Fatalf("unexpected process type %T", proc)
	return nil
}

func newStopProcs(t *testing.T) map[string]func(args ...string) stopper {
	t.Helper()
	ctx := context.Background()
	return map[string]func(args ...string) stopper{
		"native": func(args ...string) stopper {
			env, err := NewNativeEnvironment(ctx, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := env.Init(ctx); err != nil {
				t.Fatal(err)
			}
			proc, err := env.NewProcess(args[0], args[1:]...)
			if err != nil {
				t.Fatal(err)
			}
			return proc.(*NativeProc)
		},
		// A materialized dev shell runs the command directly, so this is the
		// real NixProc lifecycle without needing nix on the machine.
		"nix": func(args ...string) stopper {
			env := &NixEnvironment{dir: t.TempDir(), materialized: map[string]string{"PATH": "/bin:/usr/bin"}}
			proc, err := env.NewProcess(args[0], args[1:]...)
			if err != nil {
				t.Fatal(err)
			}
			return proc.(*NixProc)
		},
	}
}

// Stop on a process that never ran once blocked forever sending on a channel
// nobody read. It must return, close `stopped` for any reader, and be safe to
// call again.
func TestProcStopBeforeRunClosesStoppedAndIsRepeatable(t *testing.T) {
	for name, build := range newStopProcs(t) {
		t.Run(name, func(t *testing.T) {
			proc := build("sleep", "30")
			ctx := context.Background()
			for call := 1; call <= 2; call++ {
				done := make(chan error, 1)
				go func() { done <- proc.Stop(ctx) }()
				select {
				case err := <-done:
					if err != nil {
						t.Fatalf("Stop call %d before Run: %v", call, err)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("Stop call %d before Run did not return", call)
				}
			}
			select {
			case <-stoppedChannel(t, proc):
			default:
				t.Fatal("Stop before Run left `stopped` open, so a reader would wait forever")
			}
		})
	}
}

// A second Stop on a live process must not panic closing `stopped` twice, and
// the stop the process asked for is not reported as a failure by Run.
func TestProcStopOnALiveProcessIsRepeatable(t *testing.T) {
	for name, build := range newStopProcs(t) {
		t.Run(name, func(t *testing.T) {
			proc := build("sleep", "30")
			ctx := context.Background()
			result := make(chan error, 1)
			go func() { result <- proc.Run(ctx) }()
			deadline := time.Now().Add(10 * time.Second)
			for {
				running, err := proc.IsRunning(ctx)
				if err == nil && running {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("process never reported running")
				}
				time.Sleep(20 * time.Millisecond)
			}
			if err := proc.Stop(ctx); err != nil {
				t.Fatalf("first Stop: %v", err)
			}
			if err := proc.Stop(ctx); err != nil {
				t.Fatalf("second Stop: %v", err)
			}
			select {
			case err := <-result:
				if err != nil {
					t.Fatalf("Run after a requested stop: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Run did not return after Stop")
			}
			select {
			case <-stoppedChannel(t, proc):
			default:
				t.Fatal("Stop left `stopped` open")
			}
		})
	}
}

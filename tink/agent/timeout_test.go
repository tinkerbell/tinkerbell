package agent

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/tinkerbell/tinkerbell/tink/agent/internal/spec"
)

// runOne runs action through the agent with exec and returns the final event it reports.
func runOne(t *testing.T, action spec.Action, exec executorFunc) spec.Event {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var sent atomic.Bool
	reader := readerFunc(func(ctx context.Context) (spec.Action, error) {
		if sent.CompareAndSwap(false, true) {
			return action, nil
		}
		<-ctx.Done()
		return spec.Action{}, ctx.Err()
	})

	final := make(chan spec.Event, 1)
	writer := writerFunc(func(_ context.Context, e spec.Event) error {
		if e.State != spec.StateRunning {
			select {
			case final <- e:
			default:
			}
		}
		return nil
	})

	c := &Config{TransportReader: reader, RuntimeExecutor: exec, TransportWriter: writer, Retry: testRetry()}
	go c.Run(ctx, logr.Discard())

	select {
	case e := <-final:
		return e
	case <-time.After(testWaitTimeout):
		t.Fatal("the agent reported no outcome")
		return spec.Event{}
	}
}

func TestActionWithoutTimeoutIsNotCancelled(t *testing.T) {
	exec := executorFunc(func(ctx context.Context, _ spec.Action) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
			return nil
		}
	})

	if e := runOne(t, spec.Action{ID: "no-timeout"}, exec); e.State != spec.StateSuccess {
		t.Fatalf("an Action without timeoutSeconds ended %s, want %s", e.State, spec.StateSuccess)
	}
}

func TestActionTimeoutStillApplies(t *testing.T) {
	exec := executorFunc(func(ctx context.Context, _ spec.Action) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
			return errors.New("the deadline was not applied")
		}
	})

	if e := runOne(t, spec.Action{ID: "timeout", TimeoutSeconds: 1}, exec); e.State != spec.StateTimeout {
		t.Fatalf("an Action past its timeoutSeconds ended %s, want %s", e.State, spec.StateTimeout)
	}
}

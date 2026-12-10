package main

import (
	"sync"
	"testing"
)

func TestReadinessFlag(t *testing.T) {
	var f readinessFlag
	if err := f.Check(nil); err == nil {
		t.Fatal("Check() = nil before Ready, want an error")
	}

	f.Ready()
	if err := f.Check(nil); err != nil {
		t.Fatalf("Check() = %v after Ready, want nil", err)
	}

	f.Ready()
	if err := f.Check(nil); err != nil {
		t.Fatalf("Check() = %v after a second Ready, want nil", err)
	}
}

// Components call Ready from their own goroutines while the HTTP server runs
// Check, so the race detector must find nothing here.
func TestReadinessFlagConcurrentUse(t *testing.T) {
	var f readinessFlag
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { f.Ready() })
		wg.Go(func() { _ = f.Check(nil) })
	}
	wg.Wait()
	if err := f.Check(nil); err != nil {
		t.Fatalf("Check() = %v, want nil", err)
	}
}

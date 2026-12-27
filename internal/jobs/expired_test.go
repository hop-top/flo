package jobs

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"hop.top/flo/internal/core"
)

// A service that was killed and restarts at once finds its claim still
// living: a poller releases it later, and counts it all the same.
func TestPollerCountsTheClaimItReleases(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q, err := Open(filepath.Join(t.TempDir(), "jobs.db"), Options{ClaimTTL: 200 * time.Millisecond, NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = q.Close() }()
	if _, err := q.Enqueue(ctx, core.JobSpec{Type: core.JobRunAdvance, Tenant: "acme", Key: "run"}); err != nil {
		t.Fatal(err)
	}
	// claimed by a process that dies with it
	dead, err := q.eng.Claim(ctx, queueOf("acme"), "dead")
	if err != nil || dead == nil {
		t.Fatal(dead, err)
	}
	w := NewWorker(q, WorkerOptions{Pollers: 1, Interval: 10 * time.Millisecond, StaleInterval: 20 * time.Millisecond})
	got := make(chan int, 1)
	w.Handle(core.JobRunAdvance, func(_ context.Context, j core.Job) error {
		got <- j.Expired
		return nil
	})
	done := make(chan error, 1)
	go func() { done <- w.Serve(ctx) }()
	select {
	case n := <-got:
		if n != 1 {
			t.Errorf("expired = %d, want 1", n)
		}
	case <-time.After(10 * time.Second):
		t.Error("never released")
	}
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
}

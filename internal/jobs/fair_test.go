package jobs_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"hop.top/flo/internal/core"
	"hop.top/flo/internal/core/coretest"
	"hop.top/flo/internal/jobs"
)

// A tenant never has more jobs running than its share, and its queue never
// stands in front of another's.
func TestTenantShare(t *testing.T) {
	q := newQueue(t, core.SystemClock{})
	w := jobs.NewWorker(q, jobs.WorkerOptions{Pollers: 4, TenantShare: 2, Interval: 2 * time.Millisecond, ShutdownGrace: time.Second})
	var mu sync.Mutex
	running := map[core.TenantID]int{}
	release := make(chan struct{})
	w.Handle(core.JobRunAdvance, func(ctx context.Context, j core.Job) error {
		mu.Lock()
		running[j.Tenant]++
		mu.Unlock()
		if j.Tenant == "acme" {
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		return nil
	})
	for i := range 10 {
		if _, err := q.Enqueue(bg, core.AdvanceJob("acme", core.RunID(string(rune('a'+i))), nil)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := q.Enqueue(bg, core.AdvanceJob("other", "r", nil)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(bg)
	done := make(chan error, 1)
	go func() { done <- w.Serve(ctx) }()
	eventually(t, "the other tenant's job", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return running["other"] == 1
	})
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	if running["acme"] != 2 {
		t.Errorf("%d jobs of one tenant running, want its share of 2", running["acme"])
	}
	mu.Unlock()
	close(release)
	eventually(t, "the rest", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return running["acme"] == 10
	})
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
}

// Another tenant's job goes in turn, not behind a backlog queued before it.
func TestTenantsTakeTurns(t *testing.T) {
	q := newQueue(t, core.SystemClock{})
	w := jobs.NewWorker(q, jobs.WorkerOptions{Pollers: 1, TenantShare: 1, Interval: time.Millisecond, ShutdownGrace: time.Second})
	var mu sync.Mutex
	var order []core.TenantID
	w.Handle(core.JobRunAdvance, func(_ context.Context, j core.Job) error {
		mu.Lock()
		defer mu.Unlock()
		order = append(order, j.Tenant)
		return nil
	})
	for i := range 20 {
		if _, err := q.Enqueue(bg, core.AdvanceJob("acme", core.RunID(string(rune('a'+i))), nil)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := q.Enqueue(bg, core.AdvanceJob("other", "r", nil)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(bg)
	done := make(chan error, 1)
	go func() { done <- w.Serve(ctx) }()
	eventually(t, "every job", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(order) == 21
	})
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
	if at := slices.Index(order, "other"); at > 1 {
		t.Fatalf("the other tenant's job ran after %d of the backlog", at)
	}
}

// A run asked for at a later time, while its job runs or waits, is queued for
// that time; a request for now brings a waiting one forward.
func TestDelayedAdvance(t *testing.T) {
	bothQueues(t, func(t *testing.T, q core.Jobs, clock *coretest.Clock) {
		due := clock.Now().Add(time.Hour)
		if _, err := q.Enqueue(bg, core.AdvanceJob("acme", "r", &due)); err != nil {
			t.Fatal(err)
		}
		if _, err := q.Enqueue(bg, core.AdvanceJob("acme", "r", nil)); err != nil {
			t.Fatal(err)
		}
		js, err := q.List(bg, core.JobFilter{Tenant: "acme"})
		if err != nil || len(js) != 1 || js[0].ScheduledAt.After(clock.Now()) {
			t.Fatalf("a request for now did not bring it forward: %+v, %v", js, err)
		}
	})
}

// Asked for a later turn while it runs, a job is queued for that time.
func TestLaterTurnAskedWhileRunning(t *testing.T) {
	clock := coretest.NewClock(time.Time{})
	q := newQueue(t, clock)
	due := clock.Now().Add(time.Hour)
	w := jobs.NewWorker(q, jobs.WorkerOptions{Pollers: 1, Interval: time.Millisecond, ShutdownGrace: time.Second})
	ran := make(chan struct{}, 4)
	w.Handle(core.JobRunAdvance, func(ctx context.Context, _ core.Job) error {
		if _, err := q.Enqueue(ctx, core.AdvanceJob("acme", "s", &due)); err != nil {
			t.Error(err)
		}
		ran <- struct{}{}
		return nil
	})
	if _, err := q.Enqueue(bg, core.AdvanceJob("acme", "s", nil)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(bg)
	done := make(chan error, 1)
	go func() { done <- w.Serve(ctx) }()
	<-ran
	time.Sleep(200 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
	if len(ran) != 0 {
		t.Fatal("the later turn ran at once")
	}
	left, err := q.List(bg, core.JobFilter{Tenant: "acme", Key: "s", Statuses: []core.JobStatus{core.JobPending}})
	if err != nil || len(left) != 1 || !left[0].ScheduledAt.Equal(due) {
		t.Fatalf("queued = %+v, %v; want one at %s", left, err, due)
	}
}

// A removed tenant's name and keys are not left in the jobs database.
func TestDeleteTenantLeavesNoName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	q := openQueue(t, path, core.SystemClock{}, 0)
	if _, err := q.Enqueue(bg, core.AdvanceJob("zzacme", "run_zzsecret", nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Enqueue(bg, core.AdvanceJob("other", "r", nil)); err != nil {
		t.Fatal(err)
	}
	if err := q.DeleteTenant(bg, "zzacme"); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{path, path + "-wal"} {
		b, err := os.ReadFile(f) //nolint:gosec // the test's own file
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		for _, needle := range []string{"zzacme", "run_zzsecret"} {
			if bytes.Contains(b, []byte(needle)) {
				t.Errorf("%s is still in %s", needle, filepath.Base(f))
			}
		}
	}
}

// Enqueues of keys that are queued or running never hold each other up with
// the claims: the jobs database is shared by every tenant.
func TestEnqueueDoesNotBlockClaims(t *testing.T) {
	q := newQueue(t, core.SystemClock{})
	w := jobs.NewWorker(q, jobs.WorkerOptions{Pollers: 8, Interval: time.Millisecond, ShutdownGrace: time.Second})
	w.Handle(core.JobRunAdvance, func(context.Context, core.Job) error { return nil })
	ctx, cancel := context.WithCancel(bg)
	done := make(chan error, 1)
	go func() { done <- w.Serve(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	began := time.Now()
	var wg sync.WaitGroup
	for n := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 100 {
				key := core.RunID(string(rune('a' + (n+i)%4)))
				if _, err := q.Enqueue(bg, core.AdvanceJob("acme", key, nil)); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if took := time.Since(began); took > 4*time.Second {
		t.Fatalf("800 enqueues took %s", took)
	}
}

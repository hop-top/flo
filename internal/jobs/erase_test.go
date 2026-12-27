package jobs_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hop.top/flo/internal/core"
	"hop.top/flo/internal/jobs"
)

// holds counts needle in the database and its log.
func holds(t *testing.T, path, needle string) int {
	t.Helper()
	n := 0
	for _, p := range []string{path, path + "-wal"} {
		b, err := os.ReadFile(p) //nolint:gosec // the test's own database
		if err == nil {
			n += bytes.Count(b, []byte(needle))
		}
	}
	return n
}

// later is the system clock an hour ahead.
type later struct{ core.SystemClock }

func (later) Now() time.Time { return time.Now().Add(time.Hour) }

// Both connections that write the jobs database zero what they delete.
func TestDeletedJobsLeaveNothing(t *testing.T) {
	ctx := context.Background()
	for name, erase := range map[string]func(q *jobs.Queue, id core.JobID) error{
		// the queue's own connection
		"runs": func(q *jobs.Queue, _ core.JobID) error {
			return q.DeleteRuns(ctx, "acme", []core.RunID{"zzsecretkey"})
		},
		// kit's
		"prune": func(q *jobs.Queue, _ core.JobID) error {
			_, err := q.Prune(ctx, time.Minute)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "jobs.db")
			q, err := jobs.Open(path, jobs.Options{})
			if err != nil {
				t.Fatal(err)
			}
			id, err := q.Enqueue(ctx, core.JobSpec{
				Type: core.JobRunAdvance, Tenant: "acme", Key: "zzsecretkey",
				Payload: map[string]string{"pad": strings.Repeat("zzsecretpayload", 20)},
			})
			if err != nil {
				t.Fatal(err)
			}
			if name == "prune" {
				// finished now, pruned an hour from now
				if err := q.Cancel(ctx, id); err != nil {
					t.Fatal(err)
				}
				_ = q.Close()
				if q, err = jobs.Open(path, jobs.Options{Clock: later{}}); err != nil {
					t.Fatal(err)
				}
			}
			if holds(t, path, "zzsecretpayload") == 0 {
				t.Fatal("not written")
			}
			if err := erase(q, id); err != nil {
				t.Fatal(err)
			}
			if err := q.Close(); err != nil {
				t.Fatal(err)
			}
			if n := holds(t, path, "zzsecretpayload"); n != 0 {
				t.Errorf("the payload is there %d times", n)
			}
		})
	}
}

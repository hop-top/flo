package serve

import (
	"context"
	"errors"
	"io/fs"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"hop.top/flo/internal/core"
	"hop.top/flo/internal/store/tenants"
)

// What one service tenant may use unless configured otherwise.
const (
	DefaultStorageQuota int64 = 2 << 30
	DefaultStartRate          = 600 // runs an hour
	DefaultStartBurst         = 100
	DefaultMaxPayload         = 64 << 10
)

// filesEvery is how long a measure of a tenant's files is trusted, at least.
const filesEvery = 10 * time.Second

// meter holds what each tenant has used: the starts of its rate, in memory
// and so fresh after a restart, and the last measure of its files.
type meter struct {
	mu     sync.Mutex
	starts map[core.TenantID]*bucket
	files  map[core.TenantID]measure
}

type bucket struct {
	left float64
	at   time.Time
}

type measure struct {
	bytes   int64
	at      time.Time
	trusted time.Duration
}

// forget drops what is held of a tenant that is gone.
func (m *meter) forget(t core.TenantID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.starts, t)
	delete(m.files, t)
}

// stale makes the next look at a tenant's files measure them again.
func (m *meter) stale(t core.TenantID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.files, t)
}

// take takes one start of t's bucket, or says how long until there is one.
func (m *meter) take(t core.TenantID, now time.Time, perHour, burst int) (time.Duration, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.starts == nil {
		m.starts = map[core.TenantID]*bucket{}
	}
	b := m.starts[t]
	if b == nil {
		b = &bucket{left: float64(burst), at: now}
		m.starts[t] = b
	}
	if d := now.Sub(b.at); d > 0 {
		b.left = min(float64(burst), b.left+d.Hours()*float64(perHour))
		b.at = now
	}
	if b.left < 1 {
		return time.Duration(math.Ceil((1 - b.left) / float64(perHour) * float64(time.Hour))), false
	}
	b.left--
	return 0, true
}

// meterStart is core.StarterDeps.Meter: a service tenant over its storage
// quota or its start rate gets no new run.
func (e *Engine) meterStart(ctx context.Context, t core.TenantID) error {
	_, ok, err := e.Policy(t)
	if err != nil || !ok {
		return err
	}
	if err := e.checkQuota(ctx, t); err != nil {
		return err
	}
	rate, burst := e.Config.StartRate, e.Config.StartBurst
	if rate < 0 || burst < 0 {
		return nil
	}
	if wait, ok := e.meter.take(t, e.Config.Clock.Now(), rate, burst); !ok {
		return core.Errorf(core.CodeStartRate, "tenant %s: at most %d runs start in an hour, %d at once", t, rate, burst).
			WithDetail("retry_after", int(wait/time.Second)+1)
	}
	return nil
}

// checkQuota refuses what would add to a tenant that holds its quota.
func (e *Engine) checkQuota(ctx context.Context, t core.TenantID) error {
	quota := e.Config.StorageQuota
	if quota < 0 {
		return nil
	}
	used, err := e.Usage(ctx, t)
	if err != nil {
		return err
	}
	if used >= quota {
		return core.Errorf(core.CodeStorageQuota, "tenant %s holds %d bytes of its %d; old runs are purged daily", t, used, quota)
	}
	return nil
}

// Usage is what a tenant keeps on disk: the live pages of its database, its
// run logs and other files, and its secrets. Its rows in the shared jobs
// database are not counted. The files are measured anew after a while, the
// database at every call.
func (e *Engine) Usage(ctx context.Context, t core.TenantID) (int64, error) {
	db, err := e.Store.LiveBytes(ctx, t)
	if err != nil {
		return 0, err //nolint:wrapcheck // *core.Error
	}
	e.meter.mu.Lock()
	m, ok := e.meter.files[t]
	e.meter.mu.Unlock()
	if ok && time.Since(m.at) < m.trusted {
		return db + m.bytes, nil
	}
	began := time.Now()
	n := int64(0)
	for _, dir := range []string{e.Store.Registry().Dir(t), filepath.Join(e.secretsDir(), string(t))} {
		size, err := treeSize(dir)
		if err != nil {
			return 0, core.Wrap(core.CodeInternal, err)
		}
		n += size
	}
	// A large tree is walked less often: never more than a twentieth of the
	// time goes into it.
	m = measure{bytes: n, at: time.Now(), trusted: max(filesEvery, 20*time.Since(began))}
	e.meter.mu.Lock()
	if e.meter.files == nil {
		e.meter.files = map[core.TenantID]measure{}
	}
	e.meter.files[t] = m
	e.meter.mu.Unlock()
	return db + n, nil
}

// treeSize is the bytes of the files under dir, the tenant's database apart.
func treeSize(dir string) (int64, error) {
	var n int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil
		case err != nil:
			return err
		case d.IsDir() || strings.HasPrefix(d.Name(), tenants.DBFile):
			return nil
		}
		info, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err //nolint:wrapcheck // the walk's own
		}
		n += info.Size()
		return nil
	})
	return n, err //nolint:wrapcheck // the caller classifies it
}

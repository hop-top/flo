package tenants

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"hop.top/flo/internal/core"
)

// ServiceFile marks a tenant the service API made. It sits in the tenant's
// directory, so every process that opens the tenant applies the same
// restrictions to it.
const ServiceFile = "service.json"

// purgeDir holds tenant directories on their way out.
const purgeDir = "purging"

// Service is what the mark of a service tenant says.
type Service struct {
	// Pack is the platform pack whose actions the tenant's flows may use.
	Pack string `json:"pack"`
}

// Service returns the mark of t; ok is false for a tenant without one. A
// mark that cannot be read is an error: callers fail closed.
func (r *Registry) Service(t core.TenantID) (Service, bool, error) {
	if err := core.RequireTenant(t); err != nil {
		return Service{}, false, err
	}
	b, err := os.ReadFile(filepath.Join(r.Dir(t), ServiceFile))
	if errors.Is(err, fs.ErrNotExist) {
		return Service{}, false, nil
	}
	if err != nil {
		return Service{}, false, core.Wrap(core.CodeInternal, err)
	}
	var s Service
	if err := json.Unmarshal(b, &s); err != nil {
		return Service{}, false, core.Errorf(core.CodeInternal, "tenant %s: %s: %w", t, ServiceFile, err)
	}
	return s, true, nil
}

// MarkService writes the mark of t, creating the tenant's directory; the
// write is atomic.
func (r *Registry) MarkService(t core.TenantID, s Service) error {
	if err := core.RequireTenant(t); err != nil {
		return err
	}
	if err := os.MkdirAll(r.Dir(t), 0o750); err != nil {
		return core.Wrap(core.CodeInternal, err)
	}
	b, err := json.Marshal(s)
	if err != nil {
		return core.Wrap(core.CodeInternal, err)
	}
	tmp := filepath.Join(r.Dir(t), ServiceFile+".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return core.Wrap(core.CodeInternal, err)
	}
	if err := os.Rename(tmp, filepath.Join(r.Dir(t), ServiceFile)); err != nil {
		return core.Wrap(core.CodeInternal, err)
	}
	return nil
}

// Exists reports whether t is registered: its database is there.
func (r *Registry) Exists(t core.TenantID) bool {
	if !t.Valid() {
		return false
	}
	_, err := os.Stat(r.DBPath(t))
	return err == nil
}

// Remove deletes the tenant's directory. It is moved aside first, in one
// step, so a crash leaves no half tenant: SweepRemoved finishes the job. The
// caller has closed the tenant's database. A missing tenant is not an error.
func (r *Registry) Remove(t core.TenantID) error {
	if err := core.RequireTenant(t); err != nil {
		return err
	}
	aside := filepath.Join(r.root, purgeDir)
	if err := os.MkdirAll(aside, 0o750); err != nil {
		return core.Wrap(core.CodeInternal, err)
	}
	to, err := os.MkdirTemp(aside, string(t)+"-")
	if err != nil {
		return core.Wrap(core.CodeInternal, err)
	}
	if err := os.Rename(r.Dir(t), filepath.Join(to, "tenant")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return core.Wrap(core.CodeInternal, fmt.Errorf("remove tenant %s: %w", t, err))
	}
	return r.SweepRemoved()
}

// SweepRemoved deletes what Remove moved aside.
func (r *Registry) SweepRemoved() error {
	if err := os.RemoveAll(filepath.Join(r.root, purgeDir)); err != nil {
		return core.Wrap(core.CodeInternal, err)
	}
	return nil
}

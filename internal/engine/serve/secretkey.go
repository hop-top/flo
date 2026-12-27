package serve

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	secretfile "hop.top/kit/go/storage/secret/file"

	"hop.top/flo/internal/core"
)

// keyCheckFile holds a known value sealed with the secrets key of the data
// root: the key given at a start is the one the secrets were sealed with, or
// the start stops.
const keyCheckFile = "secrets.check"

const keyCheckValue = "flo secrets key check v1"

type keyCheck struct {
	// Sealed is false while the secrets stored before the key are being
	// sealed.
	Sealed bool   `json:"sealed"`
	Value  []byte `json:"value"`
}

// CheckSecretsKey fails when the secrets key is not the one of the data root:
// missing where secrets are sealed, or another one. A key given to a data
// root of plain secrets seals them, once.
func (e *Engine) CheckSecretsKey(ctx context.Context) error {
	path := filepath.Join(e.Config.Root, keyCheckFile)
	keeper := e.Config.SecretsKeeper
	var check keyCheck
	b, err := os.ReadFile(path) //nolint:gosec // the engine's own file
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if keeper == nil {
			return nil
		}
		value, err := keeper.Encrypt(ctx, []byte(keyCheckValue))
		if err != nil {
			return core.Wrap(core.CodeInternal, err)
		}
		// Written before a secret is sealed: a start cut short goes on with
		// this key or with none.
		check = keyCheck{Value: value}
		if err := writeKeyCheck(path, check); err != nil {
			return err
		}
	case err != nil:
		return core.Wrap(core.CodeInternal, err)
	default:
		if err := json.Unmarshal(b, &check); err != nil {
			return core.Errorf(core.CodeInternal, "%s: %w", path, err)
		}
		if keeper == nil {
			return core.New(core.CodeUsage, "the secrets of this data root are encrypted: set FLO_SECRETS_KEY to the key they were stored with")
		}
		if got, err := keeper.Decrypt(ctx, check.Value); err != nil || string(got) != keyCheckValue {
			return core.New(core.CodeUsage, "FLO_SECRETS_KEY is not the key the secrets of this data root were stored with")
		}
	}
	if check.Sealed {
		return nil
	}
	sealed, err := e.sealSecrets(ctx)
	if err != nil || !sealed {
		return err
	}
	check.Sealed = true
	return writeKeyCheck(path, check)
}

// sealSecrets encrypts the tenants' secrets stored plain. The service's own
// files beside them are not secrets of a tenant. all is false when a tenant's
// could not be: its start-up pass says why and tries again, and the check is
// left unsealed so that the next start does too.
func (e *Engine) sealSecrets(ctx context.Context) (all bool, err error) {
	ents, err := os.ReadDir(e.secretsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, core.Wrap(core.CodeInternal, err)
	}
	all = true
	for _, ent := range ents {
		t := core.TenantID(ent.Name())
		if !ent.IsDir() || !t.Valid() {
			continue
		}
		if err := e.sealTenant(ctx, t); err != nil {
			e.failTenant(t, "secrets", err)
			all = false
		}
	}
	return all, nil
}

// sealTenant encrypts what one tenant has stored plain.
func (e *Engine) sealTenant(ctx context.Context, t core.TenantID) error {
	dir := e.secretsDir()
	plain := secretfile.New(dir, nil)
	sealed := secretfile.New(dir, e.Config.SecretsKeeper)
	keys, err := plain.List(ctx, string(t)+"/")
	if err != nil {
		return core.Wrap(core.CodeInternal, err)
	}
	for _, key := range keys {
		if _, err := sealed.Get(ctx, key); err == nil {
			continue // sealed before the start was cut short, or since
		}
		s, err := plain.Get(ctx, key)
		if err != nil {
			return core.Wrap(core.CodeInternal, err)
		}
		if err := sealed.Set(ctx, key, s.Value); err != nil {
			return core.Wrap(core.CodeInternal, err)
		}
	}
	return nil
}

func writeKeyCheck(path string, c keyCheck) error {
	b, err := json.Marshal(c)
	if err != nil {
		return core.Wrap(core.CodeInternal, err)
	}
	if err := os.WriteFile(path+".tmp", b, 0o600); err != nil {
		return core.Wrap(core.CodeInternal, err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return core.Wrap(core.CodeInternal, err)
	}
	return nil
}

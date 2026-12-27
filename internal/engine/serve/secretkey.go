package serve

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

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
	if err := e.sealSecrets(ctx); err != nil {
		return err
	}
	check.Sealed = true
	return writeKeyCheck(path, check)
}

// sealSecrets encrypts the tenants' secrets stored plain. The service's own
// files beside them are not secrets of a tenant.
func (e *Engine) sealSecrets(ctx context.Context) error {
	dir := e.secretsDir()
	plain := secretfile.New(dir, nil)
	sealed := secretfile.New(dir, e.Config.SecretsKeeper)
	keys, err := plain.List(ctx, "")
	if err != nil {
		return core.Wrap(core.CodeInternal, err)
	}
	for _, key := range keys {
		tenant, _, nested := strings.Cut(key, "/")
		if !nested || !core.TenantID(tenant).Valid() {
			continue
		}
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

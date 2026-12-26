package api

import (
	"context"
	"net/http"
	"regexp"
	"slices"

	"hop.top/flo/internal/core"
)

const maxSecret = 8 << 10

var secretNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

type tenantView struct {
	Tenant       core.TenantID `json:"tenant"`
	Created      bool          `json:"created"`
	Capabilities []string      `json:"capabilities"`
}

func (s *Server) putTenant(ctx context.Context, r *http.Request) (int, any, error) {
	t, err := core.ParseTenant(r.PathValue("tenant"))
	if err != nil {
		return 0, nil, err //nolint:wrapcheck // *core.Error
	}
	res, err := s.eng.ProvisionTenant(ctx, t)
	if err != nil {
		return 0, nil, err //nolint:wrapcheck // *core.Error
	}
	status := http.StatusOK
	if res.Created {
		status = http.StatusCreated
	}
	return status, tenantView{Tenant: t, Created: res.Created, Capabilities: res.Capabilities}, nil
}

func (s *Server) deleteTenant(ctx context.Context, r *http.Request) (int, any, error) {
	t, err := core.ParseTenant(r.PathValue("tenant"))
	if err != nil {
		return 0, nil, err //nolint:wrapcheck // *core.Error
	}
	// A purge that began is finished even when the caller stops waiting.
	if err := s.eng.PurgeTenant(context.WithoutCancel(ctx), t); err != nil {
		return 0, nil, err //nolint:wrapcheck // *core.Error
	}
	return http.StatusNoContent, nil, nil
}

func (s *Server) getTenant(ctx context.Context, _ *http.Request, t core.TenantID) (int, any, error) {
	grants, err := s.eng.Grants.List(ctx, t, s.eng.Config.Engine)
	if err != nil {
		return 0, nil, err //nolint:wrapcheck // *core.Error
	}
	caps := []string{}
	for _, g := range grants {
		caps = append(caps, g.Capability)
	}
	slices.Sort(caps)
	return http.StatusOK, tenantView{Tenant: t, Capabilities: caps}, nil
}

func secretName(r *http.Request) (string, error) {
	n := r.PathValue("name")
	if !secretNameRe.MatchString(n) {
		return "", core.New(core.CodeUsage, "secret name: want lowercase letters, digits, - and _ (max 64)")
	}
	return n, nil
}

func (s *Server) putSecret(ctx context.Context, r *http.Request, t core.TenantID) (int, any, error) {
	name, err := secretName(r)
	if err != nil {
		return 0, nil, err
	}
	var in struct {
		Value string `json:"value"`
	}
	if err := decode(r, &in, false); err != nil {
		return 0, nil, err
	}
	if in.Value == "" || len(in.Value) > maxSecret {
		return 0, nil, core.Errorf(core.CodeUsage, "value: want 1 to %d bytes", maxSecret)
	}
	return http.StatusNoContent, nil, s.eng.SetSecret(ctx, t, name, []byte(in.Value))
}

func (s *Server) deleteSecret(ctx context.Context, r *http.Request, t core.TenantID) (int, any, error) {
	name, err := secretName(r)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusNoContent, nil, s.eng.DeleteSecret(ctx, t, name)
}

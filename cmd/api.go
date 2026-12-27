package cmd

import (
	"context"
	"errors"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	kitcli "hop.top/kit/go/console/cli"
	"hop.top/kit/go/console/output"
	"hop.top/kit/go/core/identity"
	"hop.top/kit/go/storage/secret"
	secretfile "hop.top/kit/go/storage/secret/file"
	secretlocal "hop.top/kit/go/storage/secret/local"

	"hop.top/flo/internal/api"
	"hop.top/flo/internal/core"
	"hop.top/flo/internal/engine/serve"
)

// Settings of `flo api serve`.
const (
	// EnvAPIToken is the service token. It is read from the environment or
	// the secret file apiTokenKey, never from a config file.
	EnvAPIToken = "FLO_API_TOKEN" //nolint:gosec // the name of a variable
	// apiTokenKey is the token's place under <data root>/secrets. No tenant id
	// starts with an underscore.
	apiTokenKey = "_service/api_token" //nolint:gosec // a file name

	defaultListen = "127.0.0.1:8787"
	// defaultRunsRetention is how long a service keeps run history.
	defaultRunsRetention = "2160h" // 90 days

	configAPIListen     = "api.listen"
	configAPIPack       = "api.pack"
	configShareDataRoot = "api.share_data_root"
	// What one service tenant may use: bytes on disk, runs started in an
	// hour and at once. Unset takes the default, 0 sets no limit.
	configStorageQuota = "api.storage_quota"
	configStartRate    = "api.start_rate"
	configStartBurst   = "api.start_burst"
	configMaxPayload   = "api.max_payload"
	// EnvSecretsKey holds the key that encrypts service tenants' secrets at
	// rest: a PEM PKCS #8 Ed25519 private key. Read from the environment only.
	EnvSecretsKey = "FLO_SECRETS_KEY" //nolint:gosec // the name of a variable
	// apiPollers is the default number of workers of a service: a tenant's
	// share is a quarter of them.
	apiPollers           = "16"
	configRunsRetention  = "runs.retention"
	configActivationGate = "engine.activation_gate"
)

// apiStopped is what `flo api serve` prints when it stops.
type apiStopped struct {
	Status string `json:"status" yaml:"status"`
	Root   string `json:"root" yaml:"root"`
	Listen string `json:"listen" yaml:"listen"`
}

// addAPI registers the `flo api` noun: serve.
func addAPI(root *kitcli.Root, eng EngineFunc) {
	a := &cobra.Command{Use: "api", Short: "the HTTP service for a host platform"}
	a.AddCommand(apiServeCmd(root, eng))
	root.Cmd.AddCommand(a)
}

func apiServeCmd(root *kitcli.Root, eng EngineFunc) *cobra.Command {
	c := &cobra.Command{
		Use:   "serve",
		Short: "Run the engine and its HTTP API",
		Long: "Run the engine with the HTTP API of docs/spec/service-api.yaml until SIGINT or SIGTERM. " +
			"It takes the place of `flo engine serve`: one of the two serves a data root. " +
			"Its data root is its own: it refuses one holding tenants made otherwise unless api.share_data_root is true. " +
			"A service tenant's flows are the templates in the pack's templates/ directory, read at start; an " +
			"unreasonable one stops the service. A tenant keeps at most api.storage_quota bytes (2 GiB) and starts " +
			"at most api.start_rate runs an hour (600), api.start_burst at once (100); a trigger payload is at most " +
			"api.max_payload bytes (65536). " +
			"With FLO_SECRETS_KEY (a PEM Ed25519 private key) the tenants' secrets are encrypted at rest. " +
			"Set api.pack (FLO_API_PACK) to the installed pack holding the platform's actions, and the " +
			"service token (at least 32 characters) in FLO_API_TOKEN or in <data root>/secrets/" + apiTokenKey + ". " +
			"It listens on a loopback or private address only, without TLS. Unless configured otherwise, " +
			"activation needs a valid flow only and finished runs of service tenants are kept 90 days.",
		Args: cobra.NoArgs,
	}
	listen := c.Flags().String("listen", "", "address to listen on (default "+defaultListen+", or api.listen)")
	c.RunE = func(cmd *cobra.Command, _ []string) error {
		if eng == nil {
			return core.New(core.CodeEngineUnreachable, "the engine is not wired in this build")
		}
		addr := *listen
		if addr == "" {
			addr = setting(root, "FLO_API_LISTEN", configAPIListen)
		}
		if addr == "" {
			addr = defaultListen
		}
		if err := api.CheckListen(addr); err != nil {
			return err //nolint:wrapcheck // *core.Error
		}
		if setting(root, "FLO_API_PACK", configAPIPack) == "" {
			return core.New(core.CodeUsage, "api.pack is not set: name the installed pack of the platform's actions")
		}
		if root != nil && root.Viper != nil {
			// What a service defaults to; any configured value wins.
			root.Viper.SetDefault(configActivationGate, serve.GateValidated)
			root.Viper.SetDefault(configRunsRetention, defaultRunsRetention)
			root.Viper.SetDefault("engine.pollers", apiPollers)
			root.Viper.SetDefault("jobs.retention", root.Viper.GetString(configRunsRetention))
		}
		ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		e, err := eng(ctx)
		if err != nil {
			return err
		}
		if setting(root, "FLO_API_SHARE_DATA_ROOT", configShareDataRoot) != "true" {
			foreign, err := e.ForeignTenants(ctx)
			if err != nil {
				return err //nolint:wrapcheck // *core.Error
			}
			if len(foreign) > 0 {
				return core.Errorf(core.CodeUsage, "the data root %s holds tenants this service did not make (%v): give the service its own",
					e.Config.Root, foreign).
					WithSuggestion("set FLO_DATA_DIR to an empty directory, or " + configShareDataRoot + "=true to serve them as they are")
			}
		}
		token, err := serviceToken(ctx, e.Config.Root)
		if err != nil {
			return err
		}
		srv, err := api.New(e, token, e.Config.Logger)
		if err != nil {
			return err //nolint:wrapcheck // *core.Error
		}
		// Refuse a missing platform pack now, not on the first tenant.
		if err := e.CheckPlatform(); err != nil {
			return err //nolint:wrapcheck // *core.Error
		}
		l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
		if err != nil {
			return core.Errorf(core.CodeUsage, "listen on %s: %v", addr, err)
		}
		e.Config.Logger.Info("api serving", "listen", l.Addr().String())
		if err := api.Serve(ctx, srv, l); err != nil {
			return err //nolint:wrapcheck // *core.Error
		}
		return output.Dispatch(cmd, root.Viper, apiStopped{Status: "stopped", Root: e.Config.Root, Listen: l.Addr().String()})
	}
	kitcli.SetSideEffect(c, kitcli.SideEffectWriteLocal)
	kitcli.SetIdempotency(c, kitcli.IdempotencyYes)
	kitcli.SetRetryable(c, true)
	_ = kitcli.SetOutputSchema(c, kitcli.OutputSchema{Type: &apiStopped{}, Version: engineSchemaVersion})
	_ = kitcli.SetExamples(c, []kitcli.Example{
		{Title: "serve on loopback", Command: "flo api serve"},
		{Title: "serve on a private address", Command: "flo api serve --listen 10.0.0.5:8787"},
	})
	_ = kitcli.SetNextSteps(c, []kitcli.NextStep{
		{When: "the service runs", Suggest: "flo status", Reason: "see the engine it runs"},
	})
	return c
}

// secretsKeeper is the encryption at rest of service secrets, nil without a
// key.
func secretsKeeper() (secret.Keeper, error) {
	raw := os.Getenv(EnvSecretsKey)
	if raw == "" {
		return nil, nil //nolint:nilnil // no key: stored as they are
	}
	kp, err := identity.ParsePrivateKey([]byte(raw))
	if err != nil {
		return nil, core.Errorf(core.CodeUsage, "%s: want a PEM PKCS #8 Ed25519 private key", EnvSecretsKey)
	}
	return secretlocal.NewKeeper(kp), nil
}

// serviceToken reads the token: the environment, else the secret file.
func serviceToken(ctx context.Context, root string) (string, error) {
	if t := strings.TrimSpace(os.Getenv(EnvAPIToken)); t != "" {
		return t, nil
	}
	s, err := secretfile.New(serve.SecretsDir(root), nil).Get(ctx, apiTokenKey)
	if errors.Is(err, secret.ErrNotFound) {
		return "", core.Errorf(core.CodeUsage, "no service token: set %s or write %s/%s", EnvAPIToken, serve.SecretsDir(root), apiTokenKey)
	}
	if err != nil {
		return "", core.Errorf(core.CodeInternal, "read the service token: %w", err)
	}
	return strings.TrimSpace(string(s.Value)), nil
}

package core

import (
	"context"
	"slices"
)

type originsKey struct{}

// WithPinnedOrigins limits every request a node sends under ctx to origins
// (scheme://host:port) and forbids following redirects. An empty list allows
// no address at all.
func WithPinnedOrigins(ctx context.Context, origins []string) context.Context {
	return context.WithValue(ctx, originsKey{}, slices.Clone(origins))
}

// PinnedOrigins returns the origins ctx is limited to; pinned is false when
// it carries no limit.
func PinnedOrigins(ctx context.Context) (origins []string, pinned bool) {
	o, ok := ctx.Value(originsKey{}).([]string)
	return o, ok
}

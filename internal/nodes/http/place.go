package httpnode

import (
	"context"
	"net/url"
	"slices"
	"strings"

	"hop.top/flo/internal/core"
	"hop.top/flo/internal/nodes/render"
	"hop.top/flo/spec/cel"
)

// boundURL renders the URL of an action whose addresses are pinned, so that a
// value can fill a path segment or a query value and nothing else: the final
// URL calls the endpoint the node declares. A value read from the pack's
// configuration is the operator's and goes in as it is.
func boundURL(env *render.Env, src string, act cel.Activation) (string, *core.Error) {
	out, err := env.Placed(context.Background(), src, act, place)
	if err != nil {
		if ce := core.CodeOf(err); ce != "" {
			return "", core.Wrap(ce, err)
		}
		return "", render.Fail("request.url", err)
	}
	return out, nil
}

// place is the text a value takes at its position in the URL built so far.
func place(before string, refs cel.Refs, v any) (string, error) {
	text := render.Text(v)
	if !slices.ContainsFunc(refs.Namespaces, func(ns string) bool { return ns != "config" }) {
		return text, nil
	}
	if strings.ContainsAny(before, "?#") {
		return url.QueryEscape(text), nil
	}
	_, rest, ok := strings.Cut(before, "://")
	switch {
	case !ok || !strings.Contains(rest, "/"):
		return "", core.New(core.CodeFlowRestricted, "request.url: a value may not choose the address called")
	case text == "":
		return "", core.New(core.CodeInputInvalid, "request.url: an empty value would call another path")
	}
	// Servers and proxies decode %2F and take \ for /: what would then read
	// as a dot segment is refused.
	for _, seg := range strings.FieldsFunc(text, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == "." || seg == ".." {
			return "", core.New(core.CodeInputInvalid, `request.url: a value may not hold a "." or ".." segment`)
		}
	}
	// Decoding it once gives the value back: what it still encodes, a second
	// decoding would turn into another path.
	lower := strings.ToLower(text)
	for _, enc := range []string{"%2e", "%2f", "%5c"} {
		if strings.Contains(lower, enc) {
			return "", core.New(core.CodeInputInvalid, "request.url: a value may not hold an encoded dot or slash")
		}
	}
	return escapeSegment(text), nil
}

// escapeSegment escapes everything but the unreserved characters of RFC 3986,
// ";" and "@" included: some servers read them as more than text.
func escapeSegment(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("-._~", c) >= 0 {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hex[c>>4])
		b.WriteByte(hex[c&0x0f])
	}
	return b.String()
}

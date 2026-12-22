// Package upstream provides utilities for propagating HTTP headers
// from incoming API requests to outbound toolset HTTP calls.
package upstream

import (
	"cmp"
	"context"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/docker/docker-agent/pkg/js"
	"github.com/docker/docker-agent/pkg/upstream/headertransport"
)

type contextKey struct{}

// WithHeaders returns a new context carrying the given HTTP headers.
func WithHeaders(ctx context.Context, h http.Header) context.Context {
	return context.WithValue(ctx, contextKey{}, h)
}

// HeadersFromContext retrieves upstream HTTP headers from the context.
// Returns nil if no headers are present.
func HeadersFromContext(ctx context.Context) http.Header {
	h, _ := ctx.Value(contextKey{}).(http.Header)
	return h
}

// Handler wraps an http.Handler to store the incoming HTTP request
// headers in the request context for downstream toolset forwarding.
func Handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := WithHeaders(r.Context(), r.Header.Clone())
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// HeaderResolver resolves configured header values into the final values to
// set on an outbound request. It is invoked once per request with the
// request's context, so implementations can consult dynamic sources (e.g.
// upstream headers stored in the context, or environment providers backed
// by rotating credentials) without going stale on long-lived connections.
type HeaderResolver = headertransport.Resolver

// NewHeaderTransport wraps an http.RoundTripper to set custom headers. The
// first request pins the origin; redirects to another origin do not receive
// the configured headers.
func NewHeaderTransport(base http.RoundTripper, headers map[string]string) http.RoundTripper {
	return newHeaderTransport(base, "", headers, nil)
}

// NewHeaderTransportForOrigin is like NewHeaderTransport, but pins the origin
// before the first request so a shared transport cannot be initialized by the
// wrong caller.
func NewHeaderTransportForOrigin(base http.RoundTripper, origin string, headers map[string]string) http.RoundTripper {
	return newHeaderTransport(base, origin, headers, nil)
}

// NewHeaderTransportWithResolver is like NewHeaderTransport but resolves the
// header values through resolve on every request.
func NewHeaderTransportWithResolver(base http.RoundTripper, headers map[string]string, resolve HeaderResolver) http.RoundTripper {
	return newHeaderTransport(base, "", headers, resolve)
}

// NewHeaderTransportWithResolverForOrigin combines per-request resolution with
// an explicitly pinned origin.
func NewHeaderTransportWithResolverForOrigin(base http.RoundTripper, origin string, headers map[string]string, resolve HeaderResolver) http.RoundTripper {
	return newHeaderTransport(base, origin, headers, resolve)
}

func newHeaderTransport(base http.RoundTripper, origin string, headers map[string]string, resolve HeaderResolver) http.RoundTripper {
	if resolve == nil {
		resolve = ResolveHeaders
	}
	return headertransport.New(base, origin, headers, resolve)
}

// SameOrigin reports whether target has the same scheme, host, and effective
// port as rawURL.
func SameOrigin(rawURL string, target *url.URL) bool {
	return headertransport.SameOrigin(rawURL, target)
}

// ResolveHeaders resolves ${headers.NAME} placeholders in header values
// using upstream headers from the context. Header names in the placeholder
// are case-insensitive, matching HTTP header convention.
//
// For example, given the config header:
//
//	Authorization: ${headers.Authorization}
//
// and an upstream request with "Authorization: Bearer token", the resolved
// value will be "Bearer token".
func ResolveHeaders(ctx context.Context, headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return headers
	}

	upstream := HeadersFromContext(ctx)
	if upstream == nil {
		return headers
	}

	return js.ExpandMapFunc(headers, "headers", upstream.Get, rewriteBracketNotation)
}

// ResolveHeadersWithoutCaller resolves headers for a destination that must
// learn nothing of the caller's request: lookups return nothing, and a header
// that reads one, by name or through the JS global object, is withheld.
func ResolveHeadersWithoutCaller(ctx context.Context, headers map[string]string) (kept map[string]string, withheld []string) {
	caller := HeadersFromContext(ctx) != nil
	kept = make(map[string]string, len(headers))
	for name, value := range headers {
		read := HasPlaceholder(value)
		if !read && caller {
			// One VM per value: none sees what another stored.
			lookup := func(string) string { read = true; return "" }
			value = js.ExpandMapFunc(map[string]string{name: value}, "headers", lookup, rewriteBracketNotation)[name]
		}
		if read {
			withheld = append(withheld, name)
			continue
		}
		kept[name] = value
	}
	slices.Sort(withheld)
	return kept, withheld
}

// HasPlaceholder reports whether an expression of value may read a request
// header, whatever the expression around it.
func HasPlaceholder(value string) bool {
	return headersWordRe.MatchString(js.ExpressionText(value))
}

// headerAccessRe matches a header read by a literal name.
var headerAccessRe = regexp.MustCompile(`\bheaders(?:\.([A-Za-z_$][\w$]*)|\[\s*(?:"([^"\\]*)"|'([^'\\]*)')\s*\])`)

var headersWordRe = regexp.MustCompile(`\bheaders\b`)

// PlaceholderNames returns the canonical names of the request headers that
// values read by a literal name. exact is false when they may read others,
// as ${headers['X-' + 'Token']} does. Names are read from the text, not by
// evaluating it: evaluation skips the operands a short circuit leaves out.
func PlaceholderNames(values map[string]string) (names []string, exact bool) {
	exact = true
	for _, v := range values {
		v = js.ExpressionText(rewriteBracketNotation(v))
		for _, m := range headerAccessRe.FindAllStringSubmatch(v, -1) {
			name := http.CanonicalHeaderKey(cmp.Or(m[1], m[2], m[3]))
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
		if headersWordRe.MatchString(headerAccessRe.ReplaceAllString(v, "")) {
			exact = false
		}
	}
	return names, exact
}

// headerPlaceholderRe matches ${headers.NAME} and captures the header
// name so we can rewrite it to bracket notation for the JS runtime.
var headerPlaceholderRe = regexp.MustCompile(`\$\{\s*headers\.([^}]+)\}`)

// rewriteBracketNotation rewrites ${headers.NAME} to ${headers["NAME"]}
// so that header names containing hyphens (e.g. X-Request-Id) are
// accessed correctly by the JS runtime.
func rewriteBracketNotation(text string) string {
	return headerPlaceholderRe.ReplaceAllStringFunc(text, func(m string) string {
		parts := headerPlaceholderRe.FindStringSubmatch(m)
		name := strings.TrimSpace(parts[1])
		return `${headers["` + name + `"]}`
	})
}

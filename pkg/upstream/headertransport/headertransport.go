// Package headertransport sets configured headers on the requests of one
// origin. It is a leaf package: embedders link it without a JS engine.
package headertransport

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
)

// Resolver resolves configured header values into the values set on one
// outbound request.
type Resolver func(ctx context.Context, headers map[string]string) map[string]string

// New wraps base to set headers, resolved through resolve on every request,
// on the requests to origin. An empty origin pins the first request's: a
// redirect to another origin, or from https to http, does not get them.
func New(base http.RoundTripper, origin string, headers map[string]string, resolve Resolver) http.RoundTripper {
	return &headerTransport{base: base, origin: parseOrigin(origin), headers: headers, resolve: resolve}
}

type headerTransport struct {
	base       http.RoundTripper
	originOnce sync.Once
	origin     string
	headers    map[string]string
	resolve    Resolver
}

func (t *headerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Response != nil && req.Response.Request.URL.Scheme == "https" && req.URL.Scheme != "https" {
		return nil, fmt.Errorf("refusing HTTPS downgrade redirect to %q", req.URL.Redacted())
	}

	t.originOnce.Do(func() {
		if t.origin == "" {
			t.origin = requestOrigin(req)
		}
	})

	req = req.Clone(req.Context())
	if requestOrigin(req) == t.origin {
		for key, value := range t.resolve(req.Context(), t.headers) {
			req.Header.Set(key, value)
		}
	}
	return t.base.RoundTrip(req)
}

// SameOrigin reports whether target has the same scheme, host, and effective
// port as rawURL.
func SameOrigin(rawURL string, target *url.URL) bool {
	return parseOrigin(rawURL) != "" && parseOrigin(rawURL) == origin(target)
}

func parseOrigin(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return origin(u)
}

func requestOrigin(req *http.Request) string {
	if req == nil {
		return ""
	}
	return origin(req.URL)
}

func origin(u *url.URL) string {
	if u == nil || u.Scheme == "" || u.Host == "" {
		return ""
	}

	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if addr, err := netip.ParseAddr(host); err == nil {
		host = addr.Unmap().String()
	}

	port := u.Port()
	if port != "" && (scheme != "http" || port != "80") && (scheme != "https" || port != "443") {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return scheme + "://" + host
}

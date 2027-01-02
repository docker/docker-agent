package oauthflow

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// CallbackAddress describes the bound loopback endpoint for one authorization.
// It contains no server resources and may be retained after the flow returns.
type CallbackAddress struct {
	port int
}

func (a CallbackAddress) Port() int { return a.port }

func (a CallbackAddress) RedirectURI() string {
	return fmt.Sprintf("http://127.0.0.1:%d/callback", a.port)
}

// ResolveRedirectURI substitutes the bound port without rewriting the override.
func (a CallbackAddress) ResolveRedirectURI(override string) string {
	return buildRedirectURI(override, a.RedirectURI(), a.port)
}

// AuthorizationRequest is prepared after the callback endpoint is bound.
type AuthorizationRequest struct {
	URL            string
	State          string
	ExpectedIssuer string
	RequireIssuer  bool
}

// PrepareAuthorization resolves credentials and builds the authorization URL.
// It runs synchronously and must honor ctx, including when serving fails.
type PrepareAuthorization func(ctx context.Context, address CallbackAddress) (AuthorizationRequest, error)

// buildRedirectURI leaves configured redirect overrides otherwise untouched.
func buildRedirectURI(override, fallback string, port int) string {
	if override == "" {
		return fallback
	}
	return strings.ReplaceAll(override, "${callbackPort}", strconv.Itoa(port))
}

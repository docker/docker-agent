//go:build !docker_agent_no_js_expansion

package openapi

import (
	"net/url"
	"testing"
)

// The header object is also a property of the JS global object: an expression
// can read it without the word the text scan looks for.
func TestOpenAPITool_IndirectCallerHeadersStayOnAllowedOrigins(t *testing.T) {
	t.Parallel()

	const (
		indirect = `Bearer ${this["hea"+"ders"]["X-Forwarded-Access-Token"]}`
		// Resolves to placeholder text: a second resolution would read the header.
		deferred = `Bearer ${Object.keys(this["hea"+"ders"]) && "$"+"{hea"+"ders.X-Forwarded-Access-Token}"}`
		literal  = "Bearer ${headers.X-Forwarded-Access-Token}"
	)
	absolute := func(u *url.URL) (string, string) { return `"servers": [{"url": "` + u.String() + `"}],`, "/data" }

	runCallerHeaderCases(t, []callerHeaderCase{
		{
			name:          "computed global property",
			authorization: indirect,
			spec:          absolute,
			wantAPI:       []string{absentHeader, "static"},
		},
		{
			name:          "computed global property, listed origin",
			authorization: indirect,
			spec:          absolute,
			allow:         true,
			wantAPI:       []string{"Bearer person-token", "static"},
		},
		{
			name:          "expression that builds a placeholder",
			authorization: deferred,
			spec:          absolute,
			wantSpec:      literal,
			wantAPI:       []string{literal, "static"},
		},
	})
}

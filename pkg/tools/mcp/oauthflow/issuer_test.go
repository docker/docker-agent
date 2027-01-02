package oauthflow

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExpectedIssuerFromURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		input          string
		wantIssuer     string
		wantWellKnown  bool
		wantErrContain string
	}{
		{
			name:       "origin issuer",
			input:      "https://auth.example.com",
			wantIssuer: "https://auth.example.com",
		},
		{
			name:       "issuer with path",
			input:      "https://auth.example.com/tenant",
			wantIssuer: "https://auth.example.com/tenant",
		},
		{
			name:       "issuer preserves trailing slash",
			input:      "https://auth.example.com/tenant/",
			wantIssuer: "https://auth.example.com/tenant/",
		},
		{
			name:          "direct oauth-authorization-server origin",
			input:         "https://auth.example.com/.well-known/oauth-authorization-server",
			wantIssuer:    "https://auth.example.com",
			wantWellKnown: true,
		},
		{
			name:          "direct oauth-authorization-server path-inserted",
			input:         "https://auth.example.com/.well-known/oauth-authorization-server/tenant",
			wantIssuer:    "https://auth.example.com/tenant",
			wantWellKnown: true,
		},
		{
			name:          "direct oauth-authorization-server path-appended",
			input:         "https://auth.example.com/tenant/.well-known/oauth-authorization-server",
			wantIssuer:    "https://auth.example.com/tenant",
			wantWellKnown: true,
		},
		{
			name:          "direct oauth-authorization-server preserves percent-escaped path-inserted",
			input:         "https://auth.example.com/.well-known/oauth-authorization-server/team%2Fblue",
			wantIssuer:    "https://auth.example.com/team%2Fblue",
			wantWellKnown: true,
		},
		{
			name:          "direct oauth-authorization-server preserves percent-escaped path-appended",
			input:         "https://auth.example.com/team%2Fblue/.well-known/oauth-authorization-server",
			wantIssuer:    "https://auth.example.com/team%2Fblue",
			wantWellKnown: true,
		},
		{
			name:          "direct openid-configuration origin",
			input:         "https://auth.example.com/.well-known/openid-configuration",
			wantIssuer:    "https://auth.example.com",
			wantWellKnown: true,
		},
		{
			name:          "direct openid-configuration path-inserted",
			input:         "https://auth.example.com/.well-known/openid-configuration/tenant",
			wantIssuer:    "https://auth.example.com/tenant",
			wantWellKnown: true,
		},
		{
			name:          "direct openid-configuration path-appended",
			input:         "https://auth.example.com/tenant/.well-known/openid-configuration",
			wantIssuer:    "https://auth.example.com/tenant",
			wantWellKnown: true,
		},
		{
			name:           "missing scheme and host",
			input:          "/relative/path",
			wantErrContain: "scheme and host are required",
		},
		{
			name:           "query rejected",
			input:          "https://auth.example.com/tenant?foo=bar",
			wantErrContain: "must not contain a query or fragment",
		},
		{
			name:           "empty query marker rejected",
			input:          "https://auth.example.com/tenant/?",
			wantErrContain: "must not contain a query or fragment",
		},
		{
			name:           "fragment rejected",
			input:          "https://auth.example.com/tenant#frag",
			wantErrContain: "must not contain a query or fragment",
		},
		{
			name:           "empty fragment marker rejected",
			input:          "https://auth.example.com/tenant/#",
			wantErrContain: "must not contain a query or fragment",
		},
		{
			name:           "userinfo rejected",
			input:          "https://user@auth.example.com/tenant",
			wantErrContain: "must not contain userinfo",
		},
		{
			name:           "unknown well-known path rejected",
			input:          "https://auth.example.com/.well-known/other-metadata",
			wantWellKnown:  true,
			wantErrContain: "unsupported well-known authorization server URL",
		},
		{
			name:           "nested well-known path rejected",
			input:          "https://auth.example.com/.well-known/oauth-authorization-server/.well-known/other",
			wantWellKnown:  true,
			wantErrContain: "unsupported well-known authorization server URL",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			issuer, isWellKnown, err := ExpectedIssuerFromURL(tt.input)
			if tt.wantErrContain != "" {
				require.ErrorContains(t, err, tt.wantErrContain)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantIssuer, issuer)
			assert.Equal(t, tt.wantWellKnown, isWellKnown)
		})
	}
}

func TestValidateDiscoveryIssuer(t *testing.T) {
	t.Parallel()

	require.NoError(t, ValidateDiscoveryIssuer("https://auth.example.com/tenant", "https://auth.example.com/tenant"))
	require.ErrorContains(t, ValidateDiscoveryIssuer("", "https://auth.example.com"), "missing issuer")
	require.ErrorContains(t, ValidateDiscoveryIssuer("https://auth.example.com", ""), "expected authorization server issuer must not be empty")
	require.ErrorContains(t, ValidateDiscoveryIssuer("https://auth.example.com/", "https://auth.example.com"), "does not match expected issuer")
	require.ErrorContains(t, ValidateDiscoveryIssuer("https://AUTH.EXAMPLE.COM", "https://auth.example.com"), "does not match expected issuer")
	require.ErrorContains(t, ValidateDiscoveryIssuer("https://evil.example.com", "https://auth.example.com"), "does not match expected issuer")
}

func TestValidateDiscoveryIssuerForURL(t *testing.T) {
	t.Parallel()

	// Direct well-known URLs accept both slashless and trailing-slash issuers (RFC 8414 §3.1).
	require.NoError(t, ValidateDiscoveryIssuerForURL("https://auth.example.com", "https://auth.example.com/.well-known/oauth-authorization-server"))
	require.NoError(t, ValidateDiscoveryIssuerForURL("https://auth.example.com/", "https://auth.example.com/.well-known/oauth-authorization-server"))
	require.NoError(t, ValidateDiscoveryIssuerForURL("https://auth.example.com/tenant", "https://auth.example.com/.well-known/oauth-authorization-server/tenant"))
	require.NoError(t, ValidateDiscoveryIssuerForURL("https://auth.example.com/tenant/", "https://auth.example.com/.well-known/oauth-authorization-server/tenant"))
	require.NoError(t, ValidateDiscoveryIssuerForURL("https://auth.example.com/tenant/", "https://auth.example.com/tenant/.well-known/oauth-authorization-server"))
	require.NoError(t, ValidateDiscoveryIssuerForURL("https://auth.example.com/team%2Fblue/", "https://auth.example.com/.well-known/oauth-authorization-server/team%2Fblue"))
	require.NoError(t, ValidateDiscoveryIssuerForURL("https://auth.example.com", "HTTPS://auth.example.com/.well-known/oauth-authorization-server"))
	require.NoError(t, ValidateDiscoveryIssuerForURL("https://auth.example.com/", "HTTPS://auth.example.com/.well-known/oauth-authorization-server"))
	require.NoError(t, ValidateDiscoveryIssuerForURL("https://auth.example.com/tenant/", "HTTPS://auth.example.com/.well-known/oauth-authorization-server/tenant"))

	// Non-well-known issuer URLs still require exact equality.
	require.ErrorContains(t, ValidateDiscoveryIssuerForURL("https://auth.example.com/", "https://auth.example.com"), "does not match expected issuer")
	require.ErrorContains(t, ValidateDiscoveryIssuerForURL("https://auth.example.com/tenant/", "https://auth.example.com/tenant"), "does not match expected issuer")

	// Reject mismatches, double slashes, invalid URL components, and well-known URLs declared as issuer.
	require.ErrorContains(t, ValidateDiscoveryIssuerForURL("https://auth.example.com//", "https://auth.example.com/.well-known/oauth-authorization-server"), "does not match expected issuer")
	require.ErrorContains(t, ValidateDiscoveryIssuerForURL("https://evil.example.com/", "https://auth.example.com/.well-known/oauth-authorization-server"), "does not match expected issuer")
	require.ErrorContains(t, ValidateDiscoveryIssuerForURL("https://auth.example.com/tenant/?", "https://auth.example.com/.well-known/oauth-authorization-server/tenant"), "not a valid issuer")
	require.ErrorContains(t, ValidateDiscoveryIssuerForURL("https://auth.example.com/tenant/#", "https://auth.example.com/.well-known/oauth-authorization-server/tenant"), "not a valid issuer")
	require.ErrorContains(t, ValidateDiscoveryIssuerForURL("https://user@auth.example.com/tenant", "https://auth.example.com/.well-known/oauth-authorization-server/tenant"), "not a valid issuer")
	require.ErrorContains(t, ValidateDiscoveryIssuerForURL("https://auth.example.com/.well-known/oauth-authorization-server", "https://auth.example.com/.well-known/oauth-authorization-server"), "not a valid issuer")
}

func TestValidateAuthorizationResponseIssuer(t *testing.T) {
	t.Parallel()

	const expected = "https://auth.example.com/tenant"

	tests := []struct {
		name           string
		expectedIssuer string
		requireIssuer  bool
		iss            string
		present        bool
		wantErrContain string
	}{
		{
			name:           "matching issuer when required",
			expectedIssuer: expected,
			requireIssuer:  true,
			iss:            expected,
			present:        true,
		},
		{
			name:           "matching issuer when optional",
			expectedIssuer: expected,
			requireIssuer:  false,
			iss:            expected,
			present:        true,
		},
		{
			name:           "missing issuer accepted when not required (legacy)",
			expectedIssuer: expected,
			requireIssuer:  false,
			present:        false,
		},
		{
			name:           "missing issuer rejected when required",
			expectedIssuer: expected,
			requireIssuer:  true,
			present:        false,
			wantErrContain: "missing required iss parameter",
		},
		{
			name:           "empty issuer rejected when required",
			expectedIssuer: expected,
			requireIssuer:  true,
			iss:            "",
			present:        true,
			wantErrContain: "iss parameter must not be empty",
		},
		{
			name:           "empty issuer rejected when optional",
			expectedIssuer: expected,
			requireIssuer:  false,
			iss:            "",
			present:        true,
			wantErrContain: "iss parameter must not be empty",
		},
		{
			name:           "mismatching issuer rejected",
			expectedIssuer: expected,
			requireIssuer:  false,
			iss:            "https://evil.example.com/tenant",
			present:        true,
			wantErrContain: "does not match expected issuer",
		},
		{
			name:           "trailing slash mismatch rejected (exact comparison)",
			expectedIssuer: expected,
			requireIssuer:  true,
			iss:            expected + "/",
			present:        true,
			wantErrContain: "does not match expected issuer",
		},
		{
			name:           "host case mismatch rejected (exact comparison)",
			expectedIssuer: expected,
			requireIssuer:  true,
			iss:            "https://AUTH.EXAMPLE.COM/tenant",
			present:        true,
			wantErrContain: "does not match expected issuer",
		},
		{
			name:           "present issuer without expected issuer rejected",
			expectedIssuer: "",
			requireIssuer:  false,
			iss:            expected,
			present:        true,
			wantErrContain: "without an expected issuer",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateAuthorizationResponseIssuer(tt.expectedIssuer, tt.requireIssuer, tt.iss, tt.present)
			if tt.wantErrContain != "" {
				require.ErrorContains(t, err, tt.wantErrContain)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestValidateAuthorizationResponseIssuerFromQuery(t *testing.T) {
	t.Parallel()

	const expected = "https://auth.example.com"

	require.NoError(t, ValidateAuthorizationResponseIssuerFromQuery(expected, true, url.Values{"iss": {expected}}))
	require.NoError(t, ValidateAuthorizationResponseIssuerFromQuery(expected, false, url.Values{}))
	require.ErrorContains(t, ValidateAuthorizationResponseIssuerFromQuery(expected, true, url.Values{}), "missing required iss")
	require.ErrorContains(t, ValidateAuthorizationResponseIssuerFromQuery(expected, false, url.Values{"iss": {""}}), "must not be empty")
	require.ErrorContains(t, ValidateAuthorizationResponseIssuerFromQuery(expected, true, url.Values{"iss": {expected, expected}}), "multiple iss parameters")
}

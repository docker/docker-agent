package tools

import (
	"net/url"
	"strings"
)

// credentialQueryParams are the query parameter names (lowercased) that carry
// rotating auth credentials rather than server/target identity. Any unlisted
// parameter (such as routing selectors like project_ref) stays in the identity.
var credentialQueryParams = map[string]struct{}{
	"access-token":         {},
	"access_token":         {},
	"accesstoken":          {},
	"api-key":              {},
	"api-token":            {},
	"api_key":              {},
	"api_token":            {},
	"apikey":               {},
	"apitoken":             {},
	"auth":                 {},
	"auth-token":           {},
	"auth_token":           {},
	"bearer":               {},
	"client_secret":        {},
	"jwt":                  {},
	"key":                  {},
	"password":             {},
	"secret":               {},
	"session_token":        {},
	"sig":                  {},
	"signature":            {},
	"token":                {},
	"x-amz-credential":     {},
	"x-amz-security-token": {},
	"x-amz-signature":      {},
	"x-api-key":            {},
	"x-auth-token":         {},
}

// CanonicalEndpointURL returns the non-credential portion of rawURL in canonical
// form: lowercased scheme and host, path/opaque, and sorted non-credential query
// parameters (stripping userinfo and fragment). Unparseable URLs are returned as
// is so identity can only unbind, never misbind.
func CanonicalEndpointURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	endpoint := strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host) + u.Opaque + u.EscapedPath()
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		// url.URL.Query() drops malformed pairs, which could hide routing params.
		return endpoint + "?" + u.RawQuery
	}
	for name := range query {
		if _, ok := credentialQueryParams[strings.ToLower(name)]; ok {
			query.Del(name)
		}
	}
	if len(query) > 0 {
		// Encode sorts parameters by name so reordered params keep the identity.
		endpoint += "?" + query.Encode()
	}
	return endpoint
}

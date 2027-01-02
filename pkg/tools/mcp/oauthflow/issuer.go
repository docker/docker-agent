package oauthflow

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

const (
	oauthASWellKnown = "/.well-known/oauth-authorization-server"
	oidcWellKnown    = "/.well-known/openid-configuration"
)

// ExpectedIssuerFromURL derives the expected RFC 8414 issuer identifier from
// an authorization server URL, supporting both issuer URLs and direct
// /.well-known/oauth-authorization-server or /.well-known/openid-configuration
// URLs (both path-inserted and path-appended forms).
func ExpectedIssuerFromURL(authServerURL string) (expectedIssuer string, isWellKnown bool, err error) {
	parsed, err := url.Parse(authServerURL)
	if err != nil {
		return "", false, fmt.Errorf("invalid authorization server URL %q: %w", authServerURL, err)
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return "", false, fmt.Errorf("invalid authorization server URL %q: scheme and host are required", authServerURL)
	}
	if parsed.User != nil {
		return "", false, fmt.Errorf("authorization server URL %q must not contain userinfo", authServerURL)
	}
	// RFC 8414 §2 forbids query and fragment components on issuer URLs,
	// including bare '?' (ForceQuery) or '#' markers.
	if parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "" || strings.ContainsAny(authServerURL, "?#") {
		return "", false, fmt.Errorf("authorization server URL %q must not contain a query or fragment", authServerURL)
	}

	if !strings.Contains(authServerURL, "/.well-known/") {
		return authServerURL, false, nil
	}

	origin := parsed.Scheme + "://" + parsed.Host
	path := parsed.EscapedPath()
	for _, wk := range []string{oauthASWellKnown, oidcWellKnown} {
		switch {
		case path == wk:
			return origin, true, nil
		case strings.HasPrefix(path, wk+"/"):
			rest := strings.TrimPrefix(path, wk)
			if !strings.Contains(rest, "/.well-known/") {
				return origin + rest, true, nil
			}
		case strings.HasSuffix(path, wk):
			prefix := strings.TrimSuffix(path, wk)
			if !strings.Contains(prefix, "/.well-known/") {
				return origin + prefix, true, nil
			}
		}
	}

	return "", true, fmt.Errorf("unsupported well-known authorization server URL %q", authServerURL)
}

// MetadataDiscoveryURLs returns the ordered list of well-known URLs to try
// when discovering authorization-server metadata for authServerURL.
func MetadataDiscoveryURLs(authServerURL string) ([]string, error) {
	if strings.Contains(authServerURL, "/.well-known/") {
		return []string{authServerURL}, nil
	}

	parsed, err := url.Parse(authServerURL)
	if err != nil {
		return nil, fmt.Errorf("invalid authorization server URL %q: %w", authServerURL, err)
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("authorization server URL %q must not contain userinfo", authServerURL)
	}
	// RFC 8414 §2 forbids query and fragment components on issuer URLs,
	// including bare '?' (ForceQuery) or '#' markers.
	if parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "" || strings.ContainsAny(authServerURL, "?#") {
		return nil, fmt.Errorf("authorization server URL %q must not contain a query or fragment", authServerURL)
	}
	origin := parsed.Scheme + "://" + parsed.Host
	path := strings.TrimSuffix(parsed.EscapedPath(), "/")

	if path == "" {
		return []string{
			origin + oauthASWellKnown,
			origin + oidcWellKnown,
		}, nil
	}

	return []string{
		origin + oauthASWellKnown + path,
		origin + path + oauthASWellKnown,
		origin + oidcWellKnown + path,
		origin + path + oidcWellKnown,
	}, nil
}

// ValidateDiscoveryIssuer verifies that a discovered metadata issuer is
// non-empty and matches expectedIssuer by exact string comparison (RFC 8414 §3.3).
func ValidateDiscoveryIssuer(metadataIssuer, expectedIssuer string) error {
	if expectedIssuer == "" {
		return errors.New("expected authorization server issuer must not be empty")
	}
	if metadataIssuer == "" {
		return errors.New("authorization server metadata missing issuer")
	}
	if metadataIssuer != expectedIssuer {
		return fmt.Errorf("authorization server metadata issuer %q does not match expected issuer %q", metadataIssuer, expectedIssuer)
	}
	return nil
}

// ValidateDiscoveryIssuerForURL verifies that metadataIssuer is valid for
// authServerURL. For an issuer URL, metadataIssuer must equal authServerURL
// verbatim (RFC 8414 §3.3). For a direct /.well-known/ URL, RFC 8414 §3.1
// strips a terminating slash when constructing the discovery URL, so
// metadataIssuer is accepted when it is a non-well-known issuer URL whose
// supported discovery URLs include authServerURL.
func ValidateDiscoveryIssuerForURL(metadataIssuer, authServerURL string) error {
	expectedIssuer, isWellKnown, err := ExpectedIssuerFromURL(authServerURL)
	if err != nil {
		return err
	}
	if !isWellKnown {
		return ValidateDiscoveryIssuer(metadataIssuer, expectedIssuer)
	}
	if metadataIssuer == "" {
		return errors.New("authorization server metadata missing issuer")
	}
	_, metadataIsWellKnown, err := ExpectedIssuerFromURL(metadataIssuer)
	if err != nil || metadataIsWellKnown {
		return fmt.Errorf("authorization server metadata issuer %q is not a valid issuer for %q", metadataIssuer, authServerURL)
	}
	candidates, err := MetadataDiscoveryURLs(metadataIssuer)
	if err != nil {
		return fmt.Errorf("authorization server metadata issuer %q is not a valid issuer for %q", metadataIssuer, authServerURL)
	}
	// MetadataDiscoveryURLs builds candidates from url.Parse, which lowercases
	// the scheme; normalize only the scheme on the direct discovery URL.
	normalizedDiscoveryURL := authServerURL
	if scheme, rest, ok := strings.Cut(authServerURL, "://"); ok {
		normalizedDiscoveryURL = strings.ToLower(scheme) + "://" + rest
	}
	if !slices.Contains(candidates, normalizedDiscoveryURL) {
		return fmt.Errorf("authorization server metadata issuer %q does not match expected issuer %q", metadataIssuer, expectedIssuer)
	}
	return nil
}

// ValidateAuthorizationResponseIssuer validates an RFC 9207 `iss` parameter
// against expectedIssuer and requireIssuer (advertised via
// authorization_response_iss_parameter_supported).
func ValidateAuthorizationResponseIssuer(expectedIssuer string, requireIssuer bool, iss string, present bool) error {
	if present {
		if iss == "" {
			return errors.New("authorization response iss parameter must not be empty")
		}
		if expectedIssuer == "" {
			return errors.New("authorization response included iss parameter without an expected issuer")
		}
		if iss != expectedIssuer {
			return fmt.Errorf("authorization response issuer %q does not match expected issuer %q", iss, expectedIssuer)
		}
		return nil
	}
	if requireIssuer {
		return errors.New("authorization response missing required iss parameter")
	}
	return nil
}

// ValidateAuthorizationResponseIssuerFromQuery extracts `iss` from url.Values,
// rejecting duplicate `iss` parameters as malformed, and delegates to
// ValidateAuthorizationResponseIssuer.
func ValidateAuthorizationResponseIssuerFromQuery(expectedIssuer string, requireIssuer bool, query url.Values) error {
	values, present := query["iss"]
	if present && len(values) != 1 {
		return errors.New("authorization response contains multiple iss parameters")
	}
	var iss string
	if present {
		iss = values[0]
	}
	return ValidateAuthorizationResponseIssuer(expectedIssuer, requireIssuer, iss, present)
}

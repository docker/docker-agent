package dmrmodels

import (
	"fmt"
	"net/url"
	"strings"
)

// ProviderType identifies Docker Model Runner in agent configurations.
const ProviderType = "dmr"

// UnloadURL resolves an absolute or host-relative override, defaulting to
// the engine's _unload endpoint. Empty inputs disable unloading.
func UnloadURL(baseURL, unloadAPI string) (string, error) {
	if strings.HasPrefix(unloadAPI, "http://") || strings.HasPrefix(unloadAPI, "https://") {
		return unloadAPI, nil
	}
	if baseURL == "" && unloadAPI == "" {
		return "", nil
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("base_url %q is not absolute; cannot resolve unload endpoint", baseURL)
	}
	switch {
	case unloadAPI == "":
		u.Path = strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), "/v1") + "/_unload"
	case strings.HasPrefix(unloadAPI, "/"):
		u.Path = unloadAPI
	default:
		u.Path = "/" + unloadAPI
	}
	return u.String(), nil
}

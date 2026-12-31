package gateway

import (
	"slices"
	"strings"
)

// HostPathConfigKeys returns the config keys (dot-separated for nested
// objects) whose values the gateway mounts as host paths, in volume order
// and de-duplicated. serverName is the catalog key the templates are scoped
// to, e.g. "paths" for "{{markitdown.paths|volume|into}}".
//
// Only a template that opens a volume spec is a mount source; later
// templates (e.g. a "{{x.data}}:{{x.data}}" target) are ignored.
func (s Server) HostPathConfigKeys(serverName string) []string {
	var keys []string
	for _, volume := range s.Volumes {
		key, ok := sourceConfigKey(serverName, volume)
		if ok && !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	return keys
}

func sourceConfigKey(serverName, volume string) (string, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(volume), "{{")
	if !ok {
		return "", false
	}
	expr, _, ok := strings.Cut(rest, "}}")
	if !ok {
		return "", false
	}
	ref, _, _ := strings.Cut(expr, "|")
	key, ok := strings.CutPrefix(strings.TrimSpace(ref), serverName+".")
	if !ok || key == "" {
		return "", false
	}
	return key, true
}

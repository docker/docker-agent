//go:build !darwin && !linux && !windows

package desktop

import (
	"context"
	"time"
)

// secretsEngineToken never finds a token: the SDK doesn't support this platform.
func secretsEngineToken(context.Context) (string, DockerHubInfo, bool) {
	return "", DockerHubInfo{}, false
}

// awaitSecretsEngineToken never finds a token: the SDK doesn't support this platform.
func awaitSecretsEngineToken(context.Context, time.Time) (string, DockerHubInfo, bool) {
	return "", DockerHubInfo{}, false
}

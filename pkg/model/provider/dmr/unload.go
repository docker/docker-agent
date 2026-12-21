package dmr

import "github.com/docker/docker-agent/pkg/model/provider/dmr/dmrmodels"

// ProviderType identifies Docker Model Runner in agent configurations.
const ProviderType = dmrmodels.ProviderType

// UnloadURL resolves the URL of the per-model unload endpoint for a
// DMR-served model, given the resolved provider base URL and the
// per-model `unload_api` override (both as they appear on
// [hooks.ModelEndpoint]).
//
// Resolution order:
//
//  1. unloadAPI is an absolute URL — used verbatim (lets users point
//     at a different host than baseURL);
//  2. unloadAPI is set but relative — rebased onto baseURL's
//     scheme + host (the model's path is dropped);
//  3. unloadAPI is unset — the default `_unload` URL is derived from
//     baseURL by replacing its trailing `/v1` segment, mirroring the
//     `/v1` → `/_configure` convention the configure path uses.
//
// Returns ("", nil) when neither baseURL nor unloadAPI is set, so the
// caller can skip without erroring (in-process / test providers).
func UnloadURL(baseURL, unloadAPI string) (string, error) {
	return dmrmodels.UnloadURL(baseURL, unloadAPI)
}

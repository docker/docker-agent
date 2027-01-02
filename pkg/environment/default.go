package environment

import (
	"log/slog"
	"os"

	"github.com/docker/docker-agent/pkg/userconfig"
)

// Source is a labeled secret source in the default provider chain. The name
// identifies where a value comes from (e.g. "environment", "docker-desktop") so
// diagnostic commands like `docker agent doctor` can report it.
type Source struct {
	Name     string
	Provider Provider
}

// SourceOption customizes the default secret source chain.
type SourceOption func([]Source) []Source

// WithStoredChatGPTLogin swaps the chatgpt-login source for one that serves
// the stored login as saved, without refreshing an expiring token or
// rewriting the credentials file.
func WithStoredChatGPTLogin() SourceOption {
	return func(sources []Source) []Source {
		for i := range sources {
			if sources[i].Name == chatGPTLoginSourceName {
				sources[i].Provider = NewStoredChatGPTLoginProvider()
			}
		}
		return sources
	}
}

// DefaultSources returns the ordered, labeled secret sources that make up the
// default provider chain: OS env, run secrets, the docker agent env file
// (<config dir>/.env, when present), the ChatGPT login, credential helper (if
// configured), and Docker Desktop. Lookup precedence is the slice order.
func DefaultSources(opts ...SourceOption) []Source {
	var sources []Source

	sources = append(sources,
		Source{Name: "environment", Provider: NewOsEnvProvider()},
		Source{Name: "run-secrets", Provider: NewRunSecretsProvider()},
	)

	// The docker agent env file (written by `docker agent setup`) resolves
	// without any flag. A missing file is the common case and simply skipped;
	// a malformed one is reported but never blocks the chain, unlike an
	// explicit --env-from-file, so a stray edit cannot lock every command out.
	if provider, err := newConfigEnvFileProvider(); err != nil {
		slog.Warn("Ignoring unreadable docker agent env file", "path", ConfigEnvFilePath(), "error", err)
	} else if provider != nil {
		sources = append(sources, Source{Name: "config-env-file", Provider: provider})
	}

	// The ChatGPT account login (created by the `docker agent setup` sign-in)
	// serves the virtual CHATGPT_OAUTH_TOKEN variable. It sits after the
	// explicit sources so a user-supplied value always wins.
	sources = append(sources, Source{Name: chatGPTLoginSourceName, Provider: NewChatGPTLoginProvider()})

	// Add credential helper provider if configured. A broken user config is
	// only logged: the rest of the source chain must keep working.
	if cfg, err := userconfig.Load(); err != nil {
		slog.Warn("Ignoring unreadable user config for credential helper", "path", userconfig.Path(), "error", err)
	} else if cfg.CredentialHelper != nil && cfg.CredentialHelper.Command != "" {
		sources = append(sources, Source{
			Name:     "credential-helper",
			Provider: NewCredentialHelperProvider(cfg.CredentialHelper.Command, cfg.CredentialHelper.Args...),
		})
	}

	// Docker Desktop provider comes after credential helper
	sources = append(sources, Source{Name: "docker-desktop", Provider: NewDockerDesktopProvider()})

	for _, opt := range opts {
		sources = opt(sources)
	}
	return sources
}

// newConfigEnvFileProvider builds the provider for the docker agent env file.
// It returns (nil, nil) when the file does not exist and an error when the
// file exists but cannot be read or parsed.
func newConfigEnvFileProvider() (Provider, error) {
	path := ConfigEnvFilePath()
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	return NewEnvFilesProvider([]string{path})
}

// NewDefaultProvider creates a provider chain from [DefaultSources].
func NewDefaultProvider() Provider {
	return NewChain(SourceProviders(DefaultSources())...)
}

// NewChain looks providers up in order, with DOCKER_AGENT_ENV_<NAME> shadowing
// <NAME> across all of them, and resolves "op://" values through the 1Password
// CLI. The 1Password wrapper is outermost so an override can be a reference.
func NewChain(providers ...Provider) Provider {
	return NewOnePasswordProvider(NewPrefixedProvider(providers...))
}

// SourceProviders returns the providers of sources, in order.
func SourceProviders(sources []Source) []Provider {
	providers := make([]Provider, 0, len(sources))
	for _, source := range sources {
		providers = append(providers, source.Provider)
	}
	return providers
}

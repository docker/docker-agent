//go:build darwin || linux || windows

package desktop

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	secretsengine "github.com/docker/secrets-engine/client"
	"github.com/docker/secrets-engine/client/dockerhub"
	"github.com/docker/secrets-engine/client/realms"
	"github.com/docker/secrets-engine/secrets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/hubauth"
)

func TestGetTokenFromSecretsEngine(t *testing.T) {
	t.Run("the engine session is preferred to Docker Desktop's backend", func(t *testing.T) {
		fromEngine := makeToken(t, time.Now().Add(time.Hour))
		installFakeBackend(t, &fakeBackend{token: makeToken(t, time.Now().Add(time.Hour))})
		installFakeEngine(t, &fakeEngine{token: fromEngine})

		token, source := GetTokenWithSource(t.Context())
		assert.Equal(t, fromEngine, token)
		assert.Equal(t, SourceSecretsEngine, source)
	})

	t.Run("an engine token is served from memory", func(t *testing.T) {
		fromEngine := makeToken(t, time.Now().Add(time.Hour))
		installFakeBackend(t, &fakeBackend{})
		engine := &fakeEngine{token: fromEngine}
		installFakeEngine(t, engine)

		require.Equal(t, fromEngine, GetToken(t.Context()))
		lookups := engine.lookupCount()

		token, source := GetTokenWithSource(t.Context())
		assert.Equal(t, fromEngine, token)
		assert.Equal(t, SourceSecretsEngine, source)
		assert.Equal(t, lookups, engine.lookupCount(), "gateway clients call this per request")
	})

	t.Run("nobody signed in falls back, then picks up a sign-in", func(t *testing.T) {
		fromDesktop := makeToken(t, time.Now().Add(time.Hour))
		installFakeBackend(t, &fakeBackend{token: fromDesktop})
		engine := &fakeEngine{}
		installFakeEngine(t, engine)

		token, source := GetTokenWithSource(t.Context())
		assert.Equal(t, fromDesktop, token)
		assert.Equal(t, SourceDesktop, source)

		fromEngine := makeToken(t, time.Now().Add(time.Hour))
		engine.setToken(fromEngine)
		expireCache()

		token, source = GetTokenWithSource(t.Context())
		assert.Equal(t, fromEngine, token)
		assert.Equal(t, SourceSecretsEngine, source)
	})

	t.Run("a failing engine falls back to Docker Desktop", func(t *testing.T) {
		fromDesktop := makeToken(t, time.Now().Add(time.Hour))
		installFakeBackend(t, &fakeBackend{token: fromDesktop})
		installFakeEngine(t, &fakeEngine{err: secrets.ErrAccessDenied})

		token, source := GetTokenWithSource(t.Context())
		assert.Equal(t, fromDesktop, token)
		assert.Equal(t, SourceDesktop, source)
	})

	t.Run("a denied authorization falls back to Docker Desktop", func(t *testing.T) {
		fromDesktop := makeToken(t, time.Now().Add(time.Hour))
		installFakeBackend(t, &fakeBackend{token: fromDesktop})
		installFakeEngine(t, &fakeEngine{token: makeToken(t, time.Now().Add(time.Hour)), denied: true})

		token, source := GetTokenWithSource(t.Context())
		assert.Equal(t, fromDesktop, token)
		assert.Equal(t, SourceDesktop, source)
		require.ErrorIs(t, SecretsEngineError(), secrets.ErrAccessDenied)
	})

	t.Run("an expiring engine token falls back to Docker Desktop", func(t *testing.T) {
		fromDesktop := makeToken(t, time.Now().Add(time.Hour))
		installFakeBackend(t, &fakeBackend{token: fromDesktop})
		installFakeEngine(t, &fakeEngine{token: makeToken(t, time.Now().Add(10*time.Second))})

		token, source := GetTokenWithSource(t.Context())
		assert.Equal(t, fromDesktop, token)
		assert.Equal(t, SourceDesktop, source)
	})

	t.Run("an expired engine token falls through to minting", func(t *testing.T) {
		expired := makeToken(t, time.Now().Add(-time.Hour))
		minted := makeToken(t, time.Now().Add(time.Hour))
		backend := &fakeBackend{token: expired}
		installFakeBackend(t, backend)
		installFakeEngine(t, &fakeEngine{token: expired})
		mintToken = func(context.Context) (string, error) { return minted, nil }

		token, source := GetTokenWithSource(t.Context())
		assert.Equal(t, minted, token)
		assert.Equal(t, SourceMinted, source)
		assert.Equal(t, 0, backend.refreshes())
	})

	t.Run("a token that is not a JWT falls back to Docker Desktop", func(t *testing.T) {
		fromDesktop := makeToken(t, time.Now().Add(time.Hour))
		installFakeBackend(t, &fakeBackend{token: fromDesktop})
		installFakeEngine(t, &fakeEngine{token: "dckr_pat_0123456789abcdef", username: "engine-user"})

		token, source := GetTokenWithSource(t.Context())
		assert.Equal(t, fromDesktop, token)
		assert.Equal(t, SourceDesktop, source)
		require.ErrorIs(t, SecretsEngineError(), dockerhub.ErrInvalidAccessToken)
	})

	for _, tt := range []struct {
		name   string
		engine func(token string) *fakeEngine
	}{
		{name: "a session without claims", engine: func(token string) *fakeEngine {
			return &fakeEngine{token: token, noClaims: true}
		}},
		{name: "a session without an expiry", engine: func(token string) *fakeEngine {
			return &fakeEngine{token: token, noExpiry: true}
		}},
		{name: "a session the engine says is expiring", engine: func(token string) *fakeEngine {
			return &fakeEngine{token: token, expiresAt: time.Now().Add(10 * time.Second)}
		}},
	} {
		t.Run(tt.name+" falls back to Docker Desktop", func(t *testing.T) {
			fromDesktop := makeToken(t, time.Now().Add(time.Hour))
			installFakeBackend(t, &fakeBackend{token: fromDesktop})
			installFakeEngine(t, tt.engine(makeToken(t, time.Now().Add(time.Hour))))

			token, source := GetTokenWithSource(t.Context())
			assert.Equal(t, fromDesktop, token)
			assert.Equal(t, SourceDesktop, source)
		})
	}

	t.Run("a cached engine token is dropped as its session nears expiry", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fromDesktop := makeToken(t, time.Now().Add(time.Hour))
			installFakeBackend(t, &fakeBackend{token: fromDesktop})
			installFakeEngine(t, &fakeEngine{
				token:     makeToken(t, time.Now().Add(time.Hour)),
				expiresAt: time.Now().Add(40 * time.Second),
			})

			_, source := GetTokenWithSource(t.Context())
			require.Equal(t, SourceSecretsEngine, source)

			time.Sleep(15 * time.Second) //nolint:forbidigo // Fake time: the session is within the leeway, the cache is not stale yet.

			token, source := GetTokenWithSource(t.Context())
			assert.Equal(t, fromDesktop, token)
			assert.Equal(t, SourceDesktop, source)
		})
	})
}

func TestGetUserInfoFromSecretsEngine(t *testing.T) {
	desktopAccount := DockerHubInfo{Username: "desktop-user", Email: "desktop@example.com"}
	engineAccount := DockerHubInfo{Username: "engine-user", Email: "engine@example.com"}

	t.Run("names the account of the engine session", func(t *testing.T) {
		backend := &fakeBackend{token: makeIdentityToken(t, "claims-user", "claims@example.com")}
		backend.info = &desktopAccount
		installFakeBackend(t, backend)
		installFakeEngine(t, &fakeEngine{
			token:    makeIdentityToken(t, "jwt-user", "jwt@example.com"),
			username: engineAccount.Username,
			email:    engineAccount.Email,
		})

		assert.Equal(t, engineAccount, GetUserInfo(t.Context()))
	})

	t.Run("names the engine account of a cached engine token", func(t *testing.T) {
		backend := &fakeBackend{}
		backend.info = &desktopAccount
		installFakeBackend(t, backend)
		engine := &fakeEngine{
			token:    makeToken(t, time.Now().Add(time.Hour)),
			username: engineAccount.Username,
			email:    engineAccount.Email,
		}
		installFakeEngine(t, engine)

		_, source := GetTokenWithSource(t.Context())
		require.Equal(t, SourceSecretsEngine, source)
		lookups := engine.lookupCount()

		assert.Equal(t, engineAccount, GetUserInfo(t.Context()))
		assert.Equal(t, lookups, engine.lookupCount())
	})

	t.Run("reads Docker Desktop for an engine session without claims", func(t *testing.T) {
		backend := &fakeBackend{}
		backend.info = &desktopAccount
		installFakeBackend(t, backend)
		installFakeEngine(t, &fakeEngine{token: makeToken(t, time.Now().Add(time.Hour)), noClaims: true})

		assert.Equal(t, desktopAccount, GetUserInfo(t.Context()))
	})

	t.Run("reads Docker Desktop for a cached Docker Desktop token", func(t *testing.T) {
		backend := &fakeBackend{token: makeIdentityToken(t, "claims-user", "claims@example.com")}
		backend.info = &desktopAccount
		installFakeBackend(t, backend)
		engine := &fakeEngine{}
		installFakeEngine(t, engine)

		_, source := GetTokenWithSource(t.Context())
		require.Equal(t, SourceDesktop, source)
		engine.setToken(makeToken(t, time.Now().Add(time.Hour)))

		assert.Equal(t, desktopAccount, GetUserInfo(t.Context()))
	})

	t.Run("reads Docker Desktop for a token that is not a JWT", func(t *testing.T) {
		backend := &fakeBackend{}
		backend.info = &desktopAccount
		installFakeBackend(t, backend)
		installFakeEngine(t, &fakeEngine{token: "dckr_pat_0123456789abcdef", username: engineAccount.Username})

		assert.Equal(t, desktopAccount, GetUserInfo(t.Context()))
	})

	t.Run("reads Docker Desktop before a stalled engine uses up the deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			backend := &fakeBackend{token: makeToken(t, time.Now().Add(-time.Hour)), loggedIn: true}
			backend.info = &desktopAccount
			installFakeBackend(t, backend)
			installFakeEngine(t, &fakeEngine{block: true})

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			assert.Equal(t, desktopAccount, GetUserInfo(ctx))
		})
	})

	t.Run("a refused engine token is not served again", func(t *testing.T) {
		fromEngine := makeToken(t, time.Now().Add(time.Hour))
		fromDesktop := makeToken(t, time.Now().Add(time.Hour))
		installFakeBackend(t, &fakeBackend{token: fromDesktop})
		installFakeEngine(t, &fakeEngine{token: fromEngine})
		require.Equal(t, fromEngine, GetToken(t.Context()))

		InvalidateToken(fromEngine)

		token, source := GetTokenWithSource(t.Context())
		assert.Equal(t, fromDesktop, token)
		assert.Equal(t, SourceDesktop, source)
	})
}

func TestSecretsEngineCooldown(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		err  error
	}{
		{name: "engine not running", err: errors.New("secrets engine is not running at engine.sock: dial unix engine.sock: connect: no such file or directory")},
		{name: "access denied", err: secrets.ErrAccessDenied},
		{name: "lookup failed", err: errors.New("internal error")},
	} {
		t.Run(tt.name+" cools down", func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				fake := &fakeEngine{err: tt.err}
				engine := newTestEngine(t, fake)

				_, err := engine.fetch(t.Context())
				require.ErrorIs(t, err, tt.err)
				lookups := fake.lookupCount()
				require.Positive(t, lookups)

				_, err = engine.fetch(t.Context())
				require.ErrorIs(t, err, errSecretsEngineCoolingDown)
				assert.Equal(t, lookups, fake.lookupCount(), "a failing engine is left alone for a while")

				endCooldown(engine)
				_, err = engine.fetch(t.Context())
				require.ErrorIs(t, err, tt.err)
				assert.Greater(t, fake.lookupCount(), lookups, "the engine is asked again after the cooldown")
			})
		})
	}

	t.Run("nobody signed in does not cool down", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			fake := &fakeEngine{}
			engine := newTestEngine(t, fake)

			session, err := engine.fetch(t.Context())
			require.NoError(t, err)
			assert.Empty(t, session.AccessToken)
			lookups := fake.lookupCount()

			_, err = engine.fetch(t.Context())
			require.NoError(t, err)
			assert.Greater(t, fake.lookupCount(), lookups)
		})
	})

	t.Run("an engine client that can't be created fails the lookup", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			errClient := errors.New("could not create the secrets engine client")
			engine := &secretsEngine{clientErr: errClient, logger: slog.New(slog.DiscardHandler)}

			_, err := engine.fetch(t.Context())
			require.ErrorIs(t, err, errClient)
		})
	})
}

func TestSecretsEngineCallerDeadline(t *testing.T) {
	t.Parallel()

	t.Run("an unresponsive engine delays the lookup by its budget only", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			fake := &fakeEngine{block: true}
			engine := newTestEngine(t, fake)

			start := time.Now()
			_, err := engine.fetch(t.Context())
			require.Error(t, err)
			assert.Equal(t, secretsEngineBudget, time.Since(start))
			synctest.Wait()

			lookups := fake.lookupCount()
			start = time.Now()
			_, err = engine.fetch(t.Context())
			require.ErrorIs(t, err, errSecretsEngineCoolingDown)
			assert.Zero(t, time.Since(start), "an unresponsive engine is not waited on again right away")
			assert.Equal(t, lookups, fake.lookupCount())
		})
	})

	t.Run("an unresponsive engine leaves the fallbacks half the caller's time", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			engine := newTestEngine(t, &fakeEngine{block: true})

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			start := time.Now()
			_, err := engine.fetch(ctx)

			require.ErrorIs(t, err, errSecretsEngineSlow)
			assert.Equal(t, 2500*time.Millisecond, time.Since(start))
			require.NoError(t, ctx.Err(), "the caller has time left for its request")
		})
	})

	t.Run("an engine that outlives its callers still cools down", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			fake := &fakeEngine{block: true}
			engine := newTestEngine(t, fake)

			lookUp := func() time.Duration {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				start := time.Now()
				_, _ = engine.fetch(ctx)
				return time.Since(start)
			}

			lookUp()
			lookups := fake.lookupCount()
			time.Sleep(secretsEngineBudget) //nolint:forbidigo // Fake time: the abandoned lookup times out.
			synctest.Wait()

			assert.Zero(t, lookUp(), "the next caller doesn't wait for the engine")
			assert.Equal(t, lookups, fake.lookupCount())
		})
	})

	t.Run("a canceled caller doesn't cancel the lookup for the others", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			fromEngine := makeToken(t, time.Now().Add(time.Hour))
			fake := &fakeEngine{token: fromEngine, delay: time.Second}
			engine := newTestEngine(t, fake)

			canceled, cancel := context.WithCancel(t.Context())
			go func() {
				time.Sleep(100 * time.Millisecond) //nolint:forbidigo // Fake time: cancel while the lookup runs.
				cancel()
			}()
			_, err := engine.fetch(canceled)
			require.ErrorIs(t, err, context.Canceled)

			session, err := engine.fetch(t.Context())
			require.NoError(t, err)
			assert.Equal(t, fromEngine, session.AccessToken)
			assert.Equal(t, 2, fake.lookupCount(), "one profile and one session read")
		})
	})
}

func TestAuthRealms(t *testing.T) {
	t.Parallel()

	assert.Equal(t, []secrets.Pattern{realms.DockerHubAuthentication, realms.DockerHubAuthenticationMetadata}, authRealms(false))
	assert.Equal(t, []secrets.Pattern{realms.DockerHubStagingAuthentication, realms.DockerHubStagingAuthenticationMetadata}, authRealms(true))
	for _, pattern := range append(authRealms(false), authRealms(true)...) {
		for _, registry := range []secrets.Pattern{realms.DockerRegistryAuthentication, realms.DockerRegistryStagingAuthentication} {
			assert.False(t, pattern.Contains(registry), "%s must not reach registry credentials", pattern)
		}
	}
}

func TestSecretsEngineAuthorization(t *testing.T) {
	t.Parallel()

	t.Run("authorizes once, before reading sessions", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			fake := &fakeEngine{token: makeToken(t, time.Now().Add(100*time.Hour))}
			engine := newTestEngine(t, fake)

			for range 3 {
				_, err := engine.fetch(t.Context())
				require.NoError(t, err)
				time.Sleep(time.Hour) //nolint:forbidigo // Fake time: a decision without expiry still holds.
			}

			pings, authorizations := fake.calls()
			assert.Equal(t, 1, pings)
			assert.Equal(t, 1, authorizations)
			assert.False(t, fake.readBeforeAuthorize)
			assert.Equal(t, authRealms(false), fake.patterns)
		})
	})

	t.Run("authorizes again once the decision expires", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			fake := &fakeEngine{token: makeToken(t, time.Now().Add(100*time.Hour)), authExpiry: time.Now().Add(time.Minute)}
			engine := newTestEngine(t, fake)

			_, err := engine.fetch(t.Context())
			require.NoError(t, err)
			time.Sleep(30 * time.Second) //nolint:forbidigo // Fake time: the decision still holds.
			_, err = engine.fetch(t.Context())
			require.NoError(t, err)
			_, authorizations := fake.calls()
			assert.Equal(t, 1, authorizations)

			time.Sleep(31 * time.Second) //nolint:forbidigo // Fake time: the decision has expired.
			_, err = engine.fetch(t.Context())
			require.NoError(t, err)
			pings, authorizations := fake.calls()
			assert.Equal(t, 2, authorizations)
			assert.Equal(t, 2, pings)
		})
	})

	t.Run("an engine that does not answer is not asked for authorization", func(t *testing.T) {
		t.Parallel()
		for _, tt := range []struct {
			name string
			fake *fakeEngine
			is   error
		}{
			{
				name: "not running",
				fake: &fakeEngine{pingErr: sdkDialError(secretsengine.ReasonNotRunning, syscall.ENOENT)},
				is:   secretsengine.ErrSecretsEngineNotRunning,
			},
			{
				name: "no answer",
				fake: &fakeEngine{pingBlock: true},
				is:   secretsengine.ErrSecretsEngineTimeout,
			},
		} {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					engine := newTestEngine(t, tt.fake)

					start := time.Now()
					_, err := engine.fetch(t.Context())
					require.ErrorIs(t, err, tt.is)
					if tt.fake.pingBlock {
						require.ErrorIs(t, err, context.DeadlineExceeded)
						require.ErrorContains(t, err, "engine.sock")
						assert.Equal(t, secretsEnginePingBudget, time.Since(start))
						assert.LessOrEqual(t, tt.fake.pingBudget, secretsEnginePingBudget)
					}

					pings, authorizations := tt.fake.calls()
					assert.Equal(t, 1, pings)
					assert.Zero(t, authorizations)
					assert.Zero(t, tt.fake.lookupCount())

					_, err = engine.fetch(t.Context())
					require.ErrorIs(t, err, errSecretsEngineCoolingDown)
				})
			})
		}
	})

	t.Run("a refused authorization cools down and is asked again", func(t *testing.T) {
		t.Parallel()
		for _, tt := range []struct {
			name string
			fake *fakeEngine
			is   error
		}{
			{name: "denied", fake: &fakeEngine{denied: true}, is: secrets.ErrAccessDenied},
			{name: "access denied error", fake: &fakeEngine{authorizeErr: secrets.ErrAccessDenied}, is: secrets.ErrAccessDenied},
			{name: "prompt not answered", fake: &fakeEngine{authorizeBlock: true}, is: errSecretsEngineSlow},
		} {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					engine := newTestEngine(t, tt.fake)

					_, err := engine.fetch(t.Context())
					require.ErrorIs(t, err, tt.is)
					engine.wait()
					if tt.fake.authorizeBlock {
						require.ErrorIs(t, engine.lastError(), context.DeadlineExceeded)
						assert.Greater(t, tt.fake.authorizeBudget, secretsEngineBudget)
					}
					assert.Zero(t, tt.fake.lookupCount(), "the session is not read without authorization")

					_, err = engine.fetch(t.Context())
					require.ErrorIs(t, err, errSecretsEngineCoolingDown)
					pings, authorizations := tt.fake.calls()
					assert.Equal(t, 1, pings)
					assert.Equal(t, 1, authorizations)

					endCooldown(engine)
					_, _ = engine.fetch(t.Context())
					engine.wait()
					pings, authorizations = tt.fake.calls()
					assert.Equal(t, 2, pings)
					assert.Equal(t, 2, authorizations, "a refusal is not remembered")
				})
			})
		}
	})

	t.Run("callers do not wait for a pending prompt", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			fake := &fakeEngine{token: makeToken(t, time.Now().Add(100*time.Hour)), authorizeDelay: 30 * time.Second}
			engine := newTestEngine(t, fake)

			start := time.Now()
			_, err := engine.fetch(t.Context())
			require.ErrorIs(t, err, errSecretsEngineSlow)
			assert.Equal(t, secretsEngineBudget, time.Since(start))

			start = time.Now()
			_, err = engine.fetch(t.Context())
			require.ErrorIs(t, err, errSecretsEngineSlow)
			assert.Zero(t, time.Since(start))
			require.ErrorIs(t, engine.lastError(), errSecretsEngineSlow)
			_, authorizations := fake.calls()
			assert.Equal(t, 1, authorizations, "one prompt at a time")

			engine.wait()
			require.NoError(t, engine.lastError())

			start = time.Now()
			session, err := engine.fetch(t.Context())
			require.NoError(t, err)
			assert.NotEmpty(t, session.AccessToken)
			assert.Zero(t, time.Since(start))
			_, authorizations = fake.calls()
			assert.Equal(t, 1, authorizations, "the answer to the prompt is remembered")
		})
	})
}

func TestGetTokenAwaitsPendingAuthorization(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fromEngine := makeToken(t, time.Now().Add(time.Hour))
		installFakeBackend(t, &fakeBackend{})
		fake := &fakeEngine{token: fromEngine, authorizeDelay: 20 * time.Second}
		installFakeEngine(t, fake)

		start := time.Now()
		token, source := GetTokenWithSource(t.Context())
		assert.Equal(t, fromEngine, token)
		assert.Equal(t, SourceSecretsEngine, source)
		assert.Equal(t, 2, fake.lookupCount(), "the awaited lookup is used, not read again")
		assert.Equal(t, 20*time.Second, time.Since(start), "the approval arrives after the five second fast path")
	})

	t.Run("a prompt answered while the fallbacks run is used", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fromEngine := makeToken(t, time.Now().Add(time.Hour))
			installFakeBackend(t, &fakeBackend{})
			mintToken = func(context.Context) (string, error) {
				time.Sleep(10 * time.Second) //nolint:forbidigo // Fake time: the fallbacks outlast the prompt.
				return "", errors.New("no stored credentials")
			}
			fake := &fakeEngine{token: fromEngine, authorizeDelay: 7 * time.Second}
			installFakeEngine(t, fake)

			start := time.Now()
			token, source := GetTokenWithSource(t.Context())
			assert.Equal(t, fromEngine, token)
			assert.Equal(t, SourceSecretsEngine, source)
			assert.Equal(t, secretsEngineBudget+10*time.Second, time.Since(start))
			assert.Equal(t, 2, fake.lookupCount(), "the finished lookup is used, not read again")
		})
	})

	t.Run("a later failing lookup does not hide a session found since the call started", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fromEngine := makeToken(t, time.Now().Add(time.Hour))
			fake := &fakeEngine{token: fromEngine}
			engine := newTestEngine(t, fake)
			since := time.Now()

			time.Sleep(time.Second) //nolint:forbidigo // Fake time.
			_, err := engine.fetch(t.Context())
			require.NoError(t, err)
			engine.wait()

			fake.setErr(secrets.ErrAccessDenied)
			endCooldown(engine)
			time.Sleep(time.Second) //nolint:forbidigo // Fake time.
			_, err = engine.fetch(t.Context())
			require.ErrorIs(t, err, secrets.ErrAccessDenied)
			engine.wait()

			session, ok, err := engine.awaitPending(t.Context(), since)
			require.NoError(t, err)
			assert.True(t, ok)
			assert.Equal(t, fromEngine, session.AccessToken)
		})
	})

	t.Run("a sign-out seen by a later lookup is not hidden by an older session", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fake := &fakeEngine{token: makeToken(t, time.Now().Add(time.Hour))}
			engine := newTestEngine(t, fake)
			since := time.Now()

			time.Sleep(time.Second) //nolint:forbidigo // Fake time.
			_, err := engine.fetch(t.Context())
			require.NoError(t, err)
			engine.wait()

			fake.setToken("")
			time.Sleep(time.Second) //nolint:forbidigo // Fake time.
			_, err = engine.fetch(t.Context())
			require.NoError(t, err)
			engine.wait()

			session, ok, err := engine.awaitPending(t.Context(), since)
			require.NoError(t, err)
			assert.True(t, ok)
			assert.Empty(t, session.AccessToken)
		})
	})

	t.Run("an unusable session found since the call started does not stop the wait for a pending lookup", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fake := &fakeEngine{token: makeToken(t, time.Now().Add(-time.Hour))}
			engine := newTestEngine(t, fake)
			since := time.Now()

			time.Sleep(time.Second) //nolint:forbidigo // Fake time.
			_, err := engine.fetch(t.Context())
			require.NoError(t, err)
			engine.wait()

			fromEngine := makeToken(t, time.Now().Add(time.Hour))
			fake.setToken(fromEngine)
			fake.setDelay(2 * time.Second)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			_, err = engine.fetch(ctx)
			require.ErrorIs(t, err, errSecretsEngineSlow)

			session, ok, err := engine.awaitPending(t.Context(), since)
			require.NoError(t, err)
			assert.True(t, ok)
			assert.Equal(t, fromEngine, session.AccessToken)
		})
	})

	t.Run("a lookup that ended before the call is not reused", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fake := &fakeEngine{token: makeToken(t, time.Now().Add(time.Hour))}
			engine := newTestEngine(t, fake)
			_, err := engine.fetch(t.Context())
			require.NoError(t, err)
			engine.wait()

			time.Sleep(time.Second) //nolint:forbidigo // Fake time.
			_, ok, _ := engine.awaitPending(t.Context(), time.Now())
			assert.False(t, ok)
		})
	})

	t.Run("a fallback token is not delayed by a pending prompt", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fromDesktop := makeToken(t, time.Now().Add(time.Hour))
			installFakeBackend(t, &fakeBackend{token: fromDesktop})
			installFakeEngine(t, &fakeEngine{token: makeToken(t, time.Now().Add(time.Hour)), authorizeDelay: 20 * time.Second})

			start := time.Now()
			token, source := GetTokenWithSource(t.Context())
			assert.Equal(t, fromDesktop, token)
			assert.Equal(t, SourceDesktop, source)
			assert.Equal(t, secretsEngineBudget, time.Since(start))
		})
	})

	t.Run("a denied prompt ends the wait without a token", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			installFakeBackend(t, &fakeBackend{})
			installFakeEngine(t, &fakeEngine{token: makeToken(t, time.Now().Add(time.Hour)), authorizeDelay: 20 * time.Second, denied: true})

			token, source := GetTokenWithSource(t.Context())
			assert.Empty(t, token)
			assert.Equal(t, SourceNone, source)
		})
	})

	t.Run("the caller's own deadline bounds the wait", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			installFakeBackend(t, &fakeBackend{})
			installFakeEngine(t, &fakeEngine{token: makeToken(t, time.Now().Add(time.Hour)), authorizeDelay: 50 * time.Second})

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			start := time.Now()
			token, source := GetTokenWithSource(ctx)
			assert.Empty(t, token)
			assert.Equal(t, SourceNone, source)
			assert.Equal(t, 10*time.Second, time.Since(start))
		})
	})
}

func TestSecretsEngineConcurrentLookups(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fromEngine := makeToken(t, time.Now().Add(time.Hour))
		fake := &fakeEngine{token: fromEngine, delay: time.Second}
		engine := newTestEngine(t, fake)

		sessions := make([]dockerhub.UserSession, 32)
		errs := make([]error, 32)
		var wg sync.WaitGroup
		for i := range sessions {
			wg.Go(func() {
				sessions[i], errs[i] = engine.fetch(t.Context())
			})
		}
		wg.Wait()

		require.NoError(t, errors.Join(errs...))
		for _, session := range sessions {
			assert.Equal(t, fromEngine, session.AccessToken)
		}

		assert.Equal(t, 2, fake.lookupCount(), "concurrent callers share one lookup")
	})
}

func TestSecretsEngineLastError(t *testing.T) {
	t.Parallel()

	t.Run("a failed lookup is recorded until the engine answers", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			fake := &fakeEngine{err: secrets.ErrAccessDenied}
			engine := newTestEngine(t, fake)
			require.NoError(t, engine.lastError())

			_, _ = engine.fetch(t.Context())
			require.ErrorIs(t, engine.lastError(), secrets.ErrAccessDenied)

			fake.setErr(nil)
			endCooldown(engine)
			_, _ = engine.fetch(t.Context())
			require.NoError(t, engine.lastError())
		})
	})

	t.Run("a slow lookup is reported without waiting for it", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			engine := newTestEngine(t, &fakeEngine{block: true})

			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			_, err := engine.fetch(ctx)
			require.ErrorIs(t, err, errSecretsEngineSlow)

			start := time.Now()
			require.ErrorIs(t, engine.lastError(), errSecretsEngineSlow)
			assert.Zero(t, time.Since(start))
			require.NoError(t, ctx.Err())

			engine.wait()
			require.ErrorIs(t, engine.lastError(), context.DeadlineExceeded)
		})
	})
}

func TestSecretsEngineDiagnosticsPreserveLegacyAccount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := DockerHubInfo{Username: "legacy-user", Email: "legacy@example.com"}
		fromDesktop := makeToken(t, time.Now().Add(time.Hour))
		installFakeBackend(t, &fakeBackend{token: fromDesktop, info: &account})
		installFakeEngine(t, &fakeEngine{block: true})

		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		start := time.Now()

		token, source := GetTokenWithSource(ctx)
		require.Equal(t, fromDesktop, token)
		require.Equal(t, SourceDesktop, source)
		require.Equal(t, time.Second, time.Since(start))

		require.ErrorIs(t, SecretsEngineError(), errSecretsEngineSlow)
		require.NoError(t, ctx.Err())
		assert.Equal(t, account, GetUserInfo(ctx))
		assert.Equal(t, time.Second, time.Since(start))
	})
}

func newTestEngine(t *testing.T, fake *fakeEngine) *secretsEngine {
	t.Helper()

	engine := &secretsEngine{
		client:       dockerhub.New(fake),
		engine:       fake,
		socketPath:   "engine.sock",
		authPatterns: authRealms(false),
		logger:       slog.New(slog.DiscardHandler),
	}
	t.Cleanup(engine.wait)
	return engine
}

func installNoSecretsEngine(t *testing.T) {
	t.Helper()
	installFakeEngine(t, &fakeEngine{})
}

func installFakeEngine(t *testing.T, fake *fakeEngine) {
	t.Helper()

	engine := newTestEngine(t, fake)
	old := defaultSecretsEngine
	defaultSecretsEngine = func() *secretsEngine { return engine }
	t.Cleanup(func() { defaultSecretsEngine = old })
}

func endCooldown(engine *secretsEngine) {
	engine.mu.Lock()
	defer engine.mu.Unlock()
	engine.nextAttempt = time.Time{}
}

type fakeEngine struct {
	mu        sync.Mutex
	token     string
	username  string
	email     string
	expiresAt time.Time
	noClaims  bool
	noExpiry  bool
	err       error
	block     bool
	delay     time.Duration
	lookups   int

	pingErr        error
	pingBlock      bool
	denied         bool
	authorizeErr   error
	authorizeBlock bool
	authorizeDelay time.Duration
	authExpiry     time.Time

	pings               int
	authorizations      int
	pingBudget          time.Duration
	authorizeBudget     time.Duration
	patterns            []secrets.Pattern
	readBeforeAuthorize bool
}

func budget(ctx context.Context) time.Duration {
	deadline, ok := ctx.Deadline()
	if !ok {
		return 0
	}
	return time.Until(deadline)
}

func (e *fakeEngine) calls() (pings, authorizations int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.pings, e.authorizations
}

func (e *fakeEngine) Version(ctx context.Context) (secretsengine.DaemonVersion, error) {
	e.mu.Lock()
	e.pings++
	e.pingBudget = budget(ctx)
	err, block := e.pingErr, e.pingBlock
	e.mu.Unlock()

	if block {
		<-ctx.Done()
		return secretsengine.DaemonVersion{}, ctx.Err()
	}
	return secretsengine.DaemonVersion{}, err
}

func (e *fakeEngine) Authorize(ctx context.Context, patterns ...secrets.Pattern) (secretsengine.AuthorizeResponse, error) {
	e.mu.Lock()
	e.authorizations++
	e.authorizeBudget = budget(ctx)
	e.patterns = append(e.patterns, patterns...)
	err, block, delay, denied, expiry := e.authorizeErr, e.authorizeBlock, e.authorizeDelay, e.denied, e.authExpiry
	e.mu.Unlock()

	if block {
		<-ctx.Done()
		return secretsengine.AuthorizeResponse{}, ctx.Err()
	}
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return secretsengine.AuthorizeResponse{}, ctx.Err()
		}
	}
	if err != nil {
		return secretsengine.AuthorizeResponse{}, err
	}
	return secretsengine.AuthorizeResponse{Allow: !denied, Expiry: expiry}, nil
}

// claims are what the engine stores alongside the token: its account, and the token's expiry unless overridden.
func (e *fakeEngine) claims(token string) dockerhub.Claims {
	if e.noClaims {
		return dockerhub.Claims{}
	}
	claims := dockerhub.Claims{Username: cmp.Or(e.username, "testuser"), Email: e.email}
	if e.noExpiry {
		return claims
	}
	exp := e.expiresAt
	if exp.IsZero() {
		exp, _ = hubauth.Expiry(token)
	}
	if !exp.IsZero() {
		claims.ExpiresAt = &dockerhub.NumericDate{Time: exp}
	}
	return claims
}

func (e *fakeEngine) setToken(token string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.token = token
}

func (e *fakeEngine) setDelay(delay time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.delay = delay
}

func (e *fakeEngine) setErr(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.err = err
}

func (e *fakeEngine) lookupCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lookups
}

func (e *fakeEngine) GetSecrets(ctx context.Context, pattern secrets.Pattern) ([]secrets.Envelope, error) {
	e.mu.Lock()
	e.lookups++
	if e.authorizations == 0 {
		e.readBeforeAuthorize = true
	}
	token, err, block, delay := e.token, e.err, e.block, e.delay
	claims := e.claims(token)
	e.mu.Unlock()

	if block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, err
	}
	if token == "" {
		return nil, secrets.ErrNotFound
	}

	var value any
	switch pattern.String() {
	case "docker/auth/metadata/hub/default":
		value = dockerhub.Profile{UserID: "docker/auth/hub/testuser", Username: "testuser"}
	case "docker/auth/hub/testuser":
		value = dockerhub.UserSession{AccessToken: token, Claims: claims}
	default:
		return nil, secrets.ErrNotFound
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return []secrets.Envelope{{ID: secrets.MustParseID(pattern.String()), Value: data}}, nil
}

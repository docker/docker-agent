# Offline ACP v1 Compatibility Check (`acp-tck`)

Opt-in offline compatibility check that drives the built `docker-agent serve acp`
stdio command with the experimental upstream
[ACP Test Compatibility Kit (`acp-tck`)](https://github.com/agentclientprotocol/acp-tck/tree/v0.6.0)
pinned to:

- Tag: `v0.6.0`
- Commit: `9ac481c8f418471fe53cc3305990cba219f8345c`

This check is intentionally **opt-in**: it is not part of `task test`, `task lint`,
or CI workflows, and it does not modify `go.mod`.

## 1. One-Time Setup (Requires Network Access)

`acp-tck` v0.6.0 is a Python >= 3.14 package and is not vendored in this repository.
Run the one-time setup task while online to download Go modules, build both
`./bin/docker-agent` and the precompiled runner `.cache/bin/acptck`, and install
the pinned `acp-tck` snapshot into `.cache/acp-tck-venv` (all under gitignored
`bin/` and `.cache/`):

```sh
task install-acp-tck
```

Alternatively, install `acp-tck` with `uv` and build the binaries yourself:

```sh
uv tool install git+https://github.com/agentclientprotocol/acp-tck.git@9ac481c8f418471fe53cc3305990cba219f8345c
go mod download
task build
go build -o .cache/bin/acptck ./scripts/acptck
```

The offline runner looks for `acp-tck` in this order:
`--tck-bin`, `ACP_TCK_BIN`, `.cache/acp-tck-venv/bin/acp-tck` (or `Scripts/acp-tck.exe` on Windows), then `PATH`.
It never accesses the network.

## 2. Offline Execution

Once setup has run, execute the full ACP v1 suite completely offline (no Go
toolchain, Go proxy, or network access — invokes the prebuilt `.cache/bin/acptck`
directly against `./bin/docker-agent`):

```sh
task check-acp-tck
```

To test a different prebuilt binary (for example, a release artifact), pass
`--binary`:

```sh
./.cache/bin/acptck --binary /path/to/docker-agent
```

Write a machine-readable JSON report:

```sh
task check-acp-tck -- --report-json .cache/acp-tck-report.json
```

Run a focused subset with pytest `-k` (faster for local iteration):

```sh
task check-acp-tck -- -k "test_initialize or test_session or test_prompt or test_cancel"
```

> **Note on `-k` filtering:** `acp-tck` treats unmatched `MANDATORY` requirements as
> `NOT_TESTED` and reports `VERDICT: NOT CONFORMANT` when any `MANDATORY` requirement
> is `NOT_TESTED`. Omit `-k` for a full baseline run.

Useful flags (pass after `--` to `task check-acp-tck`):

- `--binary <path>`: path to `docker-agent` (default `./bin/docker-agent`)
- `--tck-bin <path>`: explicit path to `acp-tck`
- `--report-json <path>`: write `acp-tck` JSON report
- `-k <expr>`: optional pytest filter expression
- `-v`: verbose `acp-tck` output
- `--allow-logout`: opt into `acp-tck`'s `auth/logout` test
- `--keep-temp`: preserve the temporary fixture directory after exit
- `--timeout`, `--startup-timeout`, `--test-timeout`, `--overall-timeout`: bound RPC, startup, per-test, and total wall-clock waits

## 3. Offline Isolation and Fixture Behavior

Each run creates a fresh temporary root containing isolated `home/`, `config/`,
`data/`, `cache/`, `workspace/`, `tmp/` (bound to `TMPDIR`, `TEMP`, and `TMP` so
pytest temp dirs are also removed on timeout), `session.db`, and a minimal
`agent.yaml` with no tools or MCP servers. On exit, interrupt, or `SIGTERM`, the
runner shuts down the loopback server, terminates subprocesses within bounded
timeouts, and removes the temporary directory unless `--keep-temp` is set.

The runner strips proxy variables (`HTTP_PROXY`, `HTTPS_PROXY`, `ALL_PROXY`,
`NO_PROXY`), `PYTEST_ADDOPTS`, live provider/cloud/GitHub credentials
(`OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, `AWS_*`, `GITHUB_TOKEN`, `GH_TOKEN`,
etc.), models-gateway variables, self-update markers, and OTLP endpoints, and
sets `DOCKER_AGENT_AUTO_UPDATE=false`, `TELEMETRY_ENABLED=false`, and
`NO_PROXY=127.0.0.1,localhost`.

Because `acp-tck` launches the agent in a separate session (`start_new_session=True`),
on Unix the runner wraps the agent binary in a lightweight `exec` shim that acquires
a kernel-held `flock` lease per spawned agent before `exec`'ing `docker-agent` in
place. On timeout, interrupt, or exit, cleanup signals the `acp-tck` process group
and only those tracked agent process groups whose `flock` lease is still actively
held (`SIGTERM` followed by bounded `SIGKILL` escalation), so exited agents' stale
records never signal recycled PIDs. On Windows, cancellation uses best-effort
`taskkill /T /F` on the `acp-tck` PID (unverified at runtime on Windows and not a
guarantee against already-orphaned descendants).

Model traffic is served exclusively by an in-process loopback OpenAI-compatible
stub (`127.0.0.1:0`):

- `GET /v1/models`: returns the fixture model `acp-tck-model`.
- `POST /v1/chat/completions` (streaming and non-streaming): returns deterministic
  short replies.
- Cancellable turns: when the **last user message** contains `ACP_TCK_CANCEL_TURN`
  (passed via `--cancel-prompt`), the stub immediately flushes one SSE content chunk
  and holds the stream open until the client cancels the request or the bounded
  hold timer expires. Inspecting only the last user message ensures subsequent turns
  in the same session complete normally.

## 4. Interpreting Results for This Experimental Snapshot

`acp-tck` v0.6.0 is an experimental upstream suite. Treat results as a reproducible
behavioral baseline rather than a certification claim.

### Requirement Tiers and Verdict

- **`MANDATORY`**: core protocol requirements. Any `FAIL` or `NOT_TESTED` produces
  `VERDICT: NOT CONFORMANT`.
- **`CAPABILITY`**: requirements gated on capabilities advertised in `initialize`.
  Any `FAIL` on an advertised capability produces `VERDICT: NOT CONFORMANT`;
  unadvertised capabilities report `SKIPPED`.
- **`ADVISORY`**: `SHOULD`-level recommendations. A `FAIL` is reported in the pytest
  summary and JSON report without flipping `VERDICT` to `NOT CONFORMANT`.
- **`INFORMATIONAL`**: diagnostic probes (stderr cleanliness, post-error connection
  usability, shutdown behavior).

### Statuses

- **`PASS`**: observed behavior matched the pinned `acp-tck` v0.6.0 check.
- **`FAIL`**: behavioral mismatch against the pinned `acp-tck` v0.6.0 expectation.
  Investigate in `pkg/acp` or the upstream TCK snapshot; do not mask failures.
- **`SKIPPED`**: either:
  1. **Unadvertised optional capability**: features `docker-agent serve acp` does
     not advertise in `agentCapabilities` (e.g. `sessionCapabilities.archive`,
     `fork`, `options`, `title`, `systemPrompt`, `status`, `quota`, `rewind`,
     `auth.status`).
  2. **Not exercised by this minimal offline fixture**: behaviors that require
     extra fixture setup or opt-in flags, such as tool-call permission prompts
     (`session/request_permission`), multi-agent/subagent delegation, interactive
     `authenticate` (`--tck-auth-method`), `auth/logout` (`--allow-logout`),
     live prompt suggestions, cursor anchors on replay, or W3C traceparent `_meta`.
- **`NOT_TESTED`**: tests for that requirement did not run (typically because `-k`
  filtered them out).

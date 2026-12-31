# Project Agent Guidelines

This document provides guidance for AI agents and contributors working on the
docker-agent codebase.

## Code Quality Standards

- Write clean, self-documenting code with minimal comments
- Follow existing code style and patterns in the project
- Implement proper error handling and validation
- Consider edge cases and failure scenarios
- Ensure code is maintainable and extensible

### Code Comments Philosophy

Comments are only added when the code's purpose or logic is not immediately
evident. Never write comments that merely restate what the code does (e.g.
`// increment counter` above `counter++`). Comments should explain **why**
something is done a certain way, document non-obvious edge cases, or clarify
complex algorithms that cannot be simplified further.

Keep comments short and to the point:

- Prefer a single concise line over a multi-line block
- Cut filler words, restated context, and obvious explanations
- Write terse notes, not prose — assume an experienced reader
- If a comment needs a paragraph, the code probably needs refactoring instead

## Working Approach

- Use tools to gather information rather than relying on assumptions
- Examine existing code before making changes
- Grep for existing plumbing before adding a mechanism, and before calling
  something unavailable
- Validate all changes before considering tasks complete
- Ask clarifying questions only when truly necessary
- When possible, call independent tools concurrently — it's faster

### Model Providers

When adding or changing a model provider, follow the [provider implementation checklist](docs/community/contributing/index.md#implementation-checklist).

### Client and Session Lifetimes

- Provider clients are built per team load: once per session in `serve api`,
  once at startup in `serve a2a` and `serve mcp`
- Anything that must vary per conversation belongs in a request middleware,
  not in client construction
- The session ID is on the request context via
  `httpclient.SessionIDFromContext`; `chatgptAuthMiddleware` shows the shape

## Validation Requirements

Before marking work as complete:

- [ ] Code builds successfully (`task build`)
- [ ] All tests pass (`task test`)
- [ ] Linter shows no new issues (`task lint`)
- [ ] Changes meet acceptance criteria
- [ ] Code follows project patterns and conventions
- [ ] Proper error handling is implemented
- [ ] Edge cases are considered

# Development Commands

Canonical setup, commands and style guide:
[the contributing guide](docs/community/contributing/index.md). The list below
is a quick reference.

## Build and Development

- `task build` — Build the application binary (outputs to `./bin/docker-agent`)
- `task build-debug` — Build the application binary with DWARF debug symbols
- `task quick` — Run lint and tests on changed Go packages only (fast local loop)
- `task test` — Run Go tests (clears API keys and proxies for determinism)
- `task lint` — Run golangci-lint (uses `.golangci.yml` configuration)
- `task format` — Format code using golangci-lint fmt
- `task dev` — Run lint, test, and build sequentially
- `task generate-ts` — Regenerate `sdk/typescript` after changing types the API
  serves (`pkg/api`, sessions, config, runtime events) or builtin tools;
  `task check-ts` is the CI check

## Docker and Cross-Platform Builds

- `task build-local` — Build binary for local platform using Docker Buildx
- `task cross` — Build binaries for multiple platforms (linux/amd64, linux/arm64, darwin/amd64, darwin/arm64, windows/amd64, windows/arm64)
- `task build-image` — Build Docker image tagged as `docker/docker-agent`
- `task push-image` — Build and push multi-platform Docker image to registry

## Running docker-agent

- `./bin/docker-agent run <config.yaml>` — Run agent with configuration (launches TUI by default)
- `./bin/docker-agent run <config.yaml> -a <agent_name>` — Run specific agent from multi-agent config
- `./bin/docker-agent run myorg/agent:tag` — Run agent directly from OCI registry
- `./bin/docker-agent run --exec <config.yaml>` — Execute agent without TUI (non-interactive)
- `./bin/docker-agent new` — Generate new agent configuration interactively
- `./bin/docker-agent new --model openai/gpt-5` — Generate with specific model
- `./bin/docker-agent share push ./agent.yaml namespace/repo` — Push agent to OCI registry
- `./bin/docker-agent share pull namespace/repo` — Pull agent from OCI registry
- `./bin/docker agent serve mcp ./agent.yaml` — Expose agents as MCP tools
- `./bin/docker agent serve a2a <config.yaml>` — Start agent as A2A server
- `./bin/docker agent serve api` — Start docker-agent API server

## Debug and Development Flags

- `--debug` or `-d` — Enable debug logging (logs to `cagent.debug.log` in the data directory)
- `--log-file <path>` — Specify custom debug log location
- `--otel` or `-o` — Enable OpenTelemetry tracing
- Example: `./bin/docker-agent run config.yaml --debug --log-file ./debug.log`

# Testing

- Tests are located alongside source files (`*_test.go`)
- Run `task test` to execute the full test suite
- E2E tests live in the `e2e/` directory
- Test fixtures and data live in `testdata/` subdirectories
- Use `github.com/stretchr/testify/assert` and `require` for assertions
- Cover edge cases and error conditions
- Mock external dependencies for unit tests

# Agent Config YAML

- Agent config files follow a strict schema: `./agent-schema.json`
- The schema is **versioned**
- `./pkg/config/v0`, `./pkg/config/v1`, ... packages handle older versions of the config
- `./pkg/config/latest` package handles the current, work-in-progress config format
- `./pkg/config/legacy/register.go` opts into historical parsers and the final migration bridge; when freezing a new version, update both. The core/latest packages must not import historical schemas.
- When adding new features to the config, **only add them to the latest config**
- Older config types are **frozen** — do not modify them
- When adding new features to the config:
  - Update `./agent-schema.json` accordingly
  - Create an example YAML that demonstrates the new feature

# Git Practices

All contributions require a cryptographic commit signature and a Developer
Certificate of Origin (DCO) sign-off. Use `git commit -S -s`: `-S` signs the
commit with a GPG or SSH key; `-s` adds the `Signed-off-by` trailer for the DCO.

- Write clear, descriptive commit messages
- Prefer [Conventional Commits](https://www.conventionalcommits.org/) format, e.g. `feat:`, `fix:`, `docs:`, `chore:`, `refactor:`, `test:`
- Make commits logical and atomic
- Group related changes together; avoid mixing unrelated changes
- Keep branches focused on single features or fixes
- Ensure your branch is up-to-date before submitting
- Sign and sign off every commit (`git commit -S -s`)

# GitHub Actions

- `ci / gate` is the single required status check on `main`. It needs every
  blocking job; to make a new job blocking, add it to `gate.needs` in
  `.github/workflows/ci.yml` — the ruleset does not change. Docs-only PRs
  (only `docs/**` changed) skip the Go jobs, and so does a `main` push whose
  SHA already passed a merge-queue run; `gate` treats skipped as passed
- The `commits` job blocks PRs containing a commit without a verified signature or
  a DCO sign-off; merge commits and bots need no sign-off. The rules live in
  `scripts/ci-check-commits.sh`
- `report-main-failures` runs after the test jobs on failed pushes to the
  canonical repository's `main` branch. It files deduplicated Bug issues using
  the required `flaky-test` label and throttles repeat run-link comments to
  once per 24 hours. The job is diagnostic and intentionally excluded from
  `gate.needs`
- Every job sets `timeout-minutes`; every checkout sets
  `persist-credentials: false`. zizmor (`.github/zizmor.yml`) and Dependabot
  (`.github/dependabot.yml`, GitHub Actions only) keep both honest
- Pin every third-party action by 40-character SHA with a `# vX.Y.Z` comment,
  and only to versions listed in the org allow list
  (`docker/infra-github-allow-list`, `terraform/docker/main.tf`); `actions/*`,
  `github/*` and `docker/*` are allowed at any version
- Every PR-triggered workflow declares a `concurrency` group. Runs on `main`
  and on tags are never queued or cancelled: their group includes
  `github.run_id`
- Shared setup lives in `.github/actions/`, referenced as `$/.github/actions/<name>`
  (no checkout needed): `setup-go` (Go, Task, per-job
  cache), `setup-hugo`, `setup-buildx` (Hub OIDC login and builder). Pin tool
  versions there, not in workflows
- `scripts/workflow-lint.sh` enforces the above and runs in the `lint` job
- The `image` job pushes to the internal `:ci-staging` tag before `gate` finishes.
  `publish` then moves `:edge` (`main`) or the version tag and `:latest` (`v*`
  tags) to the digests of the same run, never to what `:ci-staging` points at.
  See `scripts/ci-image-mode.sh` and `scripts/ci-publish-images.sh`
- A job that needs `gate` must use `!cancelled()` with explicit
  `needs.<job>.result` checks: the implicit `success()` is false when the tests
  are skipped

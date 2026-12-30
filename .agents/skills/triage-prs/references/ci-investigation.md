# CI Gate Investigation Reference

Load this reference when an in-scope PR has a non-passing or active `ci / gate`
status. The repository's single required status check is `ci / gate` (job `gate` in
`.github/workflows/ci.yml`), which aggregates the selected run's `gate.needs`
dependencies. Use the selected run's `gate.needs` — from `gate`'s `Check results`
recorded output and/or `.github/workflows/ci.yml` at the evaluated commit — as the
authoritative dependency set rather than a hardcoded list (examples include `changes`,
`commits`, `lint`, `lint-cops`, `test-linux`, `test-windows`, `cross-compile`,
`typescript`, `licenses`, and `image`).

## 1. Match PR-associated `pull_request` workflow runs

1. **Require live PR ref metadata:** live `PR.headRefOid`, `PR.headRefName`,
   `PR.headRepository` (ID and normalized `owner/name`), and `PR.baseRefName` must all
   be present; otherwise **abstain** on Rule 6.
2. **Paginate `pull_request` runs for `ci.yml` and `PR.headRefOid`:** query
   `GET /repos/docker/docker-agent/actions/workflows/ci.yml/runs?event=pull_request&head_sha={headRefOid}&per_page=100`
   across all pages (ignoring older commits). **Never** select or fall back to `push`,
   `workflow_dispatch`, `merge_group`, or other non-`pull_request` runs. Abstain if run
   pagination fails or is incomplete.
3. **Verify head repo, head ref, and PR association on every candidate run:**
   - **Head repository & ref:** require `run.head_sha == PR.headRefOid`, non-null
     `run.head_repository` matching live `PR.headRepository` (ID when available and
     normalized `owner/name`), and `run.head_branch == PR.headRefName`. Exclude
     mismatches; missing/`null` `head_repository` or `head_branch` is **unverifiable**.
   - **Non-empty `run.pull_requests`** (same-repo PRs): require an entry matching
     `PR.number`, `head.sha == PR.headRefOid`, `head.ref == PR.headRefName`,
     `head.repo` matching `PR.headRepository`, and `base.ref == PR.baseRefName`;
     otherwise **exclude** the run.
   - **Empty `run.pull_requests` (`[]`):** GitHub omits `pull_requests` for **fork
     PRs** (`headRepository != docker/docker-agent`). For a same-repo PR, empty
     `pull_requests` is **unverifiable**. For a fork PR, paginate
     `GET /repos/docker/docker-agent/pulls?state=all&head={head_owner}:{head_branch}&per_page=100`
     (filtered to exact `PR.headRepository` and `PR.headRefName`) and check this PR's
     complete paginated timeline for `BaseRefChangedEvent`:
     - Accept **only** if `PR.number` is the **sole PR** (open or closed) for
       `(PR.headRepository, PR.headRefName)` and either no `BaseRefChangedEvent`
       exists or every `BaseRefChangedEvent` strictly precedes `run.created_at`.
     - Exclude pre-retarget runs (`BaseRefChangedEvent` at or after `run.created_at`);
       treat lookup failures, multiple PRs, or ambiguous ordering as **unverifiable**.
   - **Fail closed:** if **any** candidate `pull_request` run on `headRefOid` matching
     `(PR.headRepository, PR.headRefName)` (or lacking `head_repository`/`head_branch`)
     has **unverifiable** association, **abstain** on Rule 6 and note it in the report
     so a passing unrelated run never hides this PR's failed gate.
4. **Wait for active reruns & pick the latest completed attempt:**
   - Pick the latest positively verified `pull_request` run (highest `created_at` /
     `id`) and its latest `run_attempt`.
   - If any verified run, attempt, or job for `headRefOid` is `queued`, `in_progress`,
     `waiting`, `pending`, or `requested`, do **not** comment on an earlier failed
     attempt. Process non-waiting PRs first, then poll (e.g., every 30–60s up to a
     bounded budget such as 10 minutes or a caller-specified cap). Re-read live PR
     fields and re-run steps 1–3 when done; if still active when the budget expires,
     defer Rule 6 and report it.
   - If `gate` passed (`success`), take no Rule 6 action. If `gate` concluded
     `cancelled`, the run is `action_required` (fork PR awaiting maintainer approval),
     or `gate` is missing/`neutral`/`stale`, do not comment on the PR — report only.
   - Proceed when the latest verified attempt completed and `gate` concluded
     `failure`, `timed_out`, or `startup_failure`.

## 2. Reconstruct effective `gate.needs` jobs across `1..run_attempt`

After GitHub's **"Re-run failed jobs"** (or single-job reruns),
`GET /repos/docker/docker-agent/actions/runs/{run_id}/attempts/{run_attempt}/jobs?per_page=100`
omits `success`/`skipped` dependencies inherited from earlier attempts:

1. **Fetch complete job history through `run_attempt`:**
   - If `run_attempt == 1`, paginate
     `/actions/runs/{run_id}/attempts/1/jobs?per_page=100`.
   - If `run_attempt > 1`, paginate `/actions/runs/{run_id}/jobs?filter=all&per_page=100`
     (retaining `1 <= job.run_attempt <= run_attempt`; if `job.run_attempt > run_attempt`
     appears, a newer attempt started — re-evaluate from Section 1), or paginate
     `/actions/runs/{run_id}/attempts/{a}/jobs?per_page=100` for every `a` in
     `1..run_attempt`. Incomplete pagination → classify as **unmatched / inconclusive**.
2. **Select `gate` and each dependency's effective job record:**
   - Require a unique `gate` job with `job.run_attempt == run_attempt` (never inherit
     `gate`; missing or duplicate → unmatched/inconclusive).
   - For each dependency `D` in the selected run's `gate.needs` (using `gate`'s
     `Check results` output and/or `.github/workflows/ci.yml` as the source of truth,
     not a fixed list), match jobs by exact name `D` — except matrix-sharded jobs such
     as `test-windows`, which appear in the Actions API as `test-windows (1)` on
     `pull_request` runs (or `test-windows (<shard>)` when multi-sharded; older runs
     used `test-windows`). Map `test-windows (1)` (and any `test-windows (<shard>)`
     shards, tracking each shard's effective record) back to the `test-windows`
     dependency. Select the record with the **highest `job.run_attempt <= run_attempt`**
     (at most one per attempt per job/shard; missing or duplicate →
     unmatched/inconclusive) and retain its **`effective_attempt`** provenance (noting
     e.g. `attempt 1, inherited into attempt 2` when `< run_attempt`). Every effective
     dependency (and every shard of a matrix dependency) must have
     `status == "completed"` (wait per Section 1 if any job is still active, or
     classify as **unmatched / inconclusive** if the run already completed with a
     non-completed dependency).
3. **Verify `gate`'s dependency predicate (when `gate` concluded `failure`):** inspect
   `gate`'s log (`GET /actions/jobs/{gate_job_id}/logs`) to confirm only `Check results`
   failed with `exit code 1` on its `jq -e` predicate and its recorded results agree
   1-to-1 with the reconstructed effective `gate.needs` conclusions; otherwise classify
   `gate` itself as **unmatched / inconclusive**.

## 3. Inspect every non-passing dependency

Inspect **every** `gate.needs` dependency whose effective conclusion is neither
`success` nor `skipped`:

- **`cancelled`, `timed_out`, `startup_failure`, `action_required`, `neutral`, `stale`,
  or missing:** always **unmatched / inconclusive** with dependency name, conclusion,
  `effective_attempt` (if inherited), and job URL. Never omit alongside a flaky match.
- **Failed Go test jobs (`test-linux`, `test-windows` / `test-windows (<shard>)`, `conclusion == failure`):**
  - Identify the job's actual Go test-running step — e.g. `Test` (`test-linux`),
    `Test (OS-sensitive packages on PR)` (`test-windows (1)` on PRs), `Test (full suite)`
    (`test-windows (<shard>)` on non-PRs), or an equivalent Go test step running
    `task test-ci` / `task test-ci-shard` / `task test-windows-pr` — rather than
    requiring literal `name == "Test"`.
  - Check complete `steps`: any non-`success`/non-`skipped` **non-test-running step**
    (e.g., checkout, `setup-go`, `Build`, `Upload test report`, `Test binary`, or post
    steps) is **unmatched / inconclusive** (even if the test-running step also failed
    on a known flake).
  - For a failed Go test-running step, fetch the job log (`GET /actions/jobs/{job_id}/logs`;
    pass `--allow-escape-sequences` with `gh api`), strip ANSI codes and timestamp
    prefixes, and extract top-level `--- FAIL: TestName` (no `/`), package paths
    (`FAIL <pkg>`), and non-test failure signals (`WARNING: DATA RACE`,
    `panic: test timed out` / `test timed out after`, `[build failed]`, compile
    errors). Any failure signal not accounted for by extracted top-level test names is
    **unmatched / inconclusive**.
  - **Optional `go-test-<job>` / `go-test-<job>-<shard>` artifact (`go-test.json`):**
    for sharded jobs like `test-windows (1)`, match the shard-suffixed artifact name
    `go-test-test-windows-<shard>` (falling back to `go-test-<job>` for unsharded jobs
    or older runs). Use only if unexpired, its `created_at`/`updated_at` falls uniquely
    inside the selected effective job's `started_at`..`completed_at` window (matching
    `Upload test report` and overlapping no other attempt), and failing tests agree with
    the log when available.
- **Failed `commits` job:** when its log has a `Commits to fix` table, leave it out of
  the comment, since its job summary already lists the commits and the problem. If it is the
  only non-passing dependency, take no Rule 6 action. Any other failure (checkout, API
  error, incomplete commit list, stale run) is **unmatched / inconclusive**.
- **Any other failed `gate.needs` job (non-Go-test jobs, without a fixed allowlist —
  e.g. `lint`, `lint-cops`, `cross-compile`, `typescript`, `licenses`, `image`,
  `changes`, or any newly added blocking job, but not `commits`):** summarize the
  failed step/check (e.g. `Project cops`, `go mod tidy`, `golangci-lint`, `Check generated TypeScript SDK`,
  `Workflow invariants`) and link the job URL.

## 4. Correlate failing tests with open `flaky-test` issues

Paginate all open issues with label `flaky-test` once per triage run and reuse across PRs,
matching `scripts/ci-report-failures.sh`'s format:

1. **Automated reporter keys (primary):** compute lowercase hex SHA-256 of the
   top-level Go test name alone (`printf '%s' "$test_name" | shasum -a 256 | cut -d' ' -f1`)
   and match against `<!-- ci-main-failure-key: test:<sha256> -->`.
2. **Account for reporter limitations:**
   - **Package collision check:** if package/file context is available on both sides and
     clearly differs, do **not** match. If package context is missing on either side,
     qualify the match as **name-only (package unverified)**.
   - **Manual issues without keys:** match only on an **exact** top-level test name (or
     exact package + test name) in title/body — never fuzzy keywords — with the same
     package check.
   - **Never match job-level keys:** ignore `<!-- ci-main-failure-key: job:<job> -->`.
3. **Unavailable/expired/truncated logs:** still report the confirmed `ci / gate`
   failure with run/job URLs and state what evidence was unavailable; abstain from
   flaky attribution.

## 5. Comment format, deduplication, and safe updates

Embed `<!-- triage-prs:ci-failure head=<head_sha> run=<run_id> attempt=<run_attempt> -->`
in every Rule 6 comment, separating **Matches open `flaky-test` issue(s)** from
**Unmatched / inconclusive failure(s)** (showing both on mixed failures and noting
`effective_attempt` when a non-passing dependency was inherited from `< run_attempt`):

- **Pending-comment tracking:** creating a new `ci-failure` comment follows
  `SKILL.md` Section 2's durable pending-comment tracking keyed by
  `(pr, ci-failure, head_sha)` — retaining the pending entry on ambiguous outcomes
  to block duplicate posts across sweeps until reconciled, and reporting findings in
  the run report only when durable cross-run state is unavailable or a pending entry
  is active.
- **Same-head rerun deduplication:** if a trusted `ci-failure` comment for the same
  `head=<head_sha>` already has identical substantive findings, skip posting.
- **Existing exact-attempt trusted comment:** never post a duplicate. Only update it in
  place if the API/transport enforces an **atomic revision check (CAS)** or the
  deployment guarantees **exclusive control over all possible editors** (never
  downgrading richer verified findings to "unavailable evidence"). On standard GitHub
  (which lacks atomic comment-update CAS), **leave the existing comment untouched** and
  surface materially improved findings (e.g., previously unavailable logs becoming
  readable) in the run report only.

Example mixed-failure comment:

> 🔎 Required check `ci / gate` failed on [`abc1234`](<run_url>) (attempt 1):
>
> **Matches open `flaky-test` issue(s)** *(may be a known flake, not proof this PR is unaffected)*:
> - [`test-windows`](<job_url>): `TestExampleFlake` (`pkg/example`) — matches open issue #1234 (reporter key, package-verified)
>
> **Unmatched failure(s)** *(no matching open `flaky-test` issue found; needs investigation)*:
> - [`lint`](<job_url>): `golangci-lint` step failed
> - [`test-linux`](<job_url>): `TestOtherFailure` (`pkg/other`)
>
> <!-- triage-prs:ci-failure head=<head_sha> run=<run_id> attempt=1 -->

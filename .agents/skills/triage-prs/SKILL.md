---
name: triage-prs
description: Triage open pull requests on docker/docker-agent — apply area/* and kind/* labels, flag confirmed merge conflicts or invalid/unverified commit signatures (draft + status label + comment) and clear them once resolved, and investigate failed required ci/gate checks with open flaky-test correlation. Defaults to PRs updated within 1h or runs a full sweep over all open PRs when requested.
---

# Triage Pull Requests

Triage open pull requests on `docker/docker-agent`:

- Classify PRs with `area/*` and `kind/*` labels using the repository taxonomy.
- Flag confirmed merge conflicts (`status/needs-rebase`) and invalid/unverified commit
  signatures (`status/needs-signed-commits`) by moving non-draft PRs to draft,
  applying the status label, and commenting; clear those labels once resolved.
- Investigate failed required `ci / gate` checks for the current PR head, correlate
  exact failing tests with open `flaky-test` issues, and report evidence on the PR.

This skill is **agent-agnostic** — use whatever GitHub access you have (`gh` CLI,
REST, GraphQL, or an MCP server). Three invariants always hold:

1. **Idempotent, safe writes.** Never replace a PR's entire label list (`PUT`); use
   incremental adds and removals only. Re-running over already-triaged PRs must produce
   zero duplicate comments, draft loops, or unnecessary writes.
2. **Complete live reads & abstain on unknowns.** Paginate every dependent collection
   and abstain on any rule whose required data is unavailable, truncated, or `UNKNOWN`.
3. **Epistemic discipline on CI.** Link concrete evidence. Never claim a `flaky-test`
   match proves a PR is unaffected, never blame the PR for an unmatched failure, and
   never draft or label a PR solely for CI failures.

## Scope

Process **open** pull requests (including author-created **drafts**) in
`docker/docker-agent`. Always skip closed and merged PRs.

- **Default (time-windowed):** open PRs whose live `updatedAt` is within the past **1
  hour** (`1h`), or another caller-specified duration (e.g. `4h`, `24h`, `7d`).
- **Explicit full sweep:** when asked for **all open PRs** / **full sweep**, paginate
  and process every open PR regardless of `updatedAt`.

> ⚠️ **Never trust GitHub's search index for decisions.** `is:pr label:…` search
> filters (`search/issues`) can be stale. List open PRs directly (sorted by `updated`
> descending so windowed runs stop at the cutoff) and inspect each PR's live fields.

## Data collection & safety

### 1. Live paginated reads

Paginate every collection (`pageInfo { hasNextPage endCursor }` in GraphQL or `Link`
headers with `per_page=100` in REST) — never assume one page of 100 items is complete:

- **Core PR fields:** `number`, `state` (`OPEN` / `CLOSED` / `MERGED`), `updatedAt`,
  `title`, `body`, `isDraft`, `mergeable` (`MERGEABLE` / `CONFLICTING` / `UNKNOWN`),
  `baseRefName`, `headRefOid`, `headRefName`, `headRepository` (ID and normalized
  `owner/name`), and live `labels` (paginated if >100).
- **Classification inputs (only when missing `area/*` or `kind/*`):**
  `closingIssuesReferences` (linked issue's native **issue type**) and paginated changed
  `files` paths.
- **Commit signatures (paginated across all commits):** prefer GraphQL `commits`
  (`oid`, `signature { isValid state }`). If using REST `/pulls/{n}/commits` and a PR
  has ≥250 commits, treat commit data as truncated and **abstain** on Rules 4–5.
- **Unified PR timeline (when Rules 2, 4, or fork-PR CI association apply):** paginate
  GraphQL `timelineItems` (`ISSUE_COMMENT`, `LABELED_EVENT`, `UNLABELED_EVENT`,
  `CONVERT_TO_DRAFT_EVENT`, `READY_FOR_REVIEW_EVENT`, `BASE_REF_CHANGED_EVENT`) or
  REST `GET /repos/{owner}/{repo}/issues/{n}/timeline` (with `actor`, `label`,
  `performed_via_github_app`, `created_at`, and comment `body`) so comments and
  label/draft events share one exact server-side order.
- **CI and `flaky-test` data (on demand):** fetch only when at least one in-scope PR
  has a non-passing or active `ci / gate` status; see
  [references/ci-investigation.md](references/ci-investigation.md).

### 2. Serialization, write order, and revalidation

- **Single-writer serialization:** run mutating sweeps through one serialized path (e.g.
  a GitHub Actions `concurrency` group such as `group: triage-prs` with
  `cancel-in-progress: false`, or a local `flock` / `mkdir` lock). If exclusivity
  cannot be acquired at startup, remain **read-only** and report findings without
  mutating; if lost mid-run (including after releasing a lock during a Rule 6 CI wait,
  where it must be re-acquired before revalidating), halt all remaining writes
  immediately and report.
- **Decide in memory & write incrementally:** compute all changes per PR before writing.
  Never use `PUT /repos/{owner}/{repo}/issues/{n}/labels`:
  - Batch all label additions (Rules 1, 2, 4) into **one** additive call (`POST` /
    `addLabelsToLabelable`).
  - Issue label removals (Rules 3, 5) individually — prefer REST
    `DELETE /repos/{owner}/{repo}/issues/{n}/labels/{name}` (returns `200`/`204` vs.
    `404`).
- **Pre-write revalidation & safe order:** immediately before each write (and after any
  Rule 6 CI wait), re-verify `state == OPEN`, `headRefOid`, and that write's live
  predicates (`labels`, `isDraft`, `mergeable`, commits, timeline, or CI state). Apply
  in order: **(1) label removals → (2) batched label additions → (3) draft conversion →
  (4) PR comments**. Never retry ambiguous/timed-out writes (`5xx`, timeout, dropped
  connection) in the same run; report them as unconfirmed.
- **Durable pending-comment tracking (across sweeps):** because GitHub comment creation
  has no idempotency key, a timed-out `POST` can settle after the next sweep checks
  for markers. Before posting any PR comment (Rules 2, 4, 6), persist a durable pending
  entry keyed by `(pr, comment_kind)` (both blocker keys atomically for a combined
  Rules 2+4 comment; `(pr, ci-failure, head_sha)` for Rule 6) in cross-run durable
  state, clear it only on a definitive response (`201` created or deterministic `4xx`
  refusal), and retain it on any timeout, network drop, or `5xx` to **block subsequent
  comment creation for that PR/key across sweeps** until an operator reconciles it.
  When running without durable cross-run state (or if pending-state reads/writes fail),
  skip automated PR comment creation and surface the planned comments in the run report
  instead (keeping idempotent label adds and draft conversions enabled).

### 3. Triage identity, markers, and blocker episodes

Resolve the authenticated triage actor (e.g. GraphQL `viewer`, `GET /user`, or GitHub
App installation identity) and separate two identity levels:

- **Trusted triage authors** (the authenticated actor plus any operator-configured
  historical triage bot/app identities): used to recognize prior triage comments,
  markers, and `ConvertToDraftEvent`s — never allow another user quoting a
  `<!-- triage-prs:... -->` marker to suppress triage.
- **Verified dedicated triage clearance identity** (required for automated Rules 3 & 5
  label removals): a dedicated GitHub App bot (`actor.type == "Bot"` matching
  `<triage-app>[bot]` and `performed_via_github_app` on REST, or `__typename == "Bot"`
  and exact login on GraphQL) or an operator-designated dedicated non-human triage
  automation account never used for manual UI/CLI label edits. Never treat generic
  `github-actions[bot]` as dedicated unless positively verified that no other workflow
  removes these status labels. When running under a personal or shared user token
  (e.g. standard `gh` / `GET /user`), **do not auto-remove `status/needs-rebase` or
  `status/needs-signed-commits`** — leave the label in place and report the PR as
  **ready for manual removal** so automated clearances are never misclassified as manual
  overrides on a later recurrence.

| Purpose | Embedded HTML marker |
|---|---|
| Merge-conflict blocker | `<!-- triage-prs:needs-rebase -->` |
| Unsigned/invalid-signature blocker | `<!-- triage-prs:needs-signed-commits -->` |
| CI gate failure investigation | `<!-- triage-prs:ci-failure head=<head_sha> run=<run_id> attempt=<run_attempt> -->` |

For each blocker (`needs-rebase` and `needs-signed-commits`, Rules 2–5), track episodes
on the PR's paginated timeline:

- **`U_last` & current episode:** let `U_last` be the latest `UnlabeledEvent` removing
  that blocker's label (if any); the **current episode** is everything strictly after
  `U_last`.
- **Verified clearance vs. manual removal:** an `UnlabeledEvent` is **triage-cleared**
  only when authored by the **verified dedicated triage clearance identity** above. If
  `U_last` was manual (or by any non-dedicated / unproven actor), respect the override:
  do not re-add the label, convert to draft, or comment.
- **Draft-override guard:** if `ReadyForReviewEvent` occurred strictly after `U_last`
  and after a current-episode blocker signal (`LabeledEvent`, trusted blocker comment,
  or triage `ConvertToDraftEvent`), do not convert back to draft or post/repost a
  comment; keep any existing status label in place.
- **Independent targets for partial-write recovery:** evaluate label, draft conversion,
  and comment independently so an interrupted run finishes missing steps without
  duplicating already-posted comments.
- **Zero clearance comment edits:** Rules 3 and 5 only remove the status label — never
  edit prior comments during clearance.

## Label taxonomy

Use **only labels that already exist in the repository.** Never invent a label.

### `kind/*` (exactly one on a PR)

- `kind/feat` — new feature (`feat:`)
- `kind/fix` — bug fix (`fix:`)
- `kind/docs` — documentation-only change
- `kind/chore` — maintenance, deps, CI, tooling (`chore:`)
- `kind/refactor` — refactor without behavior change (`refactor:`)
- `kind/test` — test-only change (`test:`)
- `kind/security` — security fix or hardening

> Use `kind/feat` and `kind/fix` — the older `kind/feature` and `kind/bug` labels were
> **deleted**. Issues use GitHub's native **issue type** (`Bug`, `Enhancement`, etc.),
> never `kind/*` labels.

### `area/*` (one or more on a PR)

Valid values: `area/a2a`, `area/agent`, `area/api`, `area/ci`, `area/cli`, `area/config`,
`area/core`, `area/deps`, `area/distribution`, `area/docs`, `area/gateway`, `area/mcp`,
`area/models`, `area/providers`, `area/providers/anthropic`, `area/providers/bedrock`,
`area/providers/docker-model-runner`, `area/providers/gemini`, `area/providers/openai`,
`area/rag`, `area/registry`, `area/runtime`, `area/security`, `area/sessions`,
`area/skills`, `area/telemetry`, `area/testing`, `area/tools`, `area/tui`.

> Use `area/providers/docker-model-runner` — the legacy `area/docker-model-runner` was
> **deleted**. Path hints: `pkg/config/**` → `area/config`; TUI → `area/tui`;
> `.github/workflows/**` → `area/ci`; `.agents/skills/**` → `area/skills`; MCP →
> `area/mcp` / `area/tools`; docs/markdown → `area/docs`.

### `status/*` and issue-only labels

- **Managed:** `status/needs-rebase`, `status/needs-signed-commits`,
  `status/needs-triage` (optional Rule 1 fallback).
- **Read-only (never modify):** `status/blocked`, `status/in-progress`,
  `status/needs-design`, `status/ready-for-review`, `status/stale`, and issue-only
  `flaky-test`.

## Rules

### Rule 1 — Apply `area/*` and `kind/*`

**Trigger:** in-scope PR missing an `area/*` and/or `kind/*` label (skip dimensions
already present; never overwrite human labels).

- **`kind/*`** (in priority order):
  1. Linked issue's native **issue type** (`Bug` → `kind/fix`, `Enhancement` →
     `kind/feat`), refined when the PR itself is narrower (e.g., docs-only →
     `kind/docs`, security hardening → `kind/security`).
  2. Conventional-Commit title prefix (`feat:`, `fix:`, `docs:`, `chore:`, `refactor:`,
     `test:`), title/body intent, and changed files.
- **`area/*`:** infer from paginated changed file paths (abstain if files are truncated).

If either dimension is genuinely ambiguous, leave it unset (optionally add
`status/needs-triage`) rather than guessing.

### Rule 2 — Flag merge conflicts

**Trigger:** in-scope PR with live `mergeable == CONFLICTING`. **Abstain** if `mergeable`
is `UNKNOWN` or timeline/comments could not be paginated completely.

Apply [blocker episode tracking](#3-triage-identity-markers-and-blocker-episodes) for
`status/needs-rebase`:

1. Add `status/needs-rebase` if missing.
2. Convert to draft if `isDraft == false` and the draft-override guard does not apply.
3. Post **one** comment (using Section 2's durable pending-comment tracking; surface in
   the run report instead if durable cross-run state is unavailable or a pending entry
   blocks it) if no trusted `<!-- triage-prs:needs-rebase -->` (or legacy
   `status/needs-rebase` triage comment) exists strictly after `U_last` and the
   draft-override guard does not apply:

   > 👋 This PR has merge conflicts with the base branch. Please rebase or merge the
   > latest base branch and resolve them, then mark the PR ready for review when you're
   > set. This PR is in draft and `status/needs-rebase` is applied; once the conflicts
   > are resolved, the label can be cleared on a subsequent triage run or by a
   > maintainer.
   >
   > <!-- triage-prs:needs-rebase -->

   *(If live `isDraft == false` when posting — e.g., draft conversion failed or did not
   apply — omit draft and ready-for-review wording; omit label-applied wording if
   `status/needs-rebase` is not present.)*

### Rule 3 — Clear resolved conflicts

**Trigger:** in-scope PR carrying `status/needs-rebase` whose live `mergeable` is now
**`MERGEABLE`** (never trigger on `UNKNOWN`).

**Action:** if running under a **verified dedicated triage clearance identity**, remove
`status/needs-rebase`; otherwise leave the label in place and report the PR as **ready
for manual removal**. Do **not** mark the PR ready for review, edit any comment, or
post a comment.

### Rule 4 — Flag invalid or unverified commit signatures

**Trigger:** in-scope PR whose complete paginated commits include at least one commit
lacking a valid GitHub-verified signature (`signature == null` or
`signature.isValid != true` / `verification.verified != true`). **Abstain** on truncated
commits (including REST's 250-commit cap) or incomplete timeline.

Apply [blocker episode tracking](#3-triage-identity-markers-and-blocker-episodes) for
`status/needs-signed-commits`, plus the **same-SHA duplicate guard**: if any currently
unverified SHA (7-char prefix or full SHA) was already listed in a prior trusted
signed-commits comment on the PR:

- **Always skip posting another signed-commits comment.**
- **Skip draft conversion under this guard only** when the PR timeline evidences
  either a prior trusted `ConvertToDraftEvent` in that signed-commits comment's
  episode (not solely attributable to `needs-rebase`) **or** a `ReadyForReviewEvent`
  strictly after that prior signed-commits comment. If draft conversion previously
  failed and neither event occurred, still convert the PR to draft so partial-write
  recovery completes.

1. Add `status/needs-signed-commits` if missing.
2. Convert to draft if `isDraft == false` and neither the draft-override guard nor the
   same-SHA draft guard above applies.
3. Post **one** comment (using Section 2's durable pending-comment tracking; surface in
   the run report instead if durable cross-run state is unavailable or a pending entry
   blocks it) if no trusted `<!-- triage-prs:needs-signed-commits -->` (or legacy
   signed-commits triage comment) exists strictly after `U_last` and neither the
   draft-override guard nor the same-SHA comment guard applies — listing up to 20 short
   SHAs (7 chars, with `… and N more`), explaining GitHub-verified GPG/SSH signing +
   DCO (`git commit -S -s`), and linking to GitHub's signing docs:

   > 👋 Some commits in this PR do not have a valid GitHub-verified signature. Please
   > sign your commits with a GPG or SSH key registered in your GitHub account (using
   > `git commit -S -s` to also include the DCO sign-off), then force-push and mark the
   > PR ready for review when you're set.
   >
   > Commits without a verified signature: `abc1234`, `def5678`
   >
   > See [GitHub's guide on signing commits](https://docs.github.com/en/authentication/managing-commit-signature-verification/signing-commits)
   > for setup instructions. This PR is in draft and `status/needs-signed-commits` is
   > applied; once every commit in this PR carries a valid GitHub-verified signature,
   > the label can be cleared on a subsequent triage run or by a maintainer.
   >
   > <!-- triage-prs:needs-signed-commits -->

   *(If live `isDraft == false` when posting — e.g., draft conversion failed or did not
   apply — omit draft and ready-for-review wording; omit label-applied wording if
   `status/needs-signed-commits` is not present.)*

#### Combining Rules 2 and 4

When both Rule 2 and Rule 4 need to comment on the same PR in the same run, post **one
combined comment** (persisting both blocker pending-comment keys atomically per Section
2, or surfacing in the run report if durable state is unavailable or blocked) covering
both blockers (and draft status once, if `isDraft == true`) with both markers at the
bottom:

```html
<!-- triage-prs:needs-rebase -->
<!-- triage-prs:needs-signed-commits -->
```

### Rule 5 — Clear resolved signed-commits flag

**Trigger:** in-scope PR carrying `status/needs-signed-commits` where **every** commit
across all paginated pages now has a valid GitHub-verified signature. **Abstain** on
truncated commit lists.

**Action:** if running under a **verified dedicated triage clearance identity**, remove
`status/needs-signed-commits`; otherwise leave the label in place and report the PR as
**ready for manual removal**. Do **not** mark the PR ready for review, edit any
comment, or post a comment.

### Rule 6 — Investigate failed required `ci / gate` and correlate flaky tests

Follow [references/ci-investigation.md](references/ci-investigation.md) whenever an
in-scope PR has an active or non-passing `ci / gate` check on its live `headRefOid`:

- Match **only** verified PR-associated `event == "pull_request"` runs of
  `.github/workflows/ci.yml` (abstain on unverifiable PR association).
- Wait (bounded, e.g. up to 10 minutes) if an applicable run/attempt/job is active, then
  re-read live PR fields before proceeding.
- When `gate` failed, timed out, or failed startup on the latest completed attempt,
  reconstruct effective `gate.needs` dependency results across `1..run_attempt` (retaining
  `effective_attempt` for inherited jobs from "Re-run failed jobs"), inspect every
  non-`success`/non-`skipped` dependency and log, and correlate exact failing top-level
  Go test identifiers against open `flaky-test` issues.
- **Guardrails:** never convert a PR to draft or add a label for CI failures; distinguish
  known-flaky matches from unmatched/inconclusive failures; keep `<!-- triage-prs:ci-failure head=<head_sha> run=<run_id> attempt=<run_attempt> -->`
  idempotent (follow Section 2's durable pending-comment tracking keyed by
  `(pr, ci-failure, head_sha)` when creating a new comment; deduplicate identical
  same-head reruns; never duplicate an exact-attempt comment — on standard GitHub,
  leave an existing exact-attempt comment untouched and surface materially improved
  findings in the run report only unless atomic comment-update CAS or exclusive control
  over all possible editors is guaranteed).

## Report

Output a concise summary of the run:

- **Scope & mode:** window (`updated within <duration>` or `all open PRs`), execution
  mode (`mutating` or `read-only` fallback), and count of open PRs inspected.
- **Rule 1:** PRs labeled with added `area/*` / `kind/*` (or `status/needs-triage`).
- **Rules 2–5:** blockers flagged (label / draft / comment, or notes surfaced
  report-only when durable pending-comment state is unavailable) or cleared, PRs ready
  for manual label removal (when running without a dedicated clearance identity), plus
  manual label overrides and skipped re-drafts.
- **Rule 6:** CI failure comments posted (or findings surfaced report-only when durable
  pending-comment state is unavailable, plus improved findings reported without editing
  existing exact-attempt comments on standard GitHub), noting known-flaky matches vs.
  unmatched/inconclusive findings, active reruns deferred, and abstentions (unverifiable
  run association, missing/expired logs).
- **Skipped / unconfirmed:** `UNKNOWN` mergeability, truncated data, ambiguous writes,
  pending-comment entries awaiting operator reconciliation, or PRs left for human
  triage.

If nothing changed, state so explicitly — for an idempotent run over already-triaged
PRs, "no changes" is the expected outcome.

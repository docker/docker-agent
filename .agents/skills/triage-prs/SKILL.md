---
name: triage-prs
description: Triage open pull requests on docker/docker-agent — apply area/* and kind/* labels, move non-draft PRs to draft with status labels and comments for confirmed merge conflicts or invalid/unverified commit signatures (and clear those flags once resolved), investigate failed required ci/gate checks with open flaky-test correlation and PR comments, and post gentle per-review-cycle reminders on draft PRs pushed after changes-requested reviews. Defaults to PRs updated within 1h or runs a full sweep over all open PRs when requested.
---

# Triage Pull Requests

Triage open pull requests on the `docker/docker-agent` repository:

- Classify PRs with `area/*` and `kind/*` labels using the existing repository taxonomy.
- Move non-draft PRs to draft, apply status labels, and comment when confirmed merge
  conflicts or invalid/unverified commit signatures are present, and clear those labels
  once resolved.
- Investigate failed required `ci / gate` checks for the current PR head, correlate
  exact failing tests against open `flaky-test` issues, and post evidence-linked CI
  findings on the PR.
- Post a gentle reminder on draft PRs where a contributor pushed updates after a
  changes-requested review and may have forgotten to mark the PR ready for review.

This skill is **agent-agnostic** — use whatever GitHub access you have (CLI, REST,
GraphQL, or an MCP server). Four invariants must hold regardless of the transport:

1. **Idempotency and partial-write safety.** Re-running over the same PRs must never
   produce duplicate comments, duplicate draft conversions, or unnecessary writes.
   Each write target (label, draft state, comment) is checked independently so a prior
   interrupted run recovers cleanly without duplicating already-completed steps.
2. **Safe, minimal writes.** Decide everything in memory before mutating. Never
   replace a PR's entire label list; always use incremental add/remove operations.
   If a PR needs no change, make zero write calls.
3. **Complete pagination and abstention on unknowns.** Paginate every list that affects
   a decision (PRs, commits, files, comments, reviews, timeline events, jobs, open
   `flaky-test` issues). When required data is unavailable, truncated, or `UNKNOWN`,
   abstain on the dependent rule rather than guessing.
4. **Epistemic discipline.** Link concrete evidence. Never present a `flaky-test`
   issue match as proof that a PR is unaffected, never claim an unmatched CI failure
   was caused by the PR, and never imply CI is green when it is not.

## Scope and invocation

Process **open** pull requests (including author-created **drafts**) in
`docker/docker-agent`. Always skip closed and merged PRs.

Choose the candidate set from the caller's request:

- **Default (time-windowed):** open PRs whose live `updatedAt` is within the past
  **1 hour** (`1h`). If the caller specifies another duration (for example `4h`,
  `24h`, or `7d`), use that updated-within window instead.
- **Explicit full sweep:** when the caller explicitly asks for **all open PRs** (e.g.
  "all open PRs", "full sweep", "no timeframe limit"), paginate and process every open
  PR regardless of `updatedAt`.

> ⚠️ **Never trust GitHub's search index for decisions.** `is:pr label:…` search
> filters (and the `search/issues` API behind them) can be **stale**: they may return
> PRs that no longer carry a label or miss PRs that do. List open PRs directly
> (sorted by `updated` descending so time-windowed runs can stop once `updatedAt`
> falls outside the cutoff) and always inspect each PR's **live, per-item** fields
> before deciding any mutation.

## Data collection and API hygiene

### 1. Live reads and mandatory pagination

Read live per-PR state before making any decision. **Paginate every dependent
collection** (`pageInfo { hasNextPage endCursor }` in GraphQL or `Link` headers with
`per_page=100` in REST) — never assume a single page of 100 items is complete:

- **Core PR fields:** `number`, `state` (`OPEN` / `CLOSED` / `MERGED`), `updatedAt`,
  `title`, `body`, `isDraft`, `mergeable` (`MERGEABLE` / `CONFLICTING` / `UNKNOWN`),
  `headRefOid`, `headRefName`, `headRepository` (`owner/name`), and live `labels`
  (paginated if >100).
- **Classification inputs (only needed if missing `area/*` or `kind/*`):**
  `closingIssuesReferences` (including each linked issue's native **issue type**) and
  paginated changed `files` paths.
- **Commit signature data (paginated across all commits):** GraphQL
  `commits(first: 100, after: $cursor) { nodes { commit { oid signature { isValid state } } } pageInfo { hasNextPage endCursor } }`.
  Prefer GraphQL over REST `/pulls/{n}/commits` because REST caps responses at 250
  commits. If you must use REST and a PR has 250 or more commits (so the response may
  be truncated), treat commit data as incomplete and **abstain** on Rules 4, 5, and 7.
- **Unified PR timeline, comments, reviews, and push events (paginated when
  relevant):** prefer the unified paginated PR timeline — GraphQL `timelineItems`
  (`ISSUE_COMMENT`, `LABELED_EVENT`, `UNLABELED_EVENT`, `CONVERT_TO_DRAFT_EVENT`,
  `READY_FOR_REVIEW_EVENT`, `HEAD_REF_FORCE_PUSHED_EVENT`) or REST
  `GET /repos/{owner}/{repo}/issues/{n}/timeline` — including `id` / `node_id`,
  `actor` / `author`, `label`, and comment `body`, so comments and label/draft events
  share one exact GitHub server-side order. Fetch live paginated `reviews` (`id`,
  `state`, `submittedAt`, `author`, `commit.oid`) and branch-specific `PushEvent`s
  from the PR's head repository events endpoint
  (`GET /repos/{head_owner}/{head_repo}/events`) for Rule 7. Fetch timeline data only
  for PRs where Rules 2–5 or Rule 7 apply, and fetch reviews/push events only for PRs
  needing Rule 7 evaluation, to keep API usage low.
- **CI and flaky-test data (on demand):** only fetch workflow runs, attempt jobs,
  logs/artifacts, and the open `flaky-test` issue list if at least one in-scope PR
  has a non-passing or active `ci / gate` status (or needs CI state for Rule 7).
  Fetch open `flaky-test` issues **once per triage run** (paginated across all open
  issues with label `flaky-test`) and reuse them in memory across all PRs.

### 2. Decide fully in memory

Compute the complete set of label additions, label removals, draft conversion, and
comment(s) for a PR across Rules 1–7 before issuing any write. If nothing is needed,
make **zero** write calls for that PR.

### 3. Incremental label mutations only (no full replacement)

**Never** overwrite a PR's full label list (for example, never use REST
`PUT /repos/{owner}/{repo}/issues/{n}/labels` with a recomputed array). Full
replacement races with concurrent human or bot edits and can silently drop labels.

Always use incremental operations:

- Batch all label **additions** for a PR (from Rule 1, Rule 2, Rule 4) into a
  **single** additive call (`POST /repos/{owner}/{repo}/issues/{n}/labels` or
  GraphQL `addLabelsToLabelable`), issued after revalidating its predicates.
- Issue targeted **removals** only for labels being cleared (Rule 3, Rule 5) via
  `DELETE /repos/{owner}/{repo}/issues/{n}/labels/{name}` or GraphQL
  `removeLabelsFromLabelable` as separate mutations after each clearance's
  pre-write revalidation (followed by recording the resulting `UnlabeledEvent` ID in
  the resolution-marker edit). **Never** combine add and remove mutations (or
  distinct clearance writes) into a single aliased GraphQL request, because
  per-mutation revalidation must occur between writes.

### 4. Idempotency markers, provenance, write order, and partial-write recovery

Identify the authenticated triage actor (or the repository's configured triage
bot/automation account) at the start of the run. **Only comments authored by a
trusted triage identity** count for marker deduplication, legacy triage-comment
recognition, and durable blocker-resolution records — never allow a comment from
another user that quotes or copies a `<!-- triage-prs:... -->` marker to suppress a
real triage notification.

Every comment posted (or silently updated on resolution) by this skill uses
machine-readable HTML comment markers:

| Purpose | Marker |
|---|---|
| Merge-conflict blocker | `<!-- triage-prs:needs-rebase -->` |
| Merge-conflict verified clearance (appended silently to prior blocker comment by Rule 3) | `<!-- triage-prs:needs-rebase-resolved head=<head_sha> event=<unlabeled_event_id> -->` |
| Unsigned/invalid-signature blocker | `<!-- triage-prs:needs-signed-commits -->` |
| Signed-commits verified clearance (appended silently to prior blocker comment by Rule 5) | `<!-- triage-prs:needs-signed-commits-resolved head=<head_sha> event=<unlabeled_event_id> -->` |
| CI gate failure investigation | `<!-- triage-prs:ci-failure head=<head_sha> run=<run_id> attempt=<run_attempt> -->` |
| Draft ready-for-review reminder | `<!-- triage-prs:draft-ready-reminder review=<review_id> -->` |

`<unlabeled_event_id>` is the GitHub server-assigned GraphQL global ID
(`UnlabeledEvent.id`, equivalent to REST timeline `node_id`) of the `UnlabeledEvent`
created when Rule 3 or Rule 5 removed the status label (if a tool wrapper only
exposes the numeric REST event `id`, match against either `node_id` or numeric `id`).

A combined blocker comment (when Rules 2 and 4 fire together in the same run) includes
**both** `<!-- triage-prs:needs-rebase -->` and
`<!-- triage-prs:needs-signed-commits -->` so each blocker's idempotency and
resolution tracking works independently afterward.

#### Blocker episode tracking

Evaluate each blocker (`needs-rebase` and `needs-signed-commits`, Rules 2–5)
independently using the PR's **complete paginated unified timeline** in GitHub's
server-side order — **never** use the runner's local clock to bound episodes. If comments are fetched
from a separate endpoint, match each comment to its corresponding `IssueComment` /
`commented` entry on the timeline. If the timeline cannot be fetched completely,
**abstain** on the affected blocker rule.

- **Trusted blocker comment:** any PR comment authored by a trusted triage identity
  that carries that blocker's HTML marker
  (`<!-- triage-prs:needs-rebase -->` or `<!-- triage-prs:needs-signed-commits -->`)
  or is a recognized pre-marker legacy triage comment referencing that exact status
  label (`status/needs-rebase` or `status/needs-signed-commits`).
- **Latest removal (`U_last`) and current episode:** let `U_last` be the **latest**
  `UnlabeledEvent` on the PR's paginated timeline removing that blocker's status
  label (`status/needs-rebase` or `status/needs-signed-commits`), regardless of
  actor (or absent if the label has never been removed). The **current episode** is
  all timeline events **strictly after `U_last`** (or the entire timeline if
  `U_last` is absent). Everything at or before `U_last` belongs to a prior episode
  and must never be edited again or reused as clearance proof for a later episode.
- **Verified-resolved `UnlabeledEvent`:** an `UnlabeledEvent` `U` for that blocker's
  status label is **verified-resolved** if and only if:
  1. `U` was authored by a trusted triage identity, and
  2. a trusted blocker comment `C` for that blocker (marked or recognized legacy) in
     the **same episode as `U`** — meaning `C` appeared **strictly before `U`** on
     the PR timeline with **no intervening `UnlabeledEvent`** for that blocker's
     status label between `C` and `U` — carries a matching `-resolved` marker
     referencing `U`'s exact `event=<U.id>`.

To recover cleanly from interrupted or partially failed runs without fighting humans:

1. **Record verified clearance against GitHub's `UnlabeledEvent` — never reset on
   `UnlabeledEvent` alone.** GitHub's `UnlabeledEvent` alone cannot distinguish a
   Rule 3/5 clearance from a manual label removal (even by the same login).
   - When Rule 3 (confirmed `MERGEABLE`) or Rule 5 (all paginated commits verified)
     clears a blocker:
     1. Revalidate live predicates, identify the newest editable trusted blocker
        comment in the **current episode** (strictly after `U_last`, never at or
        before `U_last`), and record `U_last` / the pre-removal timeline cursor.
     2. Remove the status label via targeted removal. (If removal fails because the
        label was already removed concurrently, stop and do not edit any comment.)
     3. If an editable trusted blocker comment exists in the current episode, read
        the updated timeline tail to locate the **newly created** `UnlabeledEvent`
        `U_new` for that exact status label authored by the current triage actor
        (retrying briefly if API propagation lags) and verify that **no other
        `UnlabeledEvent`** for that status label appeared between that comment and
        `U_new`. Once confirmed and live `state == OPEN`, silently edit that comment
        in place (no new comment posted) to append
        `<!-- triage-prs:needs-rebase-resolved head=<head_sha> event=<U_new.id> -->`
        or
        `<!-- triage-prs:needs-signed-commits-resolved head=<head_sha> event=<U_new.id> -->`.
     4. If no editable trusted blocker comment exists in the current episode (for
        example, a label-only episode, a manual/unverified removal followed by a
        label-only re-add, or a comment authored by another trusted identity), or if
        `U_new` cannot be confirmed, another `UnlabeledEvent` intervened between the
        comment and `U_new`, or the edit fails, do **not** edit any comment at or
        before `U_last`; record the missing durable proof in the run report.
2. **Apply three conservative guards before any Rule 2 or Rule 4 write:**
   - **Unverified-removal guard:** if `U_last` is present and is **not**
     verified-resolved (for example, a manual label removal by any actor — including
     the same login — or a clearance that lacked eligible same-episode proof, such
     as a label-only episode or a label-only re-add after an earlier removal), do
     **not** re-add the label, do **not** convert to draft, and do **not** post a
     blocker comment; record the discrepancy in the run report.
   - **Draft-override guard (no draft/ready loops):** if any `ReadyForReviewEvent`
     occurred in the current episode (strictly after `U_last`) **and** after a
     current-episode blocker signal for that blocker (a `LabeledEvent` for its
     status label, a trusted blocker comment for it, or a `ConvertToDraftEvent` by a
     trusted triage identity not solely attributable to the other blocker), do
     **not** convert the PR back to draft, keep any existing status label in place,
     and do **not** post/repost a blocker comment for that blocker.
   - **Rule 4 same-SHA duplicate guard (`needs-signed-commits` only):** using the
     **complete** paginated commit list (never partial commit data), if **any**
     currently unverified/invalid commit SHA was already listed (7-char prefix or
     full SHA) in any prior trusted signed-commits blocker comment (marked or
     recognized legacy) on the PR, do **not** convert the PR to draft and do **not**
     post a new signed-commits comment.
3. **Check each Rule 2 / Rule 4 write target independently** (when the blocker is
   confirmed, required data is complete, and the unverified-removal guard does not
   apply — i.e. `U_last` is absent or verified-resolved; Rule 3 and Rule 5
   clearances are not gated by the unverified-removal guard and follow step 1
   above):
   - **Label:** add if currently missing (partial-write recovery adds a missing label
     when `U_last` is absent or verified-resolved).
   - **Draft conversion:** convert only if `isDraft == false`, the draft-override
     guard does not apply, and (for Rule 4) the same-SHA duplicate guard does not
     apply.
   - **Comment:** post only if **no** trusted blocker comment for that blocker
     (marked or recognized legacy) exists in the current episode (strictly after
     `U_last`), the draft-override guard does not apply, and (for Rule 4) the
     same-SHA duplicate guard does not apply.
4. **Revalidate mutable predicates immediately before each dependent write.** A PR
   can be closed, merged, pushed to, toggled between draft and ready, re-reviewed,
   commented on, or have a CI rerun start during reads, waits, or earlier writes.
   Immediately before **each** dependent mutation (clearance unlabel, clearance
   marker edit, blocker label/draft/comment, CI comment, and draft reminder), refresh
   and verify the live predicates that mutation depends on:
   - **Always verify** live `state == OPEN` (not closed or merged) and that
     `headRefOid` still matches the evaluated head (for a clearance marker edit
     recording an already-created `U_new`, verify live `state == OPEN`); if the PR is
     no longer `OPEN`, abort all remaining writes immediately.
   - **Before blocker or clearance writes (Rules 2–5):** refresh live `labels`,
     `isDraft`, `mergeable` (Rules 2–3), complete paginated commit signatures if
     `headRefOid` changed (Rules 4–5), and live paginated timeline (including
     `IssueComment`, `LabeledEvent`, `UnlabeledEvent`, `ConvertToDraftEvent`,
     `ReadyForReviewEvent`).
   - **Before a CI findings comment (Rule 6):** refresh live `state == OPEN`,
     `headRefOid`, live `ci / gate` run/attempt state (no active rerun or newer
     passing run), and live comments (no duplicate trusted `triage-prs:ci-failure`
     comment posted in the meantime).
   - **Before a draft ready-for-review reminder (Rule 7):** refresh live
     `state == OPEN`, `isDraft == true`, `headRefOid`, live `labels`, live reviews
     (still active `CHANGES_REQUESTED`), live timeline (no new `ConvertToDraftEvent`
     or `ReadyForReviewEvent`), live CI status (no newly started run or unmatched
     failure), and live comments (no duplicate trusted
     `triage-prs:draft-ready-reminder` comment posted in the meantime).
   If any predicate for a planned write changed, **skip or recompute** that write
   against the fresh live state before proceeding.
5. **Apply writes in a safe order (with per-mutation revalidation between writes):**
   1. For clearances (Rules 3 and 5): revalidate and remove the status label via
      targeted removal, confirm the newly created `UnlabeledEvent` `U_new` with no
      intervening `UnlabeledEvent` for that status label between the chosen
      current-episode comment (strictly after `U_last`) and `U_new`, then (if such
      an editable comment exists and live `state == OPEN`) silently append the
      durable `-resolved` marker referencing `event=<U_new.id>` in place.
   2. Incremental label additions (Rules 1, 2, 4).
   3. Draft conversion (Rules 2 and 4 only, if applicable).
   4. PR comment(s) with embedded marker(s) (combined blocker comment, CI findings
      comment, draft ready-for-review reminder).

### 5. Abstain on unknowns or incomplete data

Distinguish between an **unverified trigger/state** and **missing diagnostic detail
for a confirmed CI gate failure**:

- **Unverified trigger or state → abstain from mutating or clearing:** if an API call
  fails, a required collection is truncated/unpaginated, `mergeable` is `UNKNOWN`,
  commit verification fields are missing, timeline or push-event evidence is
  unavailable for Rules 2–5 or Rule 7, or `ci / gate` status for the
  current head and latest attempt cannot be confirmed, **abstain** on the affected
  rule rather than guessing or clearing a label prematurely. Record the abstention in
  the final run report.
- **Confirmed `ci / gate` failure with unavailable/incomplete logs or artifacts
  (Rule 6) → abstain from attribution, still comment on the PR:** once `ci / gate` is
  confirmed failed on the current head and latest completed attempt, do **not**
  withhold the Rule 6 PR comment solely because job logs or artifacts are expired,
  unreadable, truncated, or lack parseable test identifiers. Instead, abstain from
  flaky-test attribution (never guess a match or blame the PR) and post the Rule 6
  comment linking the confirmed failed run/job URL(s) while explicitly stating what
  evidence was unavailable or incomplete.

## Label taxonomy

Use **only labels that already exist in the repository.** Never invent or create a
label. If the appropriate label does not exist or the correct value is genuinely
ambiguous, leave that dimension alone (optionally apply `status/needs-triage`) rather
than guessing.

### `kind/*` — the change type (exactly one on a PR)

- `kind/feat` — adds a new feature (Conventional-Commit `feat:`).
- `kind/fix` — fixes a bug (Conventional-Commit `fix:`).
- `kind/docs` — documentation-only change.
- `kind/chore` — maintenance, deps, CI, tooling (`chore:`).
- `kind/refactor` — refactor with no behavior change (`refactor:`).
- `kind/test` — test-only change (`test:`).
- `kind/security` — security fix or hardening.

> **`kind/feat` and `kind/fix` are the canonical labels** — they map to the repo's
> `feat:` / `fix:` commit convention. The older `kind/feature` and `kind/bug` labels
> have been **deleted**; never apply them.
>
> **`kind/*` is for pull requests only.** Issues use GitHub's native **issue type**
> field (`Task`, `Bug`, `Enhancement`, `Epic`, `Initiative`) and must never carry a
> `kind/*` label. When a linked issue informs a PR's kind (see Rule 1), read its
> native issue type, not a `kind/*` label.

### `area/*` — the part of the codebase touched (one or more on a PR)

Infer from the changed paths. Valid values (do not invent others):

`area/a2a`, `area/agent`, `area/api`, `area/ci`, `area/cli`, `area/config`,
`area/core`, `area/deps`, `area/distribution`, `area/docs`, `area/gateway`,
`area/mcp`, `area/models`, `area/providers`, `area/providers/anthropic`,
`area/providers/bedrock`, `area/providers/docker-model-runner`,
`area/providers/gemini`, `area/providers/openai`, `area/rag`, `area/registry`,
`area/runtime`, `area/security`, `area/sessions`, `area/skills`, `area/telemetry`,
`area/testing`, `area/tools`, `area/tui`.

> For Docker Model Runner work, use `area/providers/docker-model-runner`. The legacy
> top-level `area/docker-model-runner` has been **deleted**; never apply it.

Path-hint examples: `pkg/config/**` → `area/config`; TUI code → `area/tui`;
`.github/workflows/**` → `area/ci`; MCP server/tooling → `area/mcp` or `area/tools`;
provider integrations → the matching `area/providers/*`; docs/markdown → `area/docs`;
`.agents/skills/**` or skill tooling → `area/skills`.

### `status/*`

Managed by this skill:

- `status/needs-rebase` — the PR has confirmed merge conflicts with its base branch.
  Added and removed by Rules 2 and 3.
- `status/needs-signed-commits` — the PR contains one or more commits without a valid
  GitHub-verified signature. Added and removed by Rules 4 and 5.
- `status/needs-triage` — optional add-only fallback when a PR's `kind/*` or `area/*`
  cannot be determined with confidence (Rule 1).

Read-only repository status labels (honored by this skill, never added or removed):

- `status/blocked`, `status/in-progress`, `status/needs-design` — signal active WIP or
  deliberate hold; suppress draft ready-for-review reminders (Rule 7).
- `status/ready-for-review`, `status/stale` — managed by maintainers or
  `.github/workflows/stale-prs.yml`; never modify them.

### Issue-only labels (read-only)

- `flaky-test` — queried on **open issues** to correlate CI test failures (Rule 6).
  Never apply `flaky-test` to pull requests.

## Rule 1 — Apply `area/*` and `kind/*`

**Trigger:** an in-scope PR missing an `area/*` label and/or a `kind/*` label.

**Skip if:** the PR already has at least one `area/*` *and* one `kind/*` label
(consider it triaged for those dimensions).

**Action — add only the missing dimension:**

- **`kind/*`** (a PR should have exactly one), inferred in this priority order:
  1. If the PR closes/links an issue, use that **issue's native issue type** to guide
     the kind: `Bug` → `kind/fix`; `Enhancement` → `kind/feat`. Refine with the PR's
     own signals when clear (e.g. a docs-only PR closing an Enhancement is still
     `kind/docs`; a security hardening fix is `kind/security`).
  2. Otherwise infer from the **Conventional-Commit prefix** in the PR title
     (`feat:` → `kind/feat`, `fix:` → `kind/fix`, `docs:` → `kind/docs`,
     `chore:` → `kind/chore`, `refactor:` → `kind/refactor`, `test:` → `kind/test`),
     and from the PR title/body intent and changed files.
- **`area/*`** — infer one or more from the paginated list of changed file paths.

**Guard rails:**

- Add only the **missing** dimension. Never remove or overwrite an `area/*` or
  `kind/*` label that a human already set.
- Use only existing repository labels (see [Label taxonomy](#label-taxonomy)); never
  invent one.
- If the changed file list is truncated or unavailable, abstain on `area/*`.
- If `kind/*` or `area/*` is genuinely ambiguous, leave that dimension unset
  (optionally add `status/needs-triage`) rather than guessing.
- Fold these label additions into the PR's incremental label-addition call.

## Rule 2 — Flag merge conflicts

**Trigger:** an in-scope PR whose live `mergeable` state is **`CONFLICTING`**.

**Abstain if:** `mergeable` is `UNKNOWN` (GitHub computes mergeability
asynchronously), or the PR's paginated timeline/comments cannot be fetched
completely. Do not draft, label, or comment for conflicts when abstaining; report the
PR as skipped.

**Action (using the GitHub-ordered episode model in
[Blocker episode tracking](#blocker-episode-tracking)):**

First check the **unverified-removal guard**: if `U_last` is present for
`status/needs-rebase` and is **not** verified-resolved, take no Rule 2 action (do
not re-add the label, draft, or comment) and report the discrepancy. Otherwise check
each write target independently:

1. **Label:** if `status/needs-rebase` is not already present, add it (folded into
   the PR's single additive label call).
2. **Draft:** if `isDraft == false` and the **draft-override guard** does not apply
   (no `ReadyForReviewEvent` occurred strictly after `U_last` and after a
   current-episode `needs-rebase` signal), convert the PR to **draft**. Skip if
   already a draft or if the author overrode a prior draft in the current episode.
3. **Comment:** if no trusted merge-conflict blocker comment (marked
   `<!-- triage-prs:needs-rebase -->` or recognized legacy) exists strictly after
   `U_last` and the **draft-override guard** does not apply, post **one** actionable
   comment (combined with Rule 4 if Rule 4 also needs a comment in this run). Only
   state that the PR was moved to draft if this run actually converted it to draft.

Example standalone comment (when converted from non-draft to draft):

> 👋 This PR has merge conflicts with the base branch. Please rebase or merge the
> latest base branch and resolve them, then mark the PR ready for review when you're
> set. I've moved it to draft and added `status/needs-rebase`; the label will be
> removed automatically once the conflicts are resolved.
>
> <!-- triage-prs:needs-rebase -->

If the PR was already a draft, omit "I've moved it to draft and" so the comment
accurately describes what happened.

## Rule 3 — Clear resolved conflicts

**Trigger:** an in-scope PR that currently carries `status/needs-rebase` whose live
`mergeable` state is **`MERGEABLE`**.

**Abstain if:** `mergeable` is `UNKNOWN` or the PR's paginated timeline/comments
cannot be fetched completely.

**Action:**

1. Revalidate live predicates (`state == OPEN`, `headRefOid`, `mergeable == MERGEABLE`,
   `status/needs-rebase` still present), locate the newest editable trusted
   merge-conflict blocker comment in the current episode (strictly after `U_last`,
   marked or recognized legacy; never at or before `U_last`), and record `U_last` /
   the pre-removal timeline cursor.
2. Remove `status/needs-rebase` via targeted label removal. (If removal fails because
   the label was already removed concurrently, stop and do not edit any comment.)
3. If an editable trusted blocker comment exists strictly after `U_last`, fetch the
   updated timeline tail to confirm the newly created `UnlabeledEvent` `U_new` for
   `status/needs-rebase` authored by the current triage actor and verify that no
   other `UnlabeledEvent` for `status/needs-rebase` occurred between that comment
   and `U_new`. Once confirmed and live `state == OPEN`, silently edit that comment
   in place to append
   `<!-- triage-prs:needs-rebase-resolved head=<head_sha> event=<U_new.id> -->`. If
   no eligible comment exists in the current episode (for example, a label-only
   episode or a label-only re-add after an earlier removal), or if `U_new` cannot be
   confirmed, another `UnlabeledEvent` intervened, or the edit fails, leave prior
   episodes' comments untouched and note the missing durable proof in the run report.

**Do not:**

- trigger on `UNKNOWN` mergeable state — only `MERGEABLE` clears the label,
- mark the PR ready for review (leave draft/ready state to the author), or
- post any new comment.

## Rule 4 — Flag invalid or unverified commit signatures

**Trigger:** an in-scope PR where commits were fetched completely across all pages
and at least one commit does not have a valid GitHub-verified signature
(`signature == null` or `signature.isValid != true`, or REST
`verification.verified != true` — covering unsigned commits as well as invalid,
expired, revoked, or unrecognised-key signatures).

**Abstain if:** commit pagination failed, commit verification data is incomplete or
truncated (including REST `/pulls/{n}/commits` hitting the 250-commit ceiling), or
the PR's paginated timeline/comments cannot be fetched completely. Never evaluate
Rule 4 on a partial commit list — partial commit data cannot prove that no previously
flagged commit SHA remains unverified on unfetched pages.

**Action (using the GitHub-ordered episode model in
[Blocker episode tracking](#blocker-episode-tracking)):**

First check the **unverified-removal guard**: if `U_last` is present for
`status/needs-signed-commits` and is **not** verified-resolved, take no Rule 4
action (do not re-add the label, draft, or comment) and report the discrepancy.
Otherwise check each write target independently:

1. **Label:** if `status/needs-signed-commits` is not already present, add it (folded
   into the PR's single additive label call).
2. **Draft:** if `isDraft == false`, the **draft-override guard** does not apply (no
   `ReadyForReviewEvent` occurred strictly after `U_last` and after a current-episode
   `needs-signed-commits` signal), **and** the **same-SHA duplicate guard** does not
   apply (none of the PR's currently unverified commit SHAs across the complete
   paginated commit list was already listed in any prior trusted signed-commits
   blocker comment, marked or recognized legacy), convert the PR to **draft**.
3. **Comment:** if no trusted signed-commits blocker comment (marked
   `<!-- triage-prs:needs-signed-commits -->` or recognized legacy) exists strictly
   after `U_last`, the **draft-override guard** does not apply, **and** the
   **same-SHA duplicate guard** does not apply (none of the PR's currently unverified
   commit SHAs across the complete paginated commit list was already listed in any
   prior trusted signed-commits blocker comment, marked or recognized legacy), post
   **one** actionable comment (combined with Rule 2 if Rule 2 also needs a comment in
   this run).

   When posting, the comment must:
   - list the short SHAs (7 chars) of the unverified/invalid commits (cap at 20 SHAs
     with `… and N more` if a PR has more),
   - explain that commits must be signed and verified by GitHub using a GPG or SSH key
     registered in the author's GitHub account (plus DCO sign-off via
     `git commit -S -s` per repo guidelines),
   - link to
     <https://docs.github.com/en/authentication/managing-commit-signature-verification/signing-commits>,
   - accurately reflect whether the PR was moved to draft (omit that phrase if it was
     already a draft), and
   - note that `status/needs-signed-commits` will be removed automatically once every
     commit carries a valid GitHub-verified signature.

Example standalone comment (when converted from non-draft to draft):

> 👋 Some commits in this PR do not have a valid GitHub-verified signature. Please
> sign your commits with a GPG or SSH key registered in your GitHub account (using
> `git commit -S -s` to also include the DCO sign-off), then force-push and mark the
> PR ready for review when you're set.
>
> Commits without a verified signature: `abc1234`, `def5678`
>
> See [GitHub's guide on signing commits](https://docs.github.com/en/authentication/managing-commit-signature-verification/signing-commits)
> for setup instructions. I've moved this PR to draft and added
> `status/needs-signed-commits`; the label will be removed automatically once every
> commit in this PR carries a valid GitHub-verified signature.
>
> <!-- triage-prs:needs-signed-commits -->

### Combining blocker comments (Rules 2 and 4)

When **both** Rule 2 and Rule 4 need to post a comment on the same PR during the same
run, post **one combined comment** instead of two separate comments:

- Cover both blockers clearly (rebase/conflict resolution and signing the listed
  unverified short SHAs with the GitHub signing link).
- Mention both `status/needs-rebase` and `status/needs-signed-commits`, and mention
  the draft conversion once (only if this run converted the PR from non-draft to
  draft).
- Embed **both** markers at the bottom:

```html
<!-- triage-prs:needs-rebase -->
<!-- triage-prs:needs-signed-commits -->
```

## Rule 5 — Clear resolved signed-commits flag

**Trigger:** an in-scope PR that currently carries `status/needs-signed-commits` where
**every** commit across all paginated pages has a valid GitHub-verified signature
(`signature.isValid == true` / `verification.verified == true`).

**Abstain if:** commit pagination is incomplete or truncated (including REST responses
hitting the 250-commit ceiling), or the PR's paginated timeline/comments cannot be
fetched completely. Never clear `status/needs-signed-commits` on a partial commit
list.

**Action:**

1. Revalidate live predicates (`state == OPEN`, `headRefOid`, all paginated commits
   verified, `status/needs-signed-commits` still present), locate the newest editable
   trusted signed-commits blocker comment in the current episode (strictly after
   `U_last`, marked or recognized legacy; never at or before `U_last`), and record
   `U_last` / the pre-removal timeline cursor.
2. Remove `status/needs-signed-commits` via targeted label removal. (If removal fails
   because the label was already removed concurrently, stop and do not edit any
   comment.)
3. If an editable trusted blocker comment exists strictly after `U_last`, fetch the
   updated timeline tail to confirm the newly created `UnlabeledEvent` `U_new` for
   `status/needs-signed-commits` authored by the current triage actor and verify that
   no other `UnlabeledEvent` for `status/needs-signed-commits` occurred between that
   comment and `U_new`. Once confirmed and live `state == OPEN`, silently edit that
   comment in place to append
   `<!-- triage-prs:needs-signed-commits-resolved head=<head_sha> event=<U_new.id> -->`.
   If no eligible comment exists in the current episode (for example, a label-only
   episode or a label-only re-add after an earlier removal), or if `U_new` cannot be
   confirmed, another `UnlabeledEvent` intervened, or the edit fails, leave prior
   episodes' comments untouched and note the missing durable proof in the run report.

**Do not:**

- mark the PR ready for review, or
- post any new comment.

## Rule 6 — Investigate failed required CI gate and correlate flaky tests

The repository's single required status check is `ci / gate` (job `gate` in
`.github/workflows/ci.yml`), which aggregates `gate.needs`:
`changes`, `lint`, `test-linux`, `test-windows`, `cross-compile`, `typescript`,
`licenses`, and `image`.

### 1. Target the current head and latest applicable attempt

1. Inspect workflow runs for `.github/workflows/ci.yml` (`name: ci`) matching the PR's
   live **`headRefOid`** (ignore runs for older commits).
2. Prefer `pull_request` runs for `headRefOid`. Identify the **latest applicable run**
   and its **latest attempt** (`run_attempt`).
3. **Wait for active reruns (bounded wait-and-recheck):** if any applicable `ci` run,
   attempt, or `gate.needs` job for `headRefOid` has status `queued`, `in_progress`,
   `waiting`, `pending`, or `requested`, do **not** post a failure comment for an
   earlier failed attempt. Instead:
   - Process other non-waiting PRs first if helpful, then poll the active run/rerun
     (for example every 30–60 seconds up to a bounded wait budget such as 10 minutes,
     or a caller-specified cap).
   - Once the active run/rerun completes, **re-read** the PR's live `headRefOid` and
     the latest applicable `ci` run/attempt:
     - If `headRefOid` advanced to a newer commit, evaluate the new head (waiting
       only within any remaining wait budget).
     - If the completed latest attempt succeeded (`gate` passed), take no Rule 6
       action.
     - If the completed latest attempt failed, continue below to investigate its
       jobs/logs/artifacts and comment on the PR.
   - Only if the bounded wait budget expires while the run/rerun is still active,
     defer Rule 6 for that PR (do not post a stale comment) and record it as deferred
     while active in the run report.
4. If the latest applicable `ci` run / attempt for `headRefOid` succeeded (or `gate`
   passed), do nothing for Rule 6.
5. Proceed with investigation only when the latest applicable run/attempt has
   completed and `gate` failed (`failure`, `timed_out`, or `startup_failure`). If
   `gate` was `cancelled` with no active or newer passing run, or if the run is
   `action_required` (e.g. a first-time fork contributor awaiting maintainer workflow
   approval), do not attribute a failure — note it conservatively in the run report
   only.

### 2. Inspect underlying failed jobs and available tests/logs

Paginate all jobs for the exact run attempt
(`GET /repos/docker/docker-agent/actions/runs/{run_id}/attempts/{run_attempt}/jobs?per_page=100`).
Inspect every failed job in `gate.needs` (excluding the `gate` aggregator itself):

- **For Go test jobs (`test-linux`, `test-windows`):**
  - Check which step failed (`Build`, `Test`, `Test binary`, etc.).
  - Fetch the failed job's log via the jobs log API
    (`GET /repos/docker/docker-agent/actions/jobs/{job_id}/logs`; with `gh api`, pass
    `--allow-escape-sequences` because Go test logs carry ANSI escapes). This endpoint
    is pinned directly to the selected attempt's `job_id`. Strip ANSI codes and log
    timestamp prefixes, then extract:
    - failed **top-level** test names (`--- FAIL: TestName` with no `/`),
    - failing subtests and package paths (`FAIL <pkg>`) where visible, and
    - failure mode clues (`WARNING: DATA RACE`, `panic: test timed out` /
      `test timed out after`, build/compile errors, or `Test binary` failure).
  - **Optional `go-test-<job>` artifact (`go-test.json`) — verify attempt provenance
    first:** `test-linux` and `test-windows` upload `go-test-<job>` (`go-test.json`,
    a raw `go test -json` stream with `(Package, Test, Action)` records, 14-day
    retention). However, GitHub's run artifacts API returns identically named
    artifacts from **all attempts** of the same workflow run and does **not** include
    a `run_attempt` field in artifact metadata. Only use a `go-test-<job>` artifact
    when you can unambiguously bind it to the selected failed job and attempt:
    - the artifact is not expired,
    - its `created_at` / `updated_at` timestamp falls uniquely within the selected
      failed job's execution window (`started_at`..`completed_at`, matching its
      `Upload test report` step and overlapping no other attempt's job window for the
      same job name), and
    - where the job log is also available, failing test names in `go-test.json` agree
      with the selected job's log.
    If multiple artifacts match, timestamps are ambiguous, or attempt provenance
    cannot be verified, **ignore the artifact** and rely on the selected job's log.
- **For non-test jobs (`lint`, `cross-compile`, `typescript`, `licenses`, `image`,
  `changes`):**
  - Inspect failed step name(s) and available job logs to summarize the concrete check
    that failed (for example `golangci-lint`, `Project cops`,
    `Check generated TypeScript SDK`, `Workflow invariants`), linking the job URL.

### 3. Correlate exact test identifiers with open `flaky-test` issues

Fetch **all open issues** with the `flaky-test` label (paginated; do not rely on a
single 30-item or 100-item page). Compare extracted failed test identifiers against
those issues using the existing reporter format from `scripts/ci-report-failures.sh`:

1. **Automated test-level reporter keys (primary check):**
   - `scripts/ci-report-failures.sh` embeds
     `<!-- ci-main-failure-key: test:<sha256> -->` in automated issue bodies, where
     `<sha256>` is the lowercase hex SHA-256 of the **top-level Go test name alone**
     (without package path and without `/subtest` suffix):
     `printf '%s' "$top_level_test_name" | shasum -a 256 | cut -d' ' -f1`.
   - Compute `sha256` for each extracted top-level failing test name and match against
     that marker in open `flaky-test` issues.
2. **Account for the reporter's three known limitations:**
   - **Test name hashed without package:** because the reporter hashes only the
     top-level test name, two different packages can collide on a generic name (e.g.
     `TestNew`, `TestRun`). Whenever package or file context is available from both
     the PR failure (`go-test.json` / log) and the issue body/excerpts, verify that
     they refer to the **same package/test**. If the package clearly differs, do
     **not** treat it as a match (classify as unmatched and optionally note the
     same-name collision). If package context is missing on either side, explicitly
     qualify the match as **name-only (package unverified)**.
   - **Manual issues may lack reporter keys:** maintainers sometimes file `flaky-test`
     issues manually without `<!-- ci-main-failure-key: ... -->`. If no reporter key
     matches, check open `flaky-test` issues without a reporter key for an **exact**
     test identifier match (exact top-level test name, or exact package + test name in
     title or body), applying the same package-collision check. Never fuzzy-match on
     partial keywords or unrelated substrings.
   - **Job-level keys are too coarse:** issues carrying
     `<!-- ci-main-failure-key: job:<job_name> -->` (created when a `main` job failed
     with 0 or >10 extracted top-level tests) are **too coarse** to correlate a PR
     failure as a known flake. Never count a `job:<job_name>` issue as a known-flaky
     match.
3. **Handle unavailable or incomplete evidence conservatively:**
   - If logs or artifacts are expired, inaccessible, truncated, or contain no
     parseable test identifiers (e.g. runner crash, package build error, timeout
     without `--- FAIL:` lines, or >10 failing tests without clear attribution),
     classify the job failure as **unmatched / inconclusive** and explicitly state
     what evidence was missing or incomplete. Never guess a flaky match.

### 4. Classify findings, preserve epistemic guardrails, and comment on the PR

Separate every failed job/test into clear buckets:

- **Matches open `flaky-test` issue(s):** failed test(s) whose exact identifier
  matched an open `flaky-test` issue (link the failed job URL and the open issue `#N`,
  noting package-verified vs. name-only / manual-issue match).
- **Unmatched failures:** failed jobs, non-test checks, unmatched test failures, or
  jobs with unavailable/incomplete evidence (link the failed job URL, failed step, and
  failing test identifiers or missing-evidence note).
- **Mixed outcomes:** when a run has *both* known-flaky matches and unmatched
  failures, list both sections distinctly so neither hides the other.

**Mandatory guardrails:**

- **Never** present a `flaky-test` match as proof that the PR did not cause or worsen
  the failure (use calibrated wording such as "matches open `flaky-test` issue #N;
  this may be a known flake, though it does not rule out a regression in this PR").
- **Never** claim an unmatched failure was caused by the PR (use neutral wording such
  as "no matching open `flaky-test` issue was found; needs investigation").
- **Never** convert a PR to draft based solely on CI failures.
- **Never** invent or add a CI-failure label.

**PR comment & idempotency:**

Post the CI findings directly as a **comment on the PR** (not only in the local run
report), embedding:

```html
<!-- triage-prs:ci-failure head=<head_sha> run=<run_id> attempt=<run_attempt> -->
```

- **Exact-attempt gate:** if a comment authored by a **trusted triage identity** with
  the same `head=<head_sha>`, `run=<run_id>`, and `attempt=<run_attempt>` already
  exists, do not post again.
- **Same-head rerun deduplication:** if a prior trusted `triage-prs:ci-failure`
  comment already exists for the **same `head=<head_sha>`** (from an earlier run or
  attempt), only post a new comment if the substantive findings changed (different
  failed jobs/tests, newly matched/unmatched flaky issues, or newly available
  evidence). If the findings are substantively identical, skip posting to avoid rerun
  spam.
- **Pre-write revalidation:** immediately before posting, refresh live
  `state == OPEN`, `headRefOid`, live `ci / gate` run/attempt status, and live
  comments; abort if the PR closed/merged, a new commit was pushed, a new rerun
  started, or a duplicate trusted `triage-prs:ci-failure` comment already appeared.

Example CI findings comment (mixed failure):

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

## Rule 7 — Gentle reminder on draft PRs after changes-requested review

Contributors sometimes move a PR to draft while addressing review feedback, push
fixes, and forget to click **Ready for review** afterward.

**Trigger (all conditions must hold, using live review and paginated timeline data):**

1. **Draft PR:** live `isDraft == true`.
2. **Active changes-requested review cycle:** live reviews show at least one reviewer
   whose latest decisive review state (`CHANGES_REQUESTED` / `APPROVED` / `DISMISSED`)
   is still **`CHANGES_REQUESTED`**. Let `T_review` be the `submittedAt` timestamp
   of the latest outstanding `CHANGES_REQUESTED` review and `R_id` be its review ID.
3. **Contributor pushed the current head after the review (verified terminal
   server-side push evidence):**
   GitHub GraphQL `Commit.pushedDate` is unsupported (returns `null`),
   `PullRequestCommit` exposes no push timestamp, and REST timeline `committed`
   entries have `created_at: null`. **Never** substitute an ancestor push/force-push
   timestamp, Git commit `authoredDate`/`committedDate` (which can be backdated or
   preserved across rebases), or the PR's `updatedAt` (which changes on comments,
   labels, or edits). Instead, derive `T_push` strictly from the **terminal**
   server-side event that established the current live `headRefOid` after `T_review`:
   - a `HeadRefForcePushedEvent` on the PR timeline with `createdAt > T_review` whose
     **`afterCommit.oid == headRefOid`** (exact match to the live head — never an
     earlier force-push to an ancestor commit), **or**
   - a matching `PushEvent` on the PR's head repository
     (`GET /repos/{head_owner}/{head_repo}/events`, paginated within GitHub's events
     window) matching the exact head repository (`headRepository`), exact branch ref
     (`payload.ref == "refs/heads/<headRefName>"`), and **`payload.head == headRefOid`**
     (when following a multi-push chain after `T_review`, `T_push` must be the
     `created_at` of the terminal `PushEvent` whose `payload.head == headRefOid`,
     never an earlier event in the chain), with `created_at > T_review`.
   Also confirm `headRefOid` differs from the reviewed commit SHA (`review.commit.oid`)
   or a `HeadRefForcePushedEvent` with `afterCommit.oid == headRefOid` occurred after
   `T_review`. If no terminal server-side push event for the current `headRefOid` is
   visible (for example, only an ancestor force-push is present, the latest push has
   not yet appeared in GitHub's Events API or aged out, or the head repository is
   inaccessible), **abstain**.
4. **Short settling period elapsed:** at least **15 minutes** have passed since
   `T_push`, and no `ci` workflow run/attempt for the current `headRefOid` is
   currently active (`queued`, `in_progress`, `waiting`, `pending`, `requested`).
5. **No blockers, WIP signals, or intentional re-draft after latest push:**
   - **Skip** if the PR has any of: `status/blocked`, `status/in-progress`,
     `status/needs-design`, `status/needs-rebase`, or `status/needs-signed-commits`
     (including labels being added in this run).
   - **Skip** if the PR currently has `CONFLICTING` or `UNKNOWN` mergeability, or any
     unverified/invalid commits (or incomplete commit pagination).
   - **Skip** if the PR title signals intentional draft/WIP status (e.g. `WIP`,
     `[WIP]`, `DO NOT MERGE`, `[DNM]`) or recent author comments after `T_push`
     explicitly indicate work is still in progress.
   - **Skip** if live timeline events show a `ConvertToDraftEvent` at or after
     `T_push` (intentional re-draft after the latest push). If timeline events cannot
     be fetched completely, **abstain**.
6. **CI state check:**
   - **Skip** if the current `headRefOid` has an active CI run/rerun or any
     **unmatched, mixed, or inconclusive** `ci / gate` failure (Rule 6 reports those
     findings instead).
   - **Known-flaky CI alone need not suppress the reminder:** if `ci / gate` failed
     *only* on tests with verified matches to open `flaky-test` issues (no unmatched
     failures, no package collisions, and complete evidence), the reminder may still
     be posted — **but it must never imply CI is green**.
   - If CI has not run yet (e.g. fork PR awaiting workflow approval) or passed, the
     reminder may be posted without implying CI is green unless `ci / gate` actually
     passed.
7. **Deduplicate per review cycle:**
   - Check live PR comments authored by a **trusted triage identity** for
     `<!-- triage-prs:draft-ready-reminder ... -->`.
   - **Skip** if a trusted comment with
     `<!-- triage-prs:draft-ready-reminder review=<R_id> -->` already exists, **or**
     if any trusted `triage-prs:draft-ready-reminder` comment was already posted at or
     after `T_review` (this prevents re-reminding if a newer `CHANGES_REQUESTED`
     review is approved and an older one remains).
   - Additional pushes within the same review cycle must **not** trigger another
     reminder; a new reminder is only eligible after a new `CHANGES_REQUESTED` review
     starts a new cycle and the contributor pushes again.

**Action:**

- Immediately before posting, revalidate live `state == OPEN`, `isDraft == true`,
  `headRefOid`, live `labels`, live reviews, live timeline (no new
  `ConvertToDraftEvent` or `ReadyForReviewEvent`), live CI status, and live comments
  (no duplicate trusted `triage-prs:draft-ready-reminder` comment); abort if any
  predicate changed.
- Post **one** gentle, non-pushy reminder comment embedding
  `<!-- triage-prs:draft-ready-reminder review=<R_id> -->`.
- **Never automatically mark the PR ready for review.** Leave that action to the
  author.

Example reminder (when `ci / gate` passed):

> 👋 It looks like you pushed updates since the last review requesting changes, and
> this PR is still in draft. Whenever you're ready for another look, feel free to
> click **Ready for review** — or ignore this note if you're still working on it.
>
> <!-- triage-prs:draft-ready-reminder review=<review_id> -->

If `ci / gate` failed only on test(s) matching open `flaky-test` issue(s), add a
brief caveat so the comment never implies CI is green — for example: *"Note: `ci / gate`
is not green on the current head (the failure matches open `flaky-test` issue #1234 —
see the CI note for details)."*

## Execution order

Identify the trusted triage actor once at run start, then process in-scope PRs in a
read-wait-decide-revalidate-write flow:

1. **Read** live PR fields (paginating commits, files, labels, comments with authors,
   reviews, timeline events with actors, head-repo push events for Rule 7, and CI
   run/attempt jobs as needed) plus the run-wide paginated list of open `flaky-test`
   issues if any PR needs CI correlation.
2. **Wait for active CI reruns (bounded):** for any PR with an active `ci` run or
   rerun on `headRefOid`, finish reading/evaluating non-waiting PRs first, then poll
   up to the bounded wait budget and re-read live `headRefOid` and the completed
   attempt (deferring Rule 6 only if still active when the wait budget expires).
3. **Decide** all mutations in memory across Rules 1–7:
   - Rule 1: missing `kind/*` and/or `area/*` to add (or `status/needs-triage` if
     genuinely ambiguous).
   - Rules 2 & 3: `status/needs-rebase` add/remove, draft eligibility, and conflict
     comment needed?
   - Rules 4 & 5: `status/needs-signed-commits` add/remove, draft eligibility, and
     signed-commits comment needed?
   - Rule 6: `ci / gate` state for current `headRefOid` and latest applicable attempt;
     flaky-test correlation; CI findings comment needed?
   - Rule 7: draft ready-for-review reminder eligible and not yet sent for the
     current review cycle?
4. **Write with per-mutation pre-write revalidation (in safe order):** immediately
   before **each** dependent mutation, re-read live `state == OPEN` (abort all writes
   if closed/merged), `headRefOid`, and the mutable predicates specific to that write
   (live `labels`, `isDraft`, `mergeable`, commit signatures if head changed,
   timeline, reviews, comments, and CI run/attempt state as applicable). Skip or
   recompute any write whose predicates changed:
   - For clearances (Rules 3 and 5): revalidate live predicates and apply targeted
     label removal first, then confirm the newly created `UnlabeledEvent` `U_new` on
     the timeline with no intervening `UnlabeledEvent` for that status label between
     the chosen current-episode comment (strictly after `U_last`) and `U_new`, and
     (if such an editable comment exists and live `state == OPEN`) silently append
     the durable `-resolved` marker referencing `event=<U_new.id>` in place (never
     edit comments at or before `U_last`, and never combine add and remove mutations
     into a single aliased GraphQL request).
   - Incremental label additions (one additive call; never full label replacement).
   - At most one draft conversion (only if `isDraft == false`, triggered by Rule 2
     and/or Rule 4 — never CI — and allowed by the no-re-draft guard).
   - At most one **combined** blocker comment (if Rule 2 and/or Rule 4 need a
     comment), at most one CI findings comment (Rule 6), and at most one draft
     ready-for-review reminder (Rule 7).
   - Skip every PR that needs nothing.

## Report

After the run, output a concise summary of what was evaluated and what changed:

- Scope used (`updated within <timeframe>` or `all open PRs`) and count of open PRs
  inspected.
- PRs newly labeled, with the `area/*` / `kind/*` (or `status/needs-triage`) added.
- PRs flagged `status/needs-rebase` and/or `status/needs-signed-commits` (noting
  whether drafted, label-only partial recovery, skipped re-draft after author
  ready-for-review, manually removed status labels left alone on unresolved episodes,
  and unverified commit SHAs).
- PRs cleared of `status/needs-rebase` and/or `status/needs-signed-commits`.
- PRs with `ci / gate` findings posted (grouping known-flaky matches with issue links,
  unmatched failures, mixed failures, and any unavailable/incomplete evidence), plus
  PRs deferred because an active rerun did not finish within the bounded wait budget.
- Draft PRs sent a ready-for-review reminder (and notable skips, e.g. still settling,
  intentionally re-drafted, or unverified push timing).
- PRs skipped or abstained due to `UNKNOWN` mergeability, truncated/unavailable data,
  pre-write freshness changes, or ambiguous `kind/*` / `area/*`.

If nothing changed, say so explicitly — for an idempotent run over already-triaged
PRs, "no changes" is the expected and correct outcome.

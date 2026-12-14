---
title: "Background Jobs Tool"
description: "Run and manage long-running shell commands."
keywords: docker agent, ai agents, tools, toolsets, background jobs, shell
linkTitle: "Background Jobs"
weight: 21
canonical: https://docs.docker.com/ai/docker-agent/tools/background-jobs/
---

## Overview

The `background_jobs` toolset starts shell commands that should keep running while the agent continues with other work, such as local servers, file watchers, long builds, or test suites. It returns a job ID immediately, captures combined stdout/stderr up to 10 MB per job, and terminates all running jobs when the agent session ends.

Use the [`shell`](../shell/index.md) toolset for short synchronous commands. Add both toolsets when an agent needs both synchronous commands and long-running processes.

## Configuration

```yaml
toolsets:
  - type: shell
  - type: background_jobs
```

### Options

| Property       | Type    | Description                                                                                                                                          |
| -------------- | ------- | ---------------------------------------------------------------------------------------------------------------------------------------------------- |
| `env`    | object  | Environment variables to set for all background job commands.                                                                                        |
| `recall` | boolean | Let `run_background_job` expose a `recall` parameter so jobs can steer the agent when they finish (see [Background job recall](#background-job-recall)). Default `false`. |

### Required finite work

Set `required: true` on a `run_background_job` call when a finite build or test
must resolve before the turn completes. `completion_timeout` sets a deadline in
seconds from job creation (default: 600). It requires `required: true`.

```json
{"cmd":"go test ./...","required":true,"completion_timeout":300}
```

The native runtime waits at the normal completion boundary, then injects the
terminal job output for another model step. Failed or stopped jobs are terminal
results, not successful validation. A deadline ends the stream with an error;
user cancellation still ends the turn immediately. Neither event automatically
kills the process: use `stop_background_job` or close the owning toolset to stop
it. Servers and watchers should leave `required` unset.

This is opt-in and in-memory. It only enforces jobs explicitly registered by a
tool, does not prove every necessary test was requested, and does not survive a
runtime restart. Hosts without required-work support reject such calls before
starting a process. It does not retract draft text already streamed by a model
or replace the host's terminal stream status.

### Custom Environment Variables

```yaml
toolsets:
  - type: background_jobs
    env:
      MY_VAR: "value"
      PATH: "${env.PATH}:/custom/bin"
```

### Background job recall

Set `recall: true` to let the `run_background_job` tool expose a `recall` boolean parameter:

```yaml
toolsets:
  - type: background_jobs
    recall: true
```

When the agent starts a background job with `recall: true`, Docker Agent sends a steering message back into the running agent loop after the job finishes. The message contains a short completion sentence and the job output, so the agent can react without polling `view_background_job`.

Use recall for finite background work where completion matters (for example, a long build or test suite). Avoid it for servers and watchers that are expected to run until stopped. See [`examples/shell_recall.yaml`](https://github.com/docker/docker-agent/blob/main/examples/shell_recall.yaml) for a complete configuration.

## Available Tools

The background jobs toolset exposes five tools:

| Tool Name              | Description                                                                                    |
| ---------------------- | ---------------------------------------------------------------------------------------------- |
| `run_background_job`   | Start a command asynchronously and return a job ID immediately. Use for servers/watchers/etc. |
| `list_background_jobs` | List all background jobs with their status, runtime, and metadata.                             |
| `view_background_job`  | View the buffered output and status of a specific background job by ID.                        |
| `stop_background_job`  | Stop a running background job. Child processes are terminated too.                             |
| `wait_background_job`  | Block until a job finishes and return its exit code and output. Safe on already-finished jobs. |

### `run_background_job` parameters

| Parameter | Type    | Required | Description                                                                                                                                 |
| --------- | ------- | -------- | ------------------------------------------------------------------------------------------------------------------------------------------- |
| `cmd`     | string  | ✓        | The shell command to execute in the background.                                                                                             |
| `cwd`     | string  | ✗        | Working directory to run the command in (default: `.`).                                                                                     |
| `required` | boolean | ✗ | Register finite work that gates normal turn completion. Default `false`. |
| `completion_timeout` | integer | ✗ | Required-work deadline in seconds from job creation; default `600`. Requires `required: true`. |
| `recall`  | boolean | ✗        | Only available when the `background_jobs` toolset has `recall: true`. When true, send a steering message with the job output when it finishes. |

`view_background_job` and `stop_background_job` each take a single required `job_id` string returned by `run_background_job` or `list_background_jobs`.

### `wait_background_job` parameters

| Parameter | Type    | Required | Description                                                                                                    |
| --------- | ------- | -------- | -------------------------------------------------------------------------------------------------------------- |
| `job_id`  | string  | ✓        | Job ID returned by `run_background_job` or `list_background_jobs`.                                             |
| `timeout` | integer | ✗        | Maximum seconds to wait (default: `60`). If the job is still running when the limit fires, the tool returns the current output with a notice and the job continues in the background. |

> [!WARNING]
> **Safety**
>
> Background jobs run shell commands with the same access as the agent process. Stop servers and watchers when they are no longer needed, and use [Sandbox Mode](../../configuration/sandbox/index.md) for additional isolation.

### Command classification

The `cmd` passed to `run_background_job` goes through the same [command classification](../shell/index.md#command-classification) as the `shell` tool: it is labelled `safe`, `destructive` (with a `blast_radius`) or `unknown`, and the session's [safety mode](../../configuration/permissions/index.md#safety-modes) decides whether to run, ask or deny. A destructive command cannot bypass its confirmation badge by being started in the background. Most long-running commands (`npm run dev`, `go run .`, `docker compose up`) are `unknown` and prompt under `strict` / `balanced`.

The interactive "always allow" decision grants the first word of the command (e.g. `run_background_job:cmd=npm*`), scoped to this tool — it does not cover the same command run through `shell`, and vice versa.

# AG-UI demo page

A one-file web page that chats with a Docker Agent agent through the
[AG-UI protocol](https://docs.ag-ui.com), to try `docker agent serve ag-ui`
without writing a client. The conversation is on the left; the shared state
and the raw AG-UI events are on the right.

The page uses the official TypeScript client (`@ag-ui/client`, loaded from
[esm.sh](https://esm.sh), so it needs Internet access): the same client checks
the event sequence the server sends.

## Files

- `index.html`: the page. No build step, no dependency to install.
- `replay/`: scripted replays of frontend tool runs, attachments, shared
  state and protocol conformance through the same client, see
  [Replay through `@ag-ui/client`](#replay-through-ag-uiclient).
- `agent.yaml`: the agent served to the page. It is not in the repository
  (`agent.yaml` files are git-ignored): create it as shown below.

## Prepare the agent

Create `examples/ag-ui/agent.yaml`. This small team (an assistant and a poet)
produces every kind of event the server sends: text, reasoning, tool calls
and steps. Its instruction also uses the frontend tools the page offers.

```yaml
models:
  main:
    provider: anthropic        # or openai, google, dmr...
    model: claude-haiku-5-5    # a model of this provider
    thinking_budget: low       # remove it if the model has no reasoning

agents:
  root:
    model: main
    description: Assistant of the AG-UI demo page
    instruction: |
      You are a concise assistant answering in a web chat.
      Use the think tool before answering a question that needs several steps.
      Hand every request for a poem, a haiku or a rhyme to the poet, then give
      its text to the user unchanged.
      To book something, call get_browser_context for the user's time zone,
      ask for the date with pick_date, and call confirm before booking.
    sub_agents: [poet]
    toolsets:
      - type: think

  poet:
    model: main
    description: Writes short poems and haikus
    instruction: |
      You write short poems. Answer with the poem only, six lines at most.
```

Pick the `provider` and `model` you have access to, and set the matching API
key in the environment (`ANTHROPIC_API_KEY`, `OPENAI_API_KEY`,
`GOOGLE_API_KEY`...). The [providers guide](../../docs/providers/) lists them.

## Run it

From the root of the repository, build the binary first: the `docker agent`
plugin installed with Docker may not have `serve ag-ui` yet (it then fails
with `unknown flag: --cors-origin`).

```console
$ task build
```

Then, with the API key of your provider set:

```console
# Terminal 1: the agent, as an AG-UI server
$ ./bin/docker-agent serve ag-ui examples/ag-ui/agent.yaml \
    --cors-origin http://127.0.0.1:8000
Listening on 127.0.0.1:8084
AG-UI endpoint: http://127.0.0.1:8084/ag-ui
Tool safety policy: restricted (source: serve default)

# Terminal 2: the page
$ python3 -m http.server 8000 --bind 127.0.0.1 --directory examples/ag-ui
```

Open <http://127.0.0.1:8000/>.

`--cors-origin` must be the origin shown in the browser's address bar. The
page cannot be opened as a file (`file://`): the server would refuse its
requests.

## What to try

| Try this | What you see |
|----------|--------------|
| Say hello | `TEXT_MESSAGE_START` / `CONTENT` / `END`: the answer is streamed. `RUN_STARTED` declares `protocolVersion: "1.0"`, and the log shows the token usage `RUN_FINISHED` carries. |
| Ask "What language and time zone am I in?" | The page sends them in `context` with every run: the agent answers without calling a tool. |
| Ask something that needs several steps | A collapsed **Reasoning** block (`REASONING_*`) and a `think` tool call (`TOOL_CALL_*`). |
| "Write a haiku about containers" | A `transfer_task` tool call, then `STEP_STARTED` / `STEP_FINISHED` around the poet's answer. |
| With **Frontend tools** checked, "Book me a table for dinner" | The page offers `pick_date`, `confirm` and `get_browser_context` in `tools`. The run ends with `RUN_FINISHED` and `pendingToolCallIds`: the page answers `get_browser_context` itself, shows a date picker and Yes/No buttons, then sends the results in the next run, which the agent continues. |
| **Attach** an image and ask "What is in this picture?" | The image is sent inline, as an AG-UI 1.0 `image` part with a base64 `data` source. The model must accept images (`claude-haiku-5-5` does). PDFs, text files, audio and video go the same way, as `document`, `audio` and `video` parts. |
| Attach a file the model can't use, such as a `.bin` file or a corrupted `.png` | The run goes on: the model gets a placeholder, and the page shows the `docker-agent.warning` the server sends (`CUSTOM` event). |
| Ignore the date picker and send a new message | The server gives the call the error result `the application did not answer this tool call` (`TOOL_CALL_RESULT` at the start of the run). |
| Ask for a long text, then **Stop** | The client closes the connection, which cancels the run on the server. |
| Reload the page and ask "what did I say before?" | The thread ID is kept, and the conversation is stored on the server: the agent remembers. |
| **New thread** | A fresh conversation, in a new server-side session. |
| Open the page in two tabs with the same thread ID and send in both | The second run is refused with `409`: one run at a time per thread. |
| Stop the server, restart it, send a message | The thread survives the restart. |
| Start the server with a wrong API key, send a message | The run ends with `RUN_ERROR` and its `code`. Fix the key, restart, press **Retry**: the same prompt is submitted again. |
| Start the server with `--auth-token secret` | Requests fail with `401` until the token is typed in the page. |
| Start the server with `--shared-state`, then "Plan a weekend in Lyon in the shared state" | The agent calls `set_shared_state` or `update_shared_state`: a `STATE_SNAPSHOT` or `STATE_DELTA` comes before the call's result, and the **Shared state** panel shows the new value. Edit the JSON yourself, then ask "What is in the plan?": every run sends the state, and the agent sees your edit. |
| Set a shared state on a server started without `--shared-state` | The run goes on with a `docker-agent.warning`: the state was not given to the agent. |

**Retry** sends the same messages again. The server accepts it when the last
run stored no output, and answers `400` (`no new user message for this thread`)
otherwise: send a new message instead.

Tools run on the server under the `restricted` safety policy unless `--safety`
says otherwise. The guide has the details:
[AG-UI Protocol](../../docs/features/ag-ui/index.md).

Frontend tools go to the root agent only: the poet, reached through
`transfer_task`, doesn't get them. The guide covers the details:
[Frontend tools](../../docs/features/ag-ui/index.md#frontend-tools).

## Replay through `@ag-ui/client`

The scripts in `replay/` run through `@ag-ui/client`, pinned to 1.0.5 with a
lockfile, against a test server whose model is scripted: no API key needed.
Each one exits non-zero on the first failed assertion.

- `replay.mjs` replays frontend tool runs. It checks what the client derives
  from the stream: pending calls, the call ID reused over rounds and turns,
  the final text, a refused history-only run.
- `attachments.mjs` sends a prompt with a text part, an inline image and an
  image URL, built with `agent.addMessage`. It checks the answer, the warning
  for the URL (the server never fetches URLs), and that a second run, which
  sends the whole history again, gets no warning: the server stores a
  message's attachments once and reuses them.
- `state.mjs` runs a server started with `--shared-state`. It checks that the
  client's reducer applies every `STATE_DELTA` and `STATE_SNAPSHOT` without a
  warning and ends up with the state the server holds, snapshot fallbacks
  included, that a second run carries the state the application changed
  with `setState`, and that after `setState(null)`, on a run and on a resume
  approved in the replay, the first change comes as a `STATE_SNAPSHOT`.
- `conformance.mjs` runs one turn with a `context` entry. It checks that the
  client accepts the server's `RUN_STARTED.protocolVersion` without a warning
  and reads the token usage from `RUN_FINISHED`.
- `patch-cases.mjs` applies the JSON Patch cases of
  `pkg/jsonpatch/testdata/cases.json` as the client's reducer does
  (`fast-json-patch`), and prints what the client ends up with. Its output is
  committed as `pkg/jsonpatch/testdata/client.json`: `TestClientAgreement`
  checks that every patch the server applies gives the client the same state.
  Regenerate it after adding cases:

  ```console
  $ cd examples/ag-ui/replay
  $ node patch-cases.mjs ../../../pkg/jsonpatch/testdata/cases.json > ../../../pkg/jsonpatch/testdata/client.json
  ```

They are run by hand, not in CI:

```console
$ npm ci --prefix examples/ag-ui/replay
$ AGUI_TS_REPLAY=1 go test -run TestTSReplay ./pkg/agui/
```

`TestTSReplay`, `TestTSReplayAttachments`, `TestTSReplayState` and
`TestTSReplayConformance` (`pkg/agui/ts_replay_test.go`) start the server,
run the scripts with `node` and check what the model got: the image as a
document of the prompt, before and after the second run, the state the client
sent and ended up with, and the context entry.

## Without a browser

```console
$ curl -N http://127.0.0.1:8084/ag-ui \
    -H 'Content-Type: application/json' \
    -d '{"threadId":"demo","runId":"run-1","messages":[{"id":"m1","role":"user","content":"Hello"}]}'
```

## Troubleshooting

- **`Request failed: Failed to fetch`**: the server is not running, the
  endpoint is wrong, or `--cors-origin` does not match the page's origin
  (`http://localhost:8000` and `http://127.0.0.1:8000` are different origins).
- **The page stays empty**: the browser could not load the client from
  esm.sh. Check the browser console.

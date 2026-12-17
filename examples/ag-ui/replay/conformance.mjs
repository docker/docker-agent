// Replays a run through @ag-ui/client against the server at argv[2]: the
// client accepts the server's version declaration without a warning, reads
// the token usage from RUN_FINISHED, and sends a context the model receives.
import assert from "node:assert/strict";
import { HttpAgent } from "@ag-ui/client";

// The client reports a version it does not accept with console.warn.
const warned = [];
console.warn = (...args) => warned.push(args.join(" "));

const url = process.argv[2];
const agent = new HttpAgent({ url, threadId: "thread-conformance" });

let started;
let finished;
agent.addMessage({ id: "u1", role: "user", content: "Hello" });
await agent.runAgent({ runId: "run-1", context: [{ description: "Locale", value: "fr-FR" }] }, {
  onRunErrorEvent: ({ event }) => assert.fail(event.message),
  onRunStartedEvent: ({ event }) => { started = event; },
  onRunFinishedEvent: ({ event }) => { finished = event; },
});

assert.equal(started.protocolVersion, "1.0");
assert.deepEqual(finished.usage, [{ provider: "test", model: "mock-model", inputTokens: 3, outputTokens: 7, totalTokens: 10 }]);
assert.deepEqual(warned, [], "the client accepts the version declaration");
console.log(JSON.stringify(finished.usage));

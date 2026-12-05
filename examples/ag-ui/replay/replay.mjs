// Replays frontend tool runs through @ag-ui/client against the server at argv[2].
import assert from "node:assert/strict";
import { HttpAgent } from "@ag-ui/client";

const url = process.argv[2];
const tools = [{ name: "pick_date", description: "Ask the user for a date", parameters: { type: "object", properties: {} } }];
const agent = new HttpAgent({ url, threadId: "thread-ts" });
agent.messages = [{ id: "u1", role: "user", content: "Book" }];

async function run(runId) {
  const out = { pending: [], text: "", outcome: undefined };
  await agent.runAgent({ runId, tools }, {
    onRunFinishedEvent: ({ outcome, pendingToolCallIds }) => {
      out.outcome = outcome;
      out.pending = pendingToolCallIds ?? [];
    },
    onRunErrorEvent: ({ event }) => assert.fail(`${runId}: ${event.message}`),
    onTextMessageContentEvent: ({ event }) => { out.text += event.delta; },
  });
  return out;
}

function answer(ids, content) {
  for (const id of ids) agent.messages.push({ id: `${id}-answer`, role: "tool", toolCallId: id, content });
}

// The call is left to the client, then answered in the next run.
const first = await run("run-1");
assert.deepEqual(first.pending, ["c1"]);
const call = agent.messages.find((m) => m.role === "assistant" && m.toolCalls?.some((c) => c.id === "c1"));
assert.ok(call, "the client keeps the pending call");
answer(first.pending, "2026-12-25");

// The model reuses its call ID: the client gets a distinct wire ID.
const second = await run("run-2");
assert.deepEqual(second.pending, ["c1-2"]);
answer(second.pending, "2026-12-26");

const third = await run("run-3");
assert.deepEqual(third.pending, []);
assert.equal(third.text, "Booked");

// Nothing left to answer: a history-only run is refused.
await assert.rejects(run("run-4"));

// A new turn reuses the call ID again.
agent.messages.push({ id: "u2", role: "user", content: "Again" });
const fourth = await run("run-5");
assert.deepEqual(fourth.pending, ["c1-3"]);
answer(fourth.pending, "2026-12-27");
const fifth = await run("run-6");
assert.deepEqual(fifth.pending, []);
assert.equal(fifth.text, "Done");
console.log("ok");

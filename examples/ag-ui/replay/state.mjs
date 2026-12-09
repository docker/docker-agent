// Replays shared state runs through @ag-ui/client against the server at argv[2]
// (started with --shared-state). The client's reducer must end up with the
// state the server holds, deltas and snapshot fallbacks included.
import assert from "node:assert/strict";
import { HttpAgent } from "@ag-ui/client";

// The reducer reports a patch it cannot apply with console.warn, and goes on.
const warned = [];
console.warn = (...args) => warned.push(args.join(" "));

const url = process.argv[2];
const agent = new HttpAgent({ url, threadId: "thread-state", initialState: { plan: { steps: [] } } });

async function run(runId) {
  const out = { kinds: [] };
  await agent.runAgent({ runId }, {
    onRunErrorEvent: ({ event }) => assert.fail(`${runId}: ${event.message}`),
    onEvent: ({ event }) => { if (event.type.startsWith("STATE_")) out.kinds.push(event.type); },
  });
  return out;
}

agent.addMessage({ id: "u1", role: "user", content: "Plan it" });
const first = await run("run-1");
assert.deepEqual(first.kinds, ["STATE_DELTA", "STATE_SNAPSHOT", "STATE_SNAPSHOT", "STATE_DELTA"]);
assert.deepEqual(agent.state, { plan: { steps: [{ title: "Draft", done: true }] }, note: null, count: 2 });

// The application changes the state between runs: the next input carries it.
agent.setState({ ...agent.state, user: "edit" });
agent.addMessage({ id: "u2", role: "user", content: "Hand it over" });
const second = await run("run-2");
assert.deepEqual(second.kinds, ["STATE_DELTA"]);
assert.deepEqual(agent.state, { plan: { steps: [{ title: "Draft", done: true }] }, note: null, count: 2, owner: "edit" });

assert.deepEqual(warned, [], "every patch applied on the client");
console.log(JSON.stringify(agent.state));

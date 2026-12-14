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

async function run(runId, params = {}) {
  const out = { kinds: [] };
  await agent.runAgent({ runId, ...params }, {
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

// setState(null): the reducer starts from null, which no delta patches. The
// server reads null as {} and streams its first change as a snapshot.
agent.setState(null);
agent.addMessage({ id: "u3", role: "user", content: "Start over" });
const third = await run("run-3");
assert.deepEqual(third.kinds, ["STATE_SNAPSHOT"]);
assert.deepEqual(agent.state, { x: 1 });
assert.equal(agent.pendingInterrupts.length, 1);

// The same on a resume: the application sets null while the run is paused.
const resume = agent.pendingInterrupts.map((i) => ({ interruptId: i.id, status: "resolved", payload: { decision: "approve" } }));
agent.setState(null);
const fourth = await run("run-4", { resume });
assert.deepEqual(fourth.kinds, ["STATE_SNAPSHOT", "STATE_DELTA"]);
assert.deepEqual(agent.state, { y: 2, z: 3 });

assert.deepEqual(warned, [], "every patch applied on the client");
console.log(JSON.stringify(agent.state));

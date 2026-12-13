// Sends a prompt with attachments through @ag-ui/client to the server at argv[2].
import assert from "node:assert/strict";
import { HttpAgent } from "@ag-ui/client";

// A 1x1 PNG.
const pixel = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==";

const url = process.argv[2];
const agent = new HttpAgent({ url, threadId: "thread-attachments" });

async function run(runId) {
  const out = { text: "", warnings: [] };
  await agent.runAgent({ runId }, {
    onRunErrorEvent: ({ event }) => assert.fail(`${runId}: ${event.message}`),
    onTextMessageContentEvent: ({ event }) => { out.text += event.delta; },
    onCustomEvent: ({ event }) => {
      if (event.name === "docker-agent.warning") out.warnings.push(event.value.message);
    },
  });
  return out;
}

// An inline image reaches the model; a URL is not fetched: the run goes on
// with a placeholder and a warning.
agent.addMessage({
  id: "u1",
  role: "user",
  content: [
    { type: "text", text: "What is this?" },
    { type: "image", source: { type: "data", value: pixel, mimeType: "image/png" } },
    { type: "image", source: { type: "url", value: "https://example.com/cat.png" } },
  ],
});
const first = await run("run-1");
assert.equal(first.text, "A red dot");
assert.deepEqual(first.warnings, ["messages[0].content[2]: image part skipped: URL sources are not fetched"]);

// The client sends the whole history again: the stored message is reused,
// not processed again.
agent.addMessage({ id: "u2", role: "user", content: "Thanks" });
const second = await run("run-2");
assert.equal(second.text, "You're welcome");
assert.deepEqual(second.warnings, []);
console.log("ok");

// Applies the JSON Patch cases of argv[2] as @ag-ui/client applies a
// STATE_DELTA, and prints what the client ends up with:
//
//   node patch-cases.mjs ../../../pkg/jsonpatch/testdata/cases.json > ../../../pkg/jsonpatch/testdata/client.json
import fs from "node:fs";
import jsonpatch from "fast-json-patch";

const cases = JSON.parse(fs.readFileSync(process.argv[2], "utf8"));
const results = cases.map(({ doc, patch }) => {
  try {
    const state = jsonpatch.applyPatch(structuredClone(doc), structuredClone(patch), true, false).newDocument;
    // A move from the root leaves a cycle, which no event can carry.
    return { ok: true, state: JSON.parse(JSON.stringify(state)) };
  } catch (e) {
    return { ok: false, error: e.name || "Error" };
  }
});
process.stdout.write(JSON.stringify(results, null, 1) + "\n");

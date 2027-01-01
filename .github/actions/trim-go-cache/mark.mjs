import { appendFile, mkdir } from 'node:fs/promises';
import { randomUUID } from 'node:crypto';
import { join } from 'node:path';

import { cacheRoot, run } from './go-cache.mjs';

try {
  const root = process.env.INPUT_PATH || '';
  const modRoot = process.env['INPUT_MOD-PATH'] || '';
  if (!root && !modRoot) {
    throw new Error('At least one of path or mod-path must be set');
  }
  const state = [];
  if (modRoot) {
    await mkdir(modRoot, { recursive: true });
    await cacheRoot(modRoot);
    state.push(`mod-root=${modRoot}`);
  }
  if (root) {
    await mkdir(root, { recursive: true });
    const marker = join(process.env.RUNNER_TEMP, `go-cache-${randomUUID()}`);
    console.log(JSON.stringify(await run('mark', root, { marker })));
    state.push(`cache-root=${root}`, `marker=${marker}`);
  }
  await appendFile(process.env.GITHUB_STATE, `${state.join('\n')}\n`);
} catch (error) {
  console.error(error);
  process.exitCode = 1;
}

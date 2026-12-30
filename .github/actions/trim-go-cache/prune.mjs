import { unlink } from 'node:fs/promises';

import { run } from './go-cache.mjs';

try {
  const root = process.env['STATE_cache-root'] || '';
  const marker = process.env.STATE_marker || '';
  const modRoot = process.env['STATE_mod-root'] || '';
  if (!root && !modRoot) {
    throw new Error('No cache-root or mod-root in action state');
  }
  if (root) {
    console.log(JSON.stringify(await run('prune', root, { marker })));
    await unlink(marker);
  }
  if (modRoot) {
    console.log(JSON.stringify(await run('prune-mod', modRoot)));
  }
} catch (error) {
  console.error(error);
  process.exitCode = 1;
}

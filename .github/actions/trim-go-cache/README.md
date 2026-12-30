# Trim Go caches

`setup-go` registers this action after `actions/cache`. Its post step therefore
runs first: it removes unused inherited build-cache entries and downloaded
module `.zip` / `.zip*.tmp` archives under `$GOMODCACHE/cache/download` before
the successful job saves its caches on `main`. PRs remain restore-only.

Go keeps unused build entries for five days, which accumulates obsolete package
variants across commits. Before the job, `mark` ages inherited entries by two
hours. Go refreshes last-use mtimes at most hourly, so this forces cache hits to
be marked. After the job, `prune` retains touched or newly written entries.

For the module cache, `prune-mod` removes downloaded `.zip` and `.zip*.tmp`
archives under `cache/download` while preserving `.ziphash`, `.mod`, `.info`,
`.lock`, `list`, and `sumdb/` metadata along with extracted module trees.

The directories must be private to the job and idle during mark/prune. Build
cache entries are opaque: no assumptions about archive contents or package
names. Invalid names and symlinks are ignored. A missed entry only causes a
later cache miss. Bump `build-cache-version` in `setup-go` to reset the build
cache independently of the module cache, or `cache-version` to reset the module
cache.

Test with `node --test .github/actions/trim-go-cache/go-cache.test.mjs`.

//go:build race && !js

package fzfalgo_test

// Smaller corpus under -race to avoid TSan blowup while still exercising all
// randomCorpus branches (long texts, medium texts, and invalid UTF-8).
const parityCorpusSize = 300

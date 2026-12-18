package completions

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFileCompletionLoads(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "sub", "dir"), 0o755))
	nested := filepath.Join("sub", "dir", "file")
	for _, file := range []string{"z", "a", nested, ".hidden"} {
		require.NoError(t, os.WriteFile(filepath.Join(root, file), nil, 0o600))
	}
	source := NewFileCompletionAt(ctx, root)
	loader := source.(AsyncLoader)
	initial := LoadFileItems(ctx, loader, false)
	require.Len(t, initial, 2)
	assert.Equal(t, "@a", initial[0].Value)
	assert.Equal(t, "z", initial[1].Label)

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	assert.Nil(t, LoadFileItems(cancelled, loader, true))
	full := <-loader.LoadItemsAsync(ctx)
	require.Len(t, full, 3)
	assert.Equal(t, nested, full[1].Label)

	require.NoError(t, os.WriteFile(filepath.Join(root, "later"), nil, 0o600))
	assert.Equal(t, full, source.Items())
	assert.Equal(t, full, <-loader.LoadInitialItemsAsync(ctx))
}

func TestFileCompletionRetriesFailedScan(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "missing")
	source := NewFileCompletionAt(t.Context(), root)
	assert.Nil(t, source.Items())
	require.NoError(t, os.Mkdir(root, 0o755))
	items := source.Items()
	require.NotNil(t, items)
	assert.Empty(t, items)
}

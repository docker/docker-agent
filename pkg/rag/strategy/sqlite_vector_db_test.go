//go:build !js

package strategy

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/rag/database"
)

func TestSQLiteVectorDBReopen(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name              string
		semantic, upgrade bool
		wantInput         string
	}{
		{name: "chunked"},
		{name: "semantic", semantic: true, wantInput: "summary"},
		{name: "legacy semantic", upgrade: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			file := filepath.Join(t.TempDir(), "index.db")
			// A chunked table has the same layout as a legacy semantic table.
			db, err := newSQLiteVectorDB(ctx, file, testVectorDimensions, "test", tc.semantic)
			require.NoError(t, err)
			meta := database.FileMetadata{SourcePath: testDocPath, FileHash: "v1"}
			require.NoError(t, db.ReplaceFileDocuments(ctx, meta, docsFor("text"), embeddingsFor(1), []string{"summary"}))
			require.NoError(t, db.Close())

			semantic := tc.semantic || tc.upgrade
			reopened, err := newSQLiteVectorDB(ctx, file, testVectorDimensions, "test", semantic)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reopened.Close()) })
			results, err := reopened.SearchSimilarVectors(ctx, embeddingsFor(1)[0], 1)
			require.NoError(t, err)
			require.Len(t, results, 1)
			assert.Equal(t, "text", results[0].Content)
			assert.Equal(t, tc.wantInput, results[0].EmbeddingInput)
			var hasInput bool
			require.NoError(t, reopened.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name = 'embedding_input')", reopened.chunksTable).Scan(&hasInput))
			assert.Equal(t, semantic, hasInput)
		})
	}
}

func TestSQLiteVectorDBConcurrentUpgrade(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "index.db")
	// Both connections observe the legacy schema before either can run ALTER.
	openLegacy := func() *sqliteVectorDB {
		db, err := newSQLiteVectorDB(ctx, file, testVectorDimensions, "test", false)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		present, err := db.hasEmbeddingInput(ctx)
		require.NoError(t, err)
		require.False(t, present)
		return db
	}
	a, b := openLegacy(), openLegacy()
	meta := database.FileMetadata{SourcePath: testDocPath, FileHash: "v1"}
	require.NoError(t, a.ReplaceFileDocuments(ctx, meta, docsFor("old"), embeddingsFor(1), []string{""}))
	results := make(chan error, 2)
	for _, db := range []*sqliteVectorDB{a, b} {
		go func() { results <- db.addEmbeddingInput(ctx) }()
	}
	require.NoError(t, errors.Join(<-results, <-results))
	for _, db := range []*sqliteVectorDB{a, b} {
		var count int
		require.NoError(t, db.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = 'embedding_input'", db.chunksTable).Scan(&count))
		assert.Equal(t, 1, count)
	}
	reopened, err := newSemanticVectorDB(ctx, file, testVectorDimensions, "test")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	docs, err := reopened.SearchSimilarVectors(ctx, embeddingsFor(1)[0], 1)
	require.NoError(t, err)
	require.Len(t, docs, 1)
	assert.Equal(t, "old", docs[0].Content)
}

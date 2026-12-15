//go:build !js

package strategy

import (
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

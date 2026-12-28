package strategy

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/rag/database"
	"github.com/docker/docker-agent/pkg/rag/embed"
	"github.com/docker/docker-agent/pkg/rag/types"
)

func TestMemorySource(t *testing.T) {
	t.Parallel()
	src := memorySource{"b.md": []byte("bee"), "a.md": []byte("ant")}

	paths, err := src.list(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{"a.md", "b.md"}, paths, "sorted for deterministic indexing")

	content, err := src.read("a.md")
	require.NoError(t, err)
	assert.Equal(t, "ant", string(content))

	sum := sha256.Sum256([]byte("ant"))
	hash, err := src.hash("a.md")
	require.NoError(t, err)
	assert.Equal(t, hex.EncodeToString(sum[:]), hash, "same hash chunk.FileHash gives a file with that content")

	_, err = src.read("missing.md")
	require.ErrorContains(t, err, `"missing.md" was not supplied`)
	_, err = src.hash("missing.md")
	require.Error(t, err)
}

func TestBM25InitializeDocuments(t *testing.T) {
	t.Parallel()
	events := make(chan types.Event, 16)
	s := newBM25Strategy("bm25", newMemoryBM25DB(), events, 1.5, 0.75, ChunkingConfig{Size: 1024}, nil)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	docs := map[string][]byte{
		"cats.md":  []byte("cats purr and cats sleep"),
		"dogs.md":  []byte("dogs bark"),
		"empty.md": nil,
	}
	require.NoError(t, s.InitializeDocuments(t.Context(), docs, ChunkingConfig{Size: 1024}))

	results, _, err := s.Query(t.Context(), "cats", 5, 0.01)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "cats.md", results[0].Document.SourcePath)
	assert.Positive(t, s.avgDocLength, "BM25 statistics are computed like after Initialize")

	var seen []types.EventTye
collectEvents:
	for {
		select {
		case event := <-events:
			seen = append(seen, event.Type)
		default:
			break collectEvents
		}
	}
	assert.Equal(t, []types.EventTye{types.EventTypeIndexingStarted, types.EventTypeIndexingProgress, types.EventTypeIndexingProgress, types.EventTypeIndexingProgress, types.EventTypeIndexingComplete}, seen)

	// A second pass over the same documents finds nothing to do.
	require.NoError(t, s.InitializeDocuments(t.Context(), docs, ChunkingConfig{Size: 1024}))
	assert.Empty(t, events)

	// A document that disappears is cleaned up like a deleted file.
	delete(docs, "dogs.md")
	require.NoError(t, s.InitializeDocuments(t.Context(), docs, ChunkingConfig{Size: 1024}))
	all, err := s.db.GetAllFileMetadata(t.Context())
	require.NoError(t, err)
	var remaining []string
	for _, meta := range all {
		remaining = append(remaining, meta.SourcePath)
	}
	assert.Equal(t, []string{"cats.md", "empty.md"}, remaining)
	assert.InEpsilon(t, 4.0, s.avgDocLength, 1e-9, "only the four terms of cats.md are left")
}

func TestBM25QuerySkipsDocumentsWithoutQueryTerms(t *testing.T) {
	t.Parallel()
	s := newBM25Strategy("bm25", newMemoryBM25DB(), nil, 1.5, 0.75, ChunkingConfig{Size: 1024}, nil)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	docs := map[string][]byte{
		"cats.md":  []byte("cats purr"),
		"dogs.md":  []byte("dogs bark"),
		"birds.md": []byte("birds sing"),
	}
	require.NoError(t, s.InitializeDocuments(t.Context(), docs, ChunkingConfig{Size: 1024}))

	results, _, err := s.Query(t.Context(), "cats", 5, 0)
	require.NoError(t, err)
	assert.Equal(t, []string{"cats.md"}, sourcePaths(results))

	results, _, err = s.Query(t.Context(), "kubernetes", 5, 0)
	require.NoError(t, err)
	assert.Empty(t, sourcePaths(results))
}

func TestBM25RankingSurvivesRestart(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "bm25.db")
	docs := map[string][]byte{
		"long.md":  []byte("timeout timeout " + strings.Repeat("filler words about other subjects ", 24)),
		"short.md": []byte("set the timeout here"),
		"other.md": []byte("nothing relevant lives in this note"),
	}
	query := func() []string {
		db, err := newBM25DB(t.Context(), dbPath, "bm25")
		require.NoError(t, err)
		s := newBM25Strategy("bm25", db, nil, 1.5, 0.75, ChunkingConfig{Size: 4096}, nil)
		defer func() { require.NoError(t, s.Close()) }()
		require.NoError(t, s.InitializeDocuments(t.Context(), docs, ChunkingConfig{Size: 4096}))
		results, _, err := s.Query(t.Context(), "timeout", 5, 0.01)
		require.NoError(t, err)
		return sourcePaths(results)
	}

	assert.Equal(t, []string{"short.md", "long.md"}, query())
	assert.Equal(t, []string{"short.md", "long.md"}, query(), "nothing to index on the second start")
}

func sourcePaths(results []database.SearchResult) []string {
	var paths []string
	for _, result := range results {
		paths = append(paths, result.Document.SourcePath)
	}
	return paths
}

func TestVectorStoreInitializeDocuments(t *testing.T) {
	t.Parallel()
	fake := &fakeEmbeddingProvider{}
	db := newMemoryVectorDB(2, false)
	store := NewVectorStore(VectorStoreConfig{
		Name:                 "test",
		Database:             db,
		Embedder:             embed.New(fake),
		EmbeddingConcurrency: 1,
		FileIndexConcurrency: 1,
		Chunking:             ChunkingConfig{Size: 1024},
	})
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	docs := map[string][]byte{"a.md": []byte("alpha"), "b.md": []byte("beta")}
	require.NoError(t, store.InitializeDocuments(t.Context(), docs, ChunkingConfig{Size: 1024}))
	assert.Equal(t, int64(2), fake.calls.Load())

	results, _, err := store.Query(t.Context(), "alpha", 5, 0)
	require.NoError(t, err)
	assert.Len(t, results, 2)
	assert.Equal(t, int64(3), fake.calls.Load(), "one embedding for the query")

	docs["b.md"] = []byte("beta changed")
	require.NoError(t, store.InitializeDocuments(t.Context(), docs, ChunkingConfig{Size: 1024}))
	assert.Equal(t, int64(4), fake.calls.Load(), "only the changed document is re-embedded")
}

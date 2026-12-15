//go:build !js

package strategy

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/docker/docker-agent/pkg/rag/database"
	"github.com/docker/docker-agent/pkg/sqliteutil"
)

// sqliteVectorDB stores both raw chunks and semantic chunks with their embedding input.
type sqliteVectorDB struct {
	db                                   *sql.DB
	ctx                                  func() context.Context
	vectorDimensions                     int
	tablePrefix, filesTable, chunksTable string
	keepEmbeddingInput                   bool
}

func newChunkedVectorDB(ctx context.Context, dbPath string, vectorDimensions int, strategyName string) (*sqliteVectorDB, error) {
	return newSQLiteVectorDB(ctx, dbPath, vectorDimensions, strategyName, false)
}

func newSemanticVectorDB(ctx context.Context, dbPath string, vectorDimensions int, strategyName string) (*sqliteVectorDB, error) {
	return newSQLiteVectorDB(ctx, dbPath, vectorDimensions, strategyName, true)
}

func newSQLiteVectorDB(ctx context.Context, dbPath string, vectorDimensions int, strategyName string, keepEmbeddingInput bool) (*sqliteVectorDB, error) {
	if err := ensureDir(dbPath); err != nil {
		return nil, fmt.Errorf("failed to create database directory: %w", err)
	}

	db, err := sqliteutil.OpenDB(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	tablePrefix := sanitizeTableName(strategyName)

	sdb := &sqliteVectorDB{
		keepEmbeddingInput: keepEmbeddingInput,
		db:                 db,
		ctx:                func() context.Context { return context.WithoutCancel(ctx) },
		vectorDimensions:   vectorDimensions,
		tablePrefix:        tablePrefix,
		filesTable:         tablePrefix + "_files",
		chunksTable:        tablePrefix + "_chunks",
	}

	if err := sdb.createSchema(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create schema: %w", err)
	}

	label := "Chunked vector database initialized"
	if keepEmbeddingInput {
		label = "Semantic vector database initialized"
	}
	slog.InfoContext(ctx, label,
		"vector_dimensions", vectorDimensions,
		"path", dbPath,
		"table_prefix", tablePrefix)

	return sdb, nil
}

func (d *sqliteVectorDB) createSchema(ctx context.Context) error {
	inputColumn := ""
	if d.keepEmbeddingInput {
		inputColumn = "embedding_input TEXT,"
	}
	schema := fmt.Sprintf( //nolint:gosec // table names are internal, no user input
		`
	CREATE TABLE IF NOT EXISTS %s (
		source_path TEXT PRIMARY KEY,
		file_hash TEXT NOT NULL,
		indexed_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE INDEX IF NOT EXISTS idx_%s_file_hash ON %s(file_hash);

	CREATE TABLE IF NOT EXISTS %s (
		source_path TEXT NOT NULL,
		chunk_index INTEGER NOT NULL,
		content TEXT NOT NULL,
		embedding BLOB NOT NULL,
		%s
		PRIMARY KEY (source_path, chunk_index),
		FOREIGN KEY (source_path) REFERENCES %s(source_path) ON DELETE CASCADE
	);
	`, d.filesTable, d.tablePrefix, d.filesTable, d.chunksTable, inputColumn, d.filesTable,
	)

	if _, err := d.db.ExecContext(ctx, schema); err != nil {
		return err
	}

	if !d.keepEmbeddingInput {
		return nil
	}

	// Older semantic indexes predate embedding_input.
	present, err := d.hasEmbeddingInput(ctx)
	if err != nil || present {
		return err
	}
	return d.addEmbeddingInput(ctx)
}

func (d *sqliteVectorDB) hasEmbeddingInput(ctx context.Context) (bool, error) {
	const query = "SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name = 'embedding_input')"
	var present bool
	err := d.db.QueryRowContext(ctx, query, d.chunksTable).Scan(&present)
	return present, err
}

func (d *sqliteVectorDB) addEmbeddingInput(ctx context.Context) error {
	_, err := d.db.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s ADD COLUMN embedding_input TEXT", d.chunksTable))
	if err != nil {
		// Another process may have upgraded the same index.
		if present, checkErr := d.hasEmbeddingInput(ctx); checkErr == nil && present {
			return nil
		}
	}
	return err
}

// ReplaceFileDocuments requires one embedding input per document in both layouts.
// Only the semantic layout persists the inputs.
// It atomically replaces a file's indexed state in a single transaction:
// delete the existing row (cascades to its chunks) -> insert the files row
// with the final hash -> insert every chunk. If any step fails the whole
// transaction rolls back, leaving the previous version (if any) intact.
func (d *sqliteVectorDB) ReplaceFileDocuments(ctx context.Context, meta database.FileMetadata, docs []database.Document, embeddings [][]float64, embeddingInputs []string) error {
	if len(docs) == 0 {
		return errors.New("replace file documents: at least one document is required; use DeleteDocumentsByPath for an empty file")
	}
	if len(docs) != len(embeddings) || len(docs) != len(embeddingInputs) {
		return fmt.Errorf("replace file documents: got %d docs, %d embeddings, %d embedding inputs", len(docs), len(embeddings), len(embeddingInputs))
	}

	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, fmt.Sprintf("DELETE FROM %s WHERE source_path = ?", d.filesTable), meta.SourcePath); err != nil {
		return fmt.Errorf("failed to delete old file row: %w", err)
	}

	_, err = tx.ExecContext(ctx,
		fmt.Sprintf(`INSERT INTO %s (source_path, file_hash, indexed_at) VALUES (?, ?, CURRENT_TIMESTAMP)`, d.filesTable),
		meta.SourcePath, meta.FileHash)
	if err != nil {
		return fmt.Errorf("failed to insert file metadata: %w", err)
	}

	insert := `INSERT INTO %s (source_path, chunk_index, content, embedding) VALUES (?, ?, ?, ?)`
	if d.keepEmbeddingInput {
		insert = `INSERT INTO %s (source_path, chunk_index, content, embedding, embedding_input) VALUES (?, ?, ?, ?, ?)`
	}
	chunkStmt, err := tx.PrepareContext(ctx, fmt.Sprintf(insert, d.chunksTable))
	if err != nil {
		return fmt.Errorf("failed to prepare chunk insert: %w", err)
	}
	defer chunkStmt.Close()

	for i, doc := range docs {
		embedding := embeddings[i]
		if len(embedding) == 0 {
			return errors.New("embedding is required for vector database")
		}
		if len(embedding) != d.vectorDimensions {
			return fmt.Errorf("embedding dimension mismatch: got %d, expected %d", len(embedding), d.vectorDimensions)
		}

		embJSON, err := json.Marshal(embedding)
		if err != nil {
			return fmt.Errorf("failed to marshal embedding: %w", err)
		}

		if d.keepEmbeddingInput {
			_, err = chunkStmt.ExecContext(ctx, doc.SourcePath, doc.ChunkIndex, doc.Content, embJSON, embeddingInputs[i])
		} else {
			_, err = chunkStmt.ExecContext(ctx, doc.SourcePath, doc.ChunkIndex, doc.Content, embJSON)
		}
		if err != nil {
			return fmt.Errorf("failed to insert chunk %d: %w", doc.ChunkIndex, err)
		}
	}

	return tx.Commit()
}

// SearchSimilarVectors implements vectorStoreDB.
func (d *sqliteVectorDB) SearchSimilarVectors(ctx context.Context, queryEmbedding []float64, limit int) ([]VectorSearchResultData, error) {
	input := "NULL"
	if d.keepEmbeddingInput {
		input = "c.embedding_input"
	}
	query := fmt.Sprintf( //nolint:gosec // table names are internal, no user input
		`
	SELECT c.source_path, c.chunk_index, c.content, c.embedding, %s, f.file_hash, f.indexed_at
	FROM %s c
	JOIN %s f ON c.source_path = f.source_path
	`, input, d.chunksTable, d.filesTable,
	)

	rows, err := d.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("failed to query documents: %w", err)
	}
	defer rows.Close()

	var results []VectorSearchResultData
	for rows.Next() {
		var doc database.Document
		var embJSON []byte
		var embeddingInput sql.NullString

		if err := rows.Scan(&doc.SourcePath, &doc.ChunkIndex, &doc.Content,
			&embJSON, &embeddingInput, &doc.FileHash, &doc.CreatedAt); err != nil {
			return nil, fmt.Errorf("failed to scan row: %w", err)
		}

		doc.ID = fmt.Sprintf("%s_%d", doc.SourcePath, doc.ChunkIndex)

		var embedding []float64
		if err := json.Unmarshal(embJSON, &embedding); err != nil {
			return nil, fmt.Errorf("failed to unmarshal embedding: %w", err)
		}

		similarity := database.CosineSimilarity(queryEmbedding, embedding)
		results = append(results, VectorSearchResultData{
			Document:       doc,
			Embedding:      embedding,
			EmbeddingInput: embeddingInput.String,
			Similarity:     similarity,
		})
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating rows: %w", err)
	}

	slices.SortFunc(results, func(a, b VectorSearchResultData) int {
		return cmp.Compare(b.Similarity, a.Similarity)
	})

	if len(results) > limit {
		results = results[:limit]
	}

	return results, nil
}

func (d *sqliteVectorDB) DeleteDocumentsByPath(ctx context.Context, sourcePath string) error {
	_, err := d.db.ExecContext(ctx, fmt.Sprintf("DELETE FROM %s WHERE source_path = ?", d.filesTable), sourcePath)
	return err
}

func (d *sqliteVectorDB) GetFileMetadata(ctx context.Context, sourcePath string) (*database.FileMetadata, error) {
	var metadata database.FileMetadata

	err := d.db.QueryRowContext(ctx,
		fmt.Sprintf(`SELECT f.source_path, f.file_hash, f.indexed_at, COUNT(c.chunk_index) as chunk_count
		 FROM %s f
		 LEFT JOIN %s c ON f.source_path = c.source_path
		 WHERE f.source_path = ?
		 GROUP BY f.source_path, f.file_hash, f.indexed_at`, d.filesTable, d.chunksTable),
		sourcePath).Scan(&metadata.SourcePath, &metadata.FileHash, &metadata.LastIndexed, &metadata.ChunkCount)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get file metadata: %w", err)
	}

	return &metadata, nil
}

func (d *sqliteVectorDB) GetAllFileMetadata(ctx context.Context) ([]database.FileMetadata, error) {
	rows, err := d.db.QueryContext(ctx,
		fmt.Sprintf(`SELECT f.source_path, f.file_hash, f.indexed_at, COUNT(c.chunk_index) as chunk_count
		 FROM %s f
		 LEFT JOIN %s c ON f.source_path = c.source_path
		 GROUP BY f.source_path, f.file_hash, f.indexed_at`, d.filesTable, d.chunksTable))
	if err != nil {
		return nil, fmt.Errorf("failed to query file metadata: %w", err)
	}
	defer rows.Close()

	var metadata []database.FileMetadata
	for rows.Next() {
		var m database.FileMetadata
		if err := rows.Scan(&m.SourcePath, &m.FileHash, &m.LastIndexed, &m.ChunkCount); err != nil {
			return nil, fmt.Errorf("failed to scan metadata row: %w", err)
		}
		metadata = append(metadata, m)
	}

	return metadata, rows.Err()
}

func (d *sqliteVectorDB) DeleteFileMetadata(ctx context.Context, sourcePath string) error {
	return d.DeleteDocumentsByPath(ctx, sourcePath)
}

func (d *sqliteVectorDB) Close() error {
	return sqliteutil.CheckpointAndClose(d.ctx(), d.db)
}

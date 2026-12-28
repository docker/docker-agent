package providerutil

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseRerankScores(t *testing.T) {
	t.Parallel()

	t.Run("valid JSON", func(t *testing.T) {
		t.Parallel()
		scores, err := ParseRerankScores(`{"scores":[0.9,0.1,0.5]}`, 3)
		require.NoError(t, err)
		assert.Equal(t, []float64{0.9, 0.1, 0.5}, scores)
	})

	t.Run("surrounding whitespace", func(t *testing.T) {
		t.Parallel()
		scores, err := ParseRerankScores("  \n{\"scores\":[1]}\n ", 1)
		require.NoError(t, err)
		assert.Equal(t, []float64{1}, scores)
	})

	t.Run("JSON embedded in prose", func(t *testing.T) {
		t.Parallel()
		scores, err := ParseRerankScores(`Here are the scores: {"scores":[0.3,0.7]} hope that helps`, 2)
		require.NoError(t, err)
		assert.Equal(t, []float64{0.3, 0.7}, scores)
	})

	t.Run("prose with braces before the JSON", func(t *testing.T) {
		t.Parallel()
		scores, err := ParseRerankScores(`Comparing {doc1} and {doc2}: {"scores":[0.3,0.7]}`, 2)
		require.NoError(t, err)
		assert.Equal(t, []float64{0.3, 0.7}, scores)
	})

	t.Run("prose with braces after the JSON", func(t *testing.T) {
		t.Parallel()
		scores, err := ParseRerankScores(`{"scores":[0.3,0.7]} where {doc2} is the best match`, 2)
		require.NoError(t, err)
		assert.Equal(t, []float64{0.3, 0.7}, scores)
	})

	t.Run("JSON object without scores before the scores", func(t *testing.T) {
		t.Parallel()
		scores, err := ParseRerankScores(`{"query":"q"} {"scores":[0.3,0.7]}`, 2)
		require.NoError(t, err)
		assert.Equal(t, []float64{0.3, 0.7}, scores)
	})

	t.Run("example with another score count before the scores", func(t *testing.T) {
		t.Parallel()
		scores, err := ParseRerankScores(`Format: {"scores":[0.5]}. Result: {"scores":[0.3,0.7]}`, 2)
		require.NoError(t, err)
		assert.Equal(t, []float64{0.3, 0.7}, scores)
	})

	t.Run("draft scores before the final scores", func(t *testing.T) {
		t.Parallel()
		scores, err := ParseRerankScores(`Draft: {"scores":[0.5,0.5]}. Final: {"scores":[0.3,0.7]}`, 2)
		require.NoError(t, err)
		assert.Equal(t, []float64{0.3, 0.7}, scores)
	})

	t.Run("scores nested in the answer", func(t *testing.T) {
		t.Parallel()
		scores, err := ParseRerankScores(`Result: {"scores":[0.3,0.7],"draft":{"scores":[0.5,0.5]}}`, 2)
		require.NoError(t, err)
		assert.Equal(t, []float64{0.3, 0.7}, scores)
	})

	t.Run("scores nested in an object after the answer", func(t *testing.T) {
		t.Parallel()
		scores, err := ParseRerankScores(`Result: {"scores":[0.3,0.7]}. Details: {"draft":{"scores":[0.7,0.3]}}`, 2)
		require.NoError(t, err)
		assert.Equal(t, []float64{0.3, 0.7}, scores)
	})

	t.Run("scores nested in an object with invalid scores", func(t *testing.T) {
		t.Parallel()
		_, err := ParseRerankScores(`{"scores":"n/a","draft":{"scores":[0.7,0.3]}}`, 2)
		assert.ErrorContains(t, err, "invalid rerank JSON")
	})

	t.Run("wrong score count in prose with braces", func(t *testing.T) {
		t.Parallel()
		_, err := ParseRerankScores(`{"scores":[0.9]} for {doc1}`, 2)
		assert.EqualError(t, err, "expected 2 scores, got 1")
	})

	t.Run("wrong score count", func(t *testing.T) {
		t.Parallel()
		_, err := ParseRerankScores(`{"scores":[0.9]}`, 2)
		assert.EqualError(t, err, "expected 2 scores, got 1")
	})

	t.Run("wrong score count in prose-embedded JSON", func(t *testing.T) {
		t.Parallel()
		_, err := ParseRerankScores(`scores below: {"scores":[0.9]}`, 2)
		assert.EqualError(t, err, "expected 2 scores, got 1")
	})

	t.Run("invalid payload", func(t *testing.T) {
		t.Parallel()
		_, err := ParseRerankScores("not json at all", 1)
		assert.ErrorContains(t, err, "invalid rerank JSON")
	})
}

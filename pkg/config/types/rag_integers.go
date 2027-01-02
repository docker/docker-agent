package types

import (
	"math"
	"strconv"
)

// CanonicalRAGEmbeddingInteger preserves the effective int of an already-decoded,
// valid large float64 across JSON or YAML serialization.
func CanonicalRAGEmbeddingInteger(strategy, name string, value any) any {
	if strategy != "chunked-embeddings" && strategy != "semantic-embeddings" {
		return value
	}
	switch name {
	case "embedding_batch_size", "max_embedding_concurrency", "max_indexing_concurrency":
		if f, ok := value.(float64); ok && f > 1<<53 && f < math.Ldexp(1, strconv.IntSize-1) && math.Trunc(f) == f {
			return int(f)
		}
	}
	return value
}

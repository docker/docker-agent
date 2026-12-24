package providerutil

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ParseRerankScores parses a JSON payload of the form {"scores":[...]} and
// validates that it holds exactly expected scores. If the whole payload is
// not valid JSON (e.g. the model added prose around it), the last JSON
// object in it that holds scores is used as a fallback. A payload that parses
// but carries the wrong number of scores fails with a count-specific error.
func ParseRerankScores(raw string, expected int) ([]float64, error) {
	type rerankResponse struct {
		Scores []float64 `json:"scores"`
	}

	raw = strings.TrimSpace(raw)

	validate := func(scores []float64) ([]float64, error) {
		if len(scores) != expected {
			return nil, fmt.Errorf("expected %d scores, got %d", expected, len(scores))
		}
		return scores, nil
	}

	// First attempt: parse whole string as JSON.
	var whole rerankResponse
	if err := json.Unmarshal([]byte(raw), &whole); err == nil {
		return validate(whole.Scores)
	}

	// Fallback: decode from each '{' in turn, since prose around the JSON may contain braces too.
	// The last match wins: an example or a draft comes before the answer.
	var scores []float64
	for i := 0; i < len(raw); i++ {
		if raw[i] != '{' {
			continue
		}
		var rr rerankResponse
		dec := json.NewDecoder(strings.NewReader(raw[i:]))
		if err := dec.Decode(&rr); err == nil && rr.Scores != nil {
			scores = rr.Scores
			i += int(dec.InputOffset()) - 1 // don't look for scores nested in this object
		}
	}
	if scores != nil {
		return validate(scores)
	}

	return nil, fmt.Errorf("invalid rerank JSON: %s", raw)
}

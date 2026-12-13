package provider

import (
	"context"
	"encoding/json"

	"github.com/docker/docker-agent/pkg/evaluator"
)

// google is the Gemini Decisions API: TypeSafe's question and answer shapes with a text input.
type google struct{ typesafe }

func (p *google) Evaluate(ctx context.Context, state any) (*evaluator.Result, error) {
	return p.evaluate(ctx, state, p.payload, p.result)
}

func (p *google) payload(rawState json.RawMessage) ([]byte, error) {
	input, err := textInput(rawState)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Model     string                     `json:"model"`
		Input     string                     `json:"input"`
		Questions map[string]json.RawMessage `json:"questions"`
	}{Model: p.model, Input: input, Questions: map[string]json.RawMessage{"evaluation": p.question}})
}

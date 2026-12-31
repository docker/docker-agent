package session

import (
	"bytes"
	"encoding/json"
)

// EvalResult contains the evaluation scoring outcome for a session.
type EvalResult struct {
	Passed       bool             `json:"passed"`
	Successes    []string         `json:"successes,omitempty"`
	Failures     []string         `json:"failures,omitempty"`
	Error        string           `json:"error,omitempty"`
	Cost         float64          `json:"cost"`
	OutputTokens int64            `json:"output_tokens"`
	Checks       EvalResultChecks `json:"checks"`
	// Termination is the structured, non-error stop recorded for the run
	// (e.g. budget exceeded), copied from the session items. It is
	// informational only and does not affect Passed, Failures, or Error.
	// Absent for runs that ended normally or with an error.
	Termination *Termination `json:"termination,omitempty"`
}

// EvalResultChecks groups the individual check results.
// Only checks that were evaluated will be present (omitted if nil).
type EvalResultChecks struct {
	Size       *SizeCheck       `json:"size,omitempty"`
	ToolCalls  *ToolCallsCheck  `json:"tool_calls,omitempty"`
	Relevance  *RelevanceCheck  `json:"relevance,omitempty"`
	Assertions *AssertionsCheck `json:"assertions,omitempty"`
}

// SizeCheck contains the result of the response size check.
type SizeCheck struct {
	Passed   bool   `json:"passed"`
	Actual   string `json:"actual"`
	Expected string `json:"expected"`
}

// ToolCallsCheck contains the result of the tool calls F1 score check.
type ToolCallsCheck struct {
	Passed bool    `json:"passed"`
	Score  float64 `json:"score"`
}

// RelevanceCheck contains the result of the judge relevance check.
type RelevanceCheck struct {
	Passed      bool                       `json:"passed"`
	PassedCount float64                    `json:"passed_count"`
	Total       float64                    `json:"total"`
	Results     []RelevanceCriterionResult `json:"results"`
}

// RelevanceCriterionResult contains the judge's verdict on a single relevance criterion.
type RelevanceCriterionResult struct {
	Criterion   string   `json:"criterion"`
	Passed      bool     `json:"passed"`
	Reason      string   `json:"reason,omitempty"`
	Probability *float64 `json:"probability,omitempty"`
}

// AssertionsCheck contains the results of code-based assertion evaluations.
type AssertionsCheck struct {
	Passed      bool              `json:"passed"`
	PassedCount int               `json:"passed_count"`
	Total       int               `json:"total"`
	Results     []AssertionResult `json:"results"`
}

// AssertionResult records the outcome of a single assertion.
type AssertionResult struct {
	Name   string `json:"name"`
	Type   string `json:"type"`
	Passed bool   `json:"passed"`
	Reason string `json:"reason,omitempty"`
}

// EvalCriteria contains the evaluation criteria for a session.
type EvalCriteria struct {
	Relevance  []string    `json:"relevance"`             // Statements that should be true about the response
	Assertions []Assertion `json:"assertions,omitempty"`  // Code-based assertions evaluated against the agent output
	WorkingDir string      `json:"working_dir,omitempty"` // Subdirectory under evals/working_dirs/
	Size       string      `json:"size,omitempty"`        // Expected response size: S, M, L, XL
	Setup      string      `json:"setup,omitempty"`       // Optional sh script to run in the container before docker agent run --exec
	Image      string      `json:"image,omitempty"`       // Custom Docker image for this eval (overrides --base-image)
}

// Assertion defines a single code-based grading check evaluated against agent output.
type Assertion struct {
	// Name identifies this assertion in logs and results.
	Name string `json:"name"`
	// Type selects the evaluator: "contains", "not_contains", "equals",
	// "starts_with", "ends_with", "regex", "json_path", "cost_threshold",
	// or "tool_called".
	Type string `json:"type"`
	// Value is the expected string, regex pattern, JSONPath expression, or
	// threshold against which the agent output is checked.
	Value string `json:"value"`
}

// UnmarshalJSON implements custom JSON unmarshaling for EvalCriteria that
// rejects unknown fields. This ensures eval JSON files don't contain typos
// or unsupported fields that would be silently ignored.
func (e *EvalCriteria) UnmarshalJSON(data []byte) error {
	type evalCriteria EvalCriteria // alias to avoid infinite recursion
	var v evalCriteria
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return err
	}
	*e = EvalCriteria(v)
	return nil
}

package translate

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/docker/docker-agent/pkg/elicitationform"
	"github.com/docker/docker-agent/pkg/runtime"
)

// Elicitation is an agent's question, as asked: its answers turn into
// what the agent expects.
type Elicitation struct {
	ElicitationID string
	// form is nil for a URL to visit.
	form *elicitationform.Form
	// kinds of the questions, by field name.
	kinds map[string]ahptypes.ChatInputQuestionKind
}

// InputRequest asks an agent's question in a chat. Credential flows and
// unsupported forms are refused.
func InputRequest(e *runtime.ElicitationRequestEvent) (ahptypes.ChatInputRequest, *Elicitation, error) {
	request := ahptypes.ChatInputRequest{Id: e.ElicitationID}
	if e.Message != "" {
		request.Message = new(e.Message)
	}
	in := &Elicitation{ElicitationID: e.ElicitationID, kinds: make(map[string]ahptypes.ChatInputQuestionKind)}

	if elicitationform.OAuthFlow(e.Meta) {
		return request, nil, errors.New("credential flows are not shown")
	}
	if e.Mode == "url" {
		if !elicitationform.ValidURL(e.URL) {
			return request, nil, errors.New("unsupported URL")
		}
		request.Url = new(e.URL)
		return request, in, nil
	}

	form, err := elicitationform.Parse(e.Schema)
	if err != nil {
		return request, nil, err
	}
	in.form = form
	var schema struct {
		Properties map[string]formField `json:"properties"`
		Required   []string             `json:"required"`
	}
	if err := json.Unmarshal(form.Raw, &schema); err != nil {
		return request, nil, err
	}
	names := make([]string, 0, len(schema.Properties))
	for name := range schema.Properties {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		q := schema.Properties[name].question(name, slices.Contains(schema.Required, name))
		in.kinds[name] = questionKind(q)
		request.Questions = append(request.Questions, q)
	}
	return request, in, nil
}

// formField is a field of an MCP form schema, as elicitationform accepts it.
type formField struct {
	Type        string          `json:"type"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	Default     json.RawMessage `json:"default"`
	Format      string          `json:"format"`
	MinLength   *int64          `json:"minLength"`
	MaxLength   *int64          `json:"maxLength"`
	Minimum     *float64        `json:"minimum"`
	Maximum     *float64        `json:"maximum"`
	MinItems    *int64          `json:"minItems"`
	MaxItems    *int64          `json:"maxItems"`
	Enum        []string        `json:"enum"`
	OneOf       []formChoice    `json:"oneOf"`
	Items       *struct {
		Enum  []string     `json:"enum"`
		AnyOf []formChoice `json:"anyOf"`
	} `json:"items"`
}

type formChoice struct {
	Const       string `json:"const"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

func (f formField) question(name string, required bool) ahptypes.ChatInputQuestion {
	message := f.Description
	if message == "" {
		message = f.Title
	}
	if message == "" {
		message = name
	}
	var title *string
	if f.Title != "" {
		title = new(f.Title)
	}
	req := new(required)

	switch {
	case f.Type == "string" && (len(f.Enum) > 0 || len(f.OneOf) > 0):
		return ahptypes.ChatInputQuestion{Value: &ahptypes.ChatInputSingleSelectQuestion{
			Id: name, Title: title, Message: message, Required: req,
			Kind: ahptypes.ChatInputQuestionKindSingleSelect, Options: options(f.Enum, f.OneOf),
		}}
	case f.Type == "array" && f.Items != nil:
		return ahptypes.ChatInputQuestion{Value: &ahptypes.ChatInputMultiSelectQuestion{
			Id: name, Title: title, Message: message, Required: req,
			Kind: ahptypes.ChatInputQuestionKindMultiSelect, Options: options(f.Items.Enum, f.Items.AnyOf),
			Min: f.MinItems, Max: f.MaxItems,
		}}
	case f.Type == "boolean":
		q := &ahptypes.ChatInputBooleanQuestion{Id: name, Title: title, Message: message, Required: req, Kind: ahptypes.ChatInputQuestionKindBoolean}
		var def bool
		if json.Unmarshal(f.Default, &def) == nil {
			q.DefaultValue = &def
		}
		return ahptypes.ChatInputQuestion{Value: q}
	case f.Type == "number" || f.Type == "integer":
		kind := ahptypes.ChatInputQuestionKindNumber
		if f.Type == "integer" {
			kind = ahptypes.ChatInputQuestionKindInteger
		}
		q := &ahptypes.ChatInputNumberQuestion{Id: name, Title: title, Message: message, Required: req, Kind: kind, Min: f.Minimum, Max: f.Maximum}
		var def float64
		if json.Unmarshal(f.Default, &def) == nil {
			q.DefaultValue = &def
		}
		return ahptypes.ChatInputQuestion{Value: q}
	default:
		q := &ahptypes.ChatInputTextQuestion{Id: name, Title: title, Message: message, Required: req, Kind: ahptypes.ChatInputQuestionKindText, Min: f.MinLength, Max: f.MaxLength}
		if f.Format != "" {
			q.Format = new(f.Format)
		}
		var def string
		if json.Unmarshal(f.Default, &def) == nil {
			q.DefaultValue = &def
		}
		return ahptypes.ChatInputQuestion{Value: q}
	}
}

func options(values []string, choices []formChoice) []ahptypes.ChatInputOption {
	var out []ahptypes.ChatInputOption
	for _, v := range values {
		out = append(out, ahptypes.ChatInputOption{Id: v, Label: v})
	}
	for _, c := range choices {
		o := ahptypes.ChatInputOption{Id: c.Const, Label: c.Title}
		if c.Description != "" {
			o.Description = new(c.Description)
		}
		out = append(out, o)
	}
	return out
}

func questionKind(q ahptypes.ChatInputQuestion) ahptypes.ChatInputQuestionKind {
	switch v := q.Value.(type) {
	case *ahptypes.ChatInputSingleSelectQuestion:
		return v.Kind
	case *ahptypes.ChatInputMultiSelectQuestion:
		return v.Kind
	case *ahptypes.ChatInputBooleanQuestion:
		return v.Kind
	case *ahptypes.ChatInputNumberQuestion:
		return v.Kind
	case *ahptypes.ChatInputTextQuestion:
		return v.Kind
	}
	return ""
}

// Content turns submitted answers into the form's content, checked against
// its schema: skipped questions are left out.
func (in *Elicitation) Content(answers map[string]ahptypes.ChatInputAnswer) (map[string]any, error) {
	if in.form == nil {
		return nil, nil
	}
	content := make(map[string]any)
	for name, answer := range answers {
		kind, known := in.kinds[name]
		if !known {
			return nil, fmt.Errorf("unknown question %q", name)
		}
		answered, ok := answer.Value.(*ahptypes.ChatInputAnswered)
		if !ok || answered.State != ahptypes.ChatInputAnswerStateSubmitted {
			continue
		}
		value, err := answerValue(kind, answered.Value)
		if err != nil {
			return nil, fmt.Errorf("question %q: %w", name, err)
		}
		content[name] = value
	}
	if err := in.form.Validate(content); err != nil {
		return nil, err
	}
	return content, nil
}

func answerValue(kind ahptypes.ChatInputQuestionKind, value ahptypes.ChatInputAnswerValue) (any, error) {
	switch v := value.Value.(type) {
	case *ahptypes.ChatInputTextAnswerValue:
		if kind == ahptypes.ChatInputQuestionKindText {
			return v.Value, nil
		}
	case *ahptypes.ChatInputNumberAnswerValue:
		switch kind {
		case ahptypes.ChatInputQuestionKindNumber:
			return v.Value, nil
		case ahptypes.ChatInputQuestionKindInteger:
			if v.Value == math.Trunc(v.Value) {
				return int64(v.Value), nil
			}
			return nil, errors.New("not a whole number")
		}
	case *ahptypes.ChatInputBooleanAnswerValue:
		if kind == ahptypes.ChatInputQuestionKindBoolean {
			return v.Value, nil
		}
	case *ahptypes.ChatInputSelectedAnswerValue:
		if kind == ahptypes.ChatInputQuestionKindSingleSelect && len(v.FreeformValues) == 0 {
			return v.Value, nil
		}
	case *ahptypes.ChatInputSelectedManyAnswerValue:
		if kind == ahptypes.ChatInputQuestionKindMultiSelect && len(v.FreeformValues) == 0 {
			selected := make([]any, len(v.Value))
			for i, s := range v.Value {
				selected[i] = s
			}
			return selected, nil
		}
	}
	return nil, errors.New("the answer does not fit the question")
}

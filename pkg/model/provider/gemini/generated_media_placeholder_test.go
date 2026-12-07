package gemini

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/modelinfo"
)

// assistantTexts converts messages and returns the texts of the replayed
// assistant turn.
func assistantTexts(t *testing.T, messages []chat.Message) []string {
	t.Helper()
	steps := wireSteps(t, convertMessages(t.Context(), messages, modelinfo.ModelCapabilities{}))
	require.Len(t, steps, 2, "the placeholder turn must not be dropped")
	assert.Equal(t, "model_output", steps[1]["type"])
	var texts []string
	for _, content := range steps[1]["content"].([]any) {
		texts = append(texts, content.(map[string]any)["text"].(string))
	}
	return texts
}

// generatedMediaPlaceholderText mirrors the exact wording
// pkg/runtime's stripGeneratedMediaTransform produces for a single
// stripped artifact, so these tests exercise the actual
// runtime-normalized shape rather than an arbitrary placeholder string.
const generatedMediaPlaceholderText = "[Generated media omitted from history 1/1: cat.png (image/png)]"

// generatedMediaPlaceholderText1/2 are the exact runtime-normalized
// per-artifact placeholder strings for a TWO-artifact turn, in source
// order — the review's "robust multi-artifact" regression exercises
// conversion of these exact shapes rather than a single-artifact
// placeholder.
const (
	generatedMediaPlaceholderText1 = "[Generated media omitted from history 1/2: cat.png (image/png)]"
	generatedMediaPlaceholderText2 = "[Generated media omitted from history 2/2: dog.jpg (image/jpeg)]"
)

// TestConvertMessages_GeneratedMediaPlaceholder_MediaOnly verifies
// a media-only assistant turn whose generated artifact was stripped by
// pkg/runtime.stripGeneratedMediaTransform (Content and MultiContent both
// carry the placeholder text, MultiContent has no document part left)
// still produces a non-empty model output step — the placeholder text part
// must survive the conversion, not just Content.
func TestConvertMessages_GeneratedMediaPlaceholder_MediaOnly(t *testing.T) {
	t.Parallel()

	messages := []chat.Message{
		{Role: chat.MessageRoleUser, Content: "draw a cat"},
		{
			Role:    chat.MessageRoleAssistant,
			Content: generatedMediaPlaceholderText,
			MultiContent: []chat.MessagePart{
				{Type: chat.MessagePartTypeText, Text: generatedMediaPlaceholderText},
			},
		},
	}

	assert.Equal(t, []string{generatedMediaPlaceholderText}, assistantTexts(t, messages))
}

// TestConvertMessages_GeneratedMediaPlaceholder_Mixed verifies a
// mixed text+media assistant turn keeps its original text part AND gets
// the placeholder as an additional part, matching
// stripGeneratedMediaTransform's "keep original text, append placeholders"
// contract.
func TestConvertMessages_GeneratedMediaPlaceholder_Mixed(t *testing.T) {
	t.Parallel()

	messages := []chat.Message{
		{Role: chat.MessageRoleUser, Content: "draw a cat"},
		{
			Role:    chat.MessageRoleAssistant,
			Content: "here you go\n" + generatedMediaPlaceholderText,
			MultiContent: []chat.MessagePart{
				{Type: chat.MessagePartTypeText, Text: "here you go"},
				{Type: chat.MessagePartTypeText, Text: generatedMediaPlaceholderText},
			},
		},
	}

	assert.Equal(t, []string{"here you go", generatedMediaPlaceholderText}, assistantTexts(t, messages),
		"original text plus one placeholder")
}

// TestConvertMessages_GeneratedMediaPlaceholder_MultipleArtifacts_MediaOnly
// is the review's "robust multi-artifact placeholder" regression: a
// media-only turn with TWO stripped artifacts must convert to exactly two
// text contents, one per artifact, in source order — not one combined
// part and not a dropped/truncated turn.
func TestConvertMessages_GeneratedMediaPlaceholder_MultipleArtifacts_MediaOnly(t *testing.T) {
	t.Parallel()

	messages := []chat.Message{
		{Role: chat.MessageRoleUser, Content: "draw two things"},
		{
			Role:    chat.MessageRoleAssistant,
			Content: generatedMediaPlaceholderText1 + "\n" + generatedMediaPlaceholderText2,
			MultiContent: []chat.MessagePart{
				{Type: chat.MessagePartTypeText, Text: generatedMediaPlaceholderText1},
				{Type: chat.MessagePartTypeText, Text: generatedMediaPlaceholderText2},
			},
		},
	}

	assert.Equal(t, []string{generatedMediaPlaceholderText1, generatedMediaPlaceholderText2}, assistantTexts(t, messages),
		"one text per stripped artifact, in source order")
}

// TestConvertMessages_GeneratedMediaPlaceholder_MultipleArtifacts_Mixed
// is the mixed text+multi-artifact-media counterpart.
func TestConvertMessages_GeneratedMediaPlaceholder_MultipleArtifacts_Mixed(t *testing.T) {
	t.Parallel()

	messages := []chat.Message{
		{Role: chat.MessageRoleUser, Content: "draw two things"},
		{
			Role:    chat.MessageRoleAssistant,
			Content: "here you go\n" + generatedMediaPlaceholderText1 + "\n" + generatedMediaPlaceholderText2,
			MultiContent: []chat.MessagePart{
				{Type: chat.MessagePartTypeText, Text: "here you go"},
				{Type: chat.MessagePartTypeText, Text: generatedMediaPlaceholderText1},
				{Type: chat.MessagePartTypeText, Text: generatedMediaPlaceholderText2},
			},
		},
	}

	assert.Equal(t, []string{"here you go", generatedMediaPlaceholderText1, generatedMediaPlaceholderText2}, assistantTexts(t, messages),
		"original text plus one placeholder per stripped artifact")
}

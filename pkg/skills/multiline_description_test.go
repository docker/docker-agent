package skills

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The description is what the model reads to decide whether to load a skill.
func TestBugSkillDescriptionStyles(t *testing.T) {
	const want = "Fill PDF forms. Use when the user mentions a PDF form."
	for _, tt := range []struct{ name, yaml string }{
		{"control: one line", "description: Fill PDF forms. Use when the user mentions a PDF form."},
		{"folded block (>)", "description: >\n  Fill PDF forms.\n  Use when the user mentions a PDF form."},
		{"folded block (>-)", "description: >-\n  Fill PDF forms.\n  Use when the user mentions a PDF form."},
		{"plain text on the next lines", "description:\n  Fill PDF forms.\n  Use when the user mentions a PDF form."},
		{"plain text continued on the next line", "description: Fill PDF forms.\n  Use when the user mentions a PDF form."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(dir, "pdf"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "pdf", "SKILL.md"),
				[]byte("---\nname: pdf\n"+tt.yaml+"\n---\n\nBody.\n"), 0o644))

			loaded := loadSkillsFromDir(dir, false)
			require.Len(t, loaded, 1, "the skill is not listed at all")
			assert.Equal(t, want, loaded[0].Description)
		})
	}
}

func TestDescriptionParagraphsAndComments(t *testing.T) {
	for _, tc := range []struct{ name, description, want string }{
		{"folded paragraphs", "description: >-\n  First paragraph.\n\n  Second paragraph.", "First paragraph. Second paragraph."},
		{"plain comment", "description: First paragraph.\n  # Maintainer note\n  Second paragraph.", "First paragraph. Second paragraph."},
		{"quoted comment", "description: \"Fill PDF forms.\"\n  # Maintainer note", "Fill PDF forms."},
		{"block content", "description: >-\n  First paragraph.\n  # Actual content", "First paragraph. # Actual content"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			skill, ok := parseFrontmatter("---\nname: pdf\n" + tc.description + "\n---\n")
			require.True(t, ok)
			assert.Equal(t, tc.want, skill.Description)
		})
	}
}

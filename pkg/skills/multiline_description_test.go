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

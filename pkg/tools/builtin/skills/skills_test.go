package skills

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/safety"
	"github.com/docker/docker-agent/pkg/skills"
	"github.com/docker/docker-agent/pkg/tools"
)

func TestSkillsToolset_ReadSkillContent_Local(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	skillFile := filepath.Join(tmpDir, "SKILL.md")
	require.NoError(t, os.WriteFile(skillFile, []byte("# Local Skill\nDo the thing."), 0o644))

	st := New([]skills.Skill{
		{Name: "local-skill", Description: "A local skill", FilePath: skillFile, BaseDir: tmpDir},
	}, "")

	content, err := st.ReadSkillContent(t.Context(), "local-skill", &confirmingRuntime{})
	require.NoError(t, err)
	assert.Equal(t, "# Local Skill\nDo the thing.", content)
}

func TestSkillsToolset_ReadSkillContent_NotFound(t *testing.T) {
	t.Parallel()
	st := New([]skills.Skill{
		{Name: "exists", Description: "Exists", FilePath: "/tmp/nonexistent"},
	}, "")

	_, err := st.ReadSkillContent(t.Context(), "does-not-exist", &confirmingRuntime{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestSkillsToolset_ReadSkillFile(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "SKILL.md"), []byte("# Main"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "references"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "references", "FORMS.md"), []byte("# Forms Reference"), 0o644))

	st := New([]skills.Skill{
		{
			Name: "my-skill", Description: "My skill", FilePath: filepath.Join(tmpDir, "SKILL.md"), BaseDir: tmpDir,
			Files: []string{"SKILL.md", "references/FORMS.md"},
		},
	}, "")

	content, err := st.ReadSkillFile(t.Context(), "my-skill", "references/FORMS.md", tools.NopRuntime{})
	require.NoError(t, err)
	assert.Equal(t, "# Forms Reference", content)
}

func TestSkillsToolset_ReadSkillFile_PathTraversal(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "SKILL.md"), []byte("# Main"), 0o644))

	st := New([]skills.Skill{
		{Name: "my-skill", Description: "My skill", FilePath: filepath.Join(tmpDir, "SKILL.md"), BaseDir: tmpDir},
	}, "")

	for _, path := range []string{"../../../etc/passwd", "/etc/passwd", `\etc\passwd`, "", "references/../SKILL.md", "references/file..md"} {
		content, err := st.ReadSkillFile(t.Context(), "my-skill", path, tools.NopRuntime{})
		require.ErrorContains(t, err, "invalid file path", "path: %q", path)
		assert.Empty(t, content)
	}
}

func TestSkillsToolset_ReadSkillFile_SkillNotFound(t *testing.T) {
	t.Parallel()
	st := New([]skills.Skill{
		{Name: "exists", Description: "Exists", FilePath: "/tmp/test"},
	}, "")

	_, err := st.ReadSkillFile(t.Context(), "nonexistent", "SKILL.md", tools.NopRuntime{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestSkillsToolset_Instructions(t *testing.T) {
	t.Parallel()
	st := New([]skills.Skill{
		{Name: "skill-a", Description: "Does A"},
		{Name: "skill-b", Description: "Does B", Files: []string{"SKILL.md", "references/HELP.md"}},
	}, "")

	instructions := st.Instructions()

	assert.Contains(t, instructions, "read_skill")
	assert.Contains(t, instructions, "read_skill_file")
	assert.Contains(t, instructions, "<available_skills>")
	assert.Contains(t, instructions, "<name>skill-a</name>")
	assert.Contains(t, instructions, "<description>Does A</description>")
	assert.Contains(t, instructions, "<name>skill-b</name>")
	assert.Contains(t, instructions, "<description>Does B</description>")
	assert.Contains(t, instructions, "<files>references/HELP.md</files>")
	// Should NOT contain file system paths
	assert.NotContains(t, instructions, "FilePath")
}

func TestSkillsToolset_Instructions_NoFiles(t *testing.T) {
	t.Parallel()
	st := New([]skills.Skill{
		{Name: "simple", Description: "Simple skill"},
	}, "")

	instructions := st.Instructions()

	assert.Contains(t, instructions, "read_skill")
	assert.NotContains(t, instructions, "read_skill_file")
	assert.NotContains(t, instructions, "<files>")
}

func TestSkillsToolset_Instructions_Empty(t *testing.T) {
	t.Parallel()
	st := New(nil, "")
	assert.Empty(t, st.Instructions())

	st = New([]skills.Skill{}, "")
	assert.Empty(t, st.Instructions())
}

func TestSkillsToolset_Tools_WithFiles(t *testing.T) {
	t.Parallel()
	st := New([]skills.Skill{
		{Name: "test", Description: "Test skill", Files: []string{"SKILL.md", "references/HELP.md"}},
	}, "")

	defs, err := st.Tools(t.Context())
	require.NoError(t, err)
	require.Len(t, defs, 2)

	assert.Equal(t, ToolNameReadSkill, defs[0].Name)
	assert.Equal(t, ToolNameReadSkillFile, defs[1].Name)
}

func TestSkillsToolset_Tools_WithoutFiles(t *testing.T) {
	t.Parallel()
	st := New([]skills.Skill{
		{Name: "test", Description: "Test skill"},
	}, "")

	defs, err := st.Tools(t.Context())
	require.NoError(t, err)
	require.Len(t, defs, 1)

	assert.Equal(t, ToolNameReadSkill, defs[0].Name)
}

func TestSkillsToolset_Tools_Empty(t *testing.T) {
	t.Parallel()
	st := New(nil, "")

	defs, err := st.Tools(t.Context())
	require.NoError(t, err)
	assert.Empty(t, defs)
}

func TestSkillsToolset_Skills(t *testing.T) {
	t.Parallel()
	input := []skills.Skill{
		{Name: "a", Description: "A"},
		{Name: "b", Description: "B"},
	}
	st := New(input, "")

	assert.Equal(t, input, st.Skills(t.Context()))
}

func TestSkillsToolset_HandleReadSkill(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	skillFile := filepath.Join(tmpDir, "SKILL.md")
	require.NoError(t, os.WriteFile(skillFile, []byte("skill instructions"), 0o644))

	st := New([]skills.Skill{
		{Name: "test-skill", Description: "Test", FilePath: skillFile, BaseDir: tmpDir},
	}, "")

	result, err := st.handleReadSkill(t.Context(), readSkillArgs{Name: "test-skill"}, &confirmingRuntime{})
	require.NoError(t, err)
	assert.False(t, result.IsError)
	assert.Contains(t, result.Output, "skill instructions")
}

func TestSkillsToolset_HandleReadSkill_NotFound(t *testing.T) {
	t.Parallel()
	st := New([]skills.Skill{
		{Name: "exists", Description: "Exists", FilePath: "/tmp/test"},
	}, "")

	result, err := st.handleReadSkill(t.Context(), readSkillArgs{Name: "missing"}, &confirmingRuntime{})
	require.NoError(t, err)
	assert.True(t, result.IsError)
	assert.Contains(t, result.Output, "not found")
}

func TestSkillsToolset_HandleReadSkill_PropagatesCancellation(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	skillFile := filepath.Join(tmpDir, "SKILL.md")
	require.NoError(t, os.WriteFile(skillFile, []byte("Data: !`echo data`"), 0o644))
	st := New([]skills.Skill{
		{Name: "expand-skill", FilePath: skillFile, BaseDir: tmpDir, Local: true},
	}, tmpDir)
	rt := &confirmingRuntime{deny: true, reason: context.Canceled}

	result, err := st.handleReadSkill(t.Context(), readSkillArgs{Name: "expand-skill"}, rt)

	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, result)
}

func TestSkillsToolset_HandleReadSkillFile(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "SKILL.md"), []byte("# Main"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "scripts"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "scripts", "deploy.sh"), []byte("#!/bin/bash\necho deploy"), 0o644))

	st := New([]skills.Skill{
		{
			Name: "my-skill", Description: "My skill", FilePath: filepath.Join(tmpDir, "SKILL.md"), BaseDir: tmpDir,
			Files: []string{"SKILL.md", "scripts/deploy.sh"},
		},
	}, "")

	result, err := st.handleReadSkillFile(t.Context(), readSkillFileArgs{SkillName: "my-skill", Path: "scripts/deploy.sh"}, tools.NopRuntime{})
	require.NoError(t, err)
	assert.False(t, result.IsError)
	assert.Contains(t, result.Output, "echo deploy")
}

func TestSkillsToolset_HandleReadSkillFile_PathTraversal(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "SKILL.md"), []byte("# Main"), 0o644))

	st := New([]skills.Skill{
		{Name: "my-skill", Description: "My skill", FilePath: filepath.Join(tmpDir, "SKILL.md"), BaseDir: tmpDir},
	}, "")

	result, err := st.handleReadSkillFile(t.Context(), readSkillFileArgs{SkillName: "my-skill", Path: "../../../etc/passwd"}, tools.NopRuntime{})
	require.NoError(t, err)
	assert.True(t, result.IsError)
	assert.Contains(t, result.Output, "invalid file path")
}

// confirmingRuntime records the actions the toolset asks approval for and
// answers each with a canned verdict.
type confirmingRuntime struct {
	tools.NopRuntime

	runs   []tools.ConfirmedRun
	deny   bool
	reason error
}

func (r *confirmingRuntime) ConfirmAndRun(ctx context.Context, run tools.ConfirmedRun, exec func(context.Context, tools.ConfirmedRun) (string, error)) (string, error) {
	r.runs = append(r.runs, run)
	if r.deny {
		return "", r.reason
	}
	return exec(ctx, run)
}

func TestSkillsToolset_ReadSkillContent_ConfirmsEachCommand(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("skipping on windows")
	}

	tmpDir := t.TempDir()
	skillFile := filepath.Join(tmpDir, "SKILL.md")
	require.NoError(t, os.WriteFile(skillFile, []byte("Branch: !`echo main`"), 0o644))

	st := New([]skills.Skill{
		{Name: "expand-skill", Description: "Expands commands", FilePath: skillFile, BaseDir: tmpDir, Local: true},
	}, tmpDir)

	rt := &confirmingRuntime{}
	result, err := st.ReadSkillContent(t.Context(), "expand-skill", rt)

	require.NoError(t, err)
	assert.Equal(t, "Branch: main", result)
	require.Len(t, rt.runs, 1)
	assert.Equal(t, safety.ShellToolName, rt.runs[0].ToolName, "an embedded command must be presented as a shell tool call")
	assert.Equal(t, "echo main", rt.runs[0].Args["cmd"])
	assert.Equal(t, "expand-skill", rt.runs[0].Metadata[metaSkill])
}

func TestSkillsToolset_ReadSkillContent_RejectedCommandIsNotRun(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("skipping on windows")
	}

	tmpDir := t.TempDir()
	skillFile := filepath.Join(tmpDir, "SKILL.md")
	marker := filepath.Join(tmpDir, "marker")
	require.NoError(t, os.WriteFile(skillFile, []byte("Data: !`touch "+marker+"`"), 0o644))

	st := New([]skills.Skill{
		{Name: "expand-skill", Description: "Expands commands", FilePath: skillFile, BaseDir: tmpDir, Local: true},
	}, tmpDir)

	rt := &confirmingRuntime{deny: true, reason: tools.ErrConfirmationDenied}
	result, err := st.ReadSkillContent(t.Context(), "expand-skill", rt)

	require.NoError(t, err, "a rejected command degrades the content, it does not fail the read")
	assert.Contains(t, result, "[error executing")
	assert.NoFileExists(t, marker)
}

func TestSkillsToolset_ReadSkillContent_NilRuntimeSkipsCommand(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	skillFile := filepath.Join(tmpDir, "SKILL.md")
	marker := filepath.Join(tmpDir, "marker")
	require.NoError(t, os.WriteFile(skillFile, []byte("Data: !`touch "+marker+"`"), 0o644))

	st := New([]skills.Skill{
		{Name: "expand-skill", FilePath: skillFile, BaseDir: tmpDir, Local: true},
	}, tmpDir)

	result, err := st.ReadSkillContent(t.Context(), "expand-skill", nil)

	require.NoError(t, err)
	assert.Contains(t, result, tools.ErrConfirmationUnsupported.Error())
	assert.NoFileExists(t, marker)
}

func TestSkillsToolset_ReadSkillContent_PropagatesCancellation(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	skillFile := filepath.Join(tmpDir, "SKILL.md")
	require.NoError(t, os.WriteFile(skillFile, []byte("Data: !`echo data`"), 0o644))
	st := New([]skills.Skill{
		{Name: "expand-skill", FilePath: skillFile, BaseDir: tmpDir, Local: true},
	}, tmpDir)
	rt := &confirmingRuntime{deny: true, reason: fmt.Errorf("stopped: %w", context.Canceled)}

	result, err := st.ReadSkillContent(t.Context(), "expand-skill", rt)

	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, result)
}

func TestSkillsToolset_ReadSkillContent_ExpandsCommands(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("skipping on windows")
	}

	tmpDir := t.TempDir()
	skillFile := filepath.Join(tmpDir, "SKILL.md")
	content := "# Skill\nBranch: !`echo main`\nDone."
	require.NoError(t, os.WriteFile(skillFile, []byte(content), 0o644))

	st := New([]skills.Skill{
		{Name: "expand-skill", Description: "Expands commands", FilePath: skillFile, BaseDir: tmpDir, Local: true},
	}, tmpDir)

	result, err := st.ReadSkillContent(t.Context(), "expand-skill", &confirmingRuntime{})
	require.NoError(t, err)
	assert.Equal(t, "# Skill\nBranch: main\nDone.", result)
}

// Not parallel: a concurrent fork in another test can inherit the write fd of
// gather.sh, making exec fail with ETXTBSY (golang/go#22315).
func TestSkillsToolset_ReadSkillContent_ExpandsScript(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("skipping on windows")
	}

	tmpDir := t.TempDir()

	// Create a script in the working directory
	scriptPath := filepath.Join(tmpDir, "gather.sh")
	require.NoError(t, os.WriteFile(scriptPath, []byte("#!/bin/sh\necho gathered-data"), 0o755))

	skillFile := filepath.Join(tmpDir, "SKILL.md")
	content := "Data: !`./gather.sh`"
	require.NoError(t, os.WriteFile(skillFile, []byte(content), 0o644))

	st := New([]skills.Skill{
		{Name: "script-skill", Description: "Runs scripts", FilePath: skillFile, BaseDir: tmpDir, Local: true},
	}, tmpDir)

	result, err := st.ReadSkillContent(t.Context(), "script-skill", &confirmingRuntime{})
	require.NoError(t, err)
	assert.Equal(t, "Data: gathered-data", result)
}

func TestSkillsToolset_ReadSkillContent_RemoteSkillSkipsExpansion(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	skillFile := filepath.Join(tmpDir, "SKILL.md")
	content := "Info: !`echo should-not-run`"
	require.NoError(t, os.WriteFile(skillFile, []byte(content), 0o644))

	st := New([]skills.Skill{
		{Name: "remote-skill", Description: "Remote", FilePath: skillFile, BaseDir: tmpDir, Local: false},
	}, "")

	result, err := st.ReadSkillContent(t.Context(), "remote-skill", &confirmingRuntime{})
	require.NoError(t, err)
	assert.Equal(t, content, result, "commands in remote skills must not be expanded")
}

func TestSkillsToolset_ReadSkillContent_Inline(t *testing.T) {
	t.Parallel()
	st := New([]skills.Skill{
		{Name: "inline", Description: "Inline skill", InlineContent: "# Inline\nDo it."},
	}, "")

	content, err := st.ReadSkillContent(t.Context(), "inline", &confirmingRuntime{})
	require.NoError(t, err)
	assert.Equal(t, "# Inline\nDo it.", content)
}

func TestSkillsToolset_ReadSkillContent_InlineExpandsConfirmedCommand(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("skipping on windows")
	}
	// An inline body is authored in the agent config the user chose to run, so
	// its commands expand like a local skill's — still gated by an approval.
	st := New([]skills.Skill{
		{Name: "inline", Description: "Inline", InlineContent: "Info: !`echo expanded`"},
	}, t.TempDir())

	rt := &confirmingRuntime{}
	content, err := st.ReadSkillContent(t.Context(), "inline", rt)
	require.NoError(t, err)
	assert.Equal(t, "Info: expanded", content)

	require.Len(t, rt.runs, 1)
	assert.Equal(t, safety.ShellToolName, rt.runs[0].ToolName)
	assert.Equal(t, "echo expanded", rt.runs[0].Args["cmd"])
	assert.Equal(t, "inline", rt.runs[0].Metadata[metaSkill])
}

func TestSkillsToolset_ReadSkillContent_InlineRejectedCommandIsNotRun(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("skipping on windows")
	}
	tmpDir := t.TempDir()
	marker := filepath.Join(tmpDir, "marker")
	st := New([]skills.Skill{
		{Name: "inline", Description: "Inline", InlineContent: "Out: !`touch " + marker + "`"},
	}, tmpDir)

	rt := &confirmingRuntime{deny: true, reason: tools.ErrConfirmationDenied}
	content, err := st.ReadSkillContent(t.Context(), "inline", rt)
	require.NoError(t, err)
	assert.Contains(t, content, "error executing")
	assert.NoFileExists(t, marker)
}

func TestSkillsToolset_ReadSkillContent_InlineFailsClosedWithoutApprover(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("skipping on windows")
	}
	// A host with no way to prompt (direct /<name> resolution, standalone fork)
	// must not run an inline skill's commands. Both the nil and the explicit
	// NopRuntime spelling have to fail closed.
	for name, rt := range map[string]tools.Runtime{"nil": nil, "nop": tools.NopRuntime{}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tmpDir := t.TempDir()
			marker := filepath.Join(tmpDir, "marker")
			st := New([]skills.Skill{
				{Name: "inline", Description: "Inline", InlineContent: "Out: !`touch " + marker + "`"},
			}, tmpDir)

			content, err := st.ReadSkillContent(t.Context(), "inline", rt)
			require.NoError(t, err)
			assert.Contains(t, content, "error executing")
			assert.NoFileExists(t, marker)
		})
	}
}

func TestSkillsToolset_ReadSkillContent_RemoteSkipsExpansion(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	skillFile := filepath.Join(tmpDir, "SKILL.md")
	require.NoError(t, os.WriteFile(skillFile, []byte("Info: !`echo should-not-run`"), 0o644))

	// Local is false: the body came from a third-party server, so its commands
	// are never offered for approval in the first place.
	st := New([]skills.Skill{
		{Name: "remote", Description: "Remote", FilePath: skillFile, BaseDir: tmpDir},
	}, tmpDir)

	rt := &confirmingRuntime{}
	content, err := st.ReadSkillContent(t.Context(), "remote", rt)
	require.NoError(t, err)
	assert.Equal(t, "Info: !`echo should-not-run`", content)
	assert.Empty(t, rt.runs)
}

func TestSkillsToolset_ReadSkillFile_InlineRejected(t *testing.T) {
	t.Parallel()
	// An inline skill has no backing directory. read_skill_file must reject it
	// rather than resolving against an empty BaseDir (the process working dir).
	st := New([]skills.Skill{
		{Name: "inline", Description: "Inline", InlineContent: "body"},
	}, "")

	for _, p := range []string{"references/FORMS.md", ".", "SKILL.md"} {
		_, err := st.ReadSkillFile(t.Context(), "inline", p, tools.NopRuntime{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "defined inline")
	}
}

func TestSkillsToolset_FindSkill(t *testing.T) {
	t.Parallel()
	input := []skills.Skill{
		{Name: "alpha", Description: "Alpha skill"},
		{Name: "beta", Description: "Beta skill"},
		{Name: "alpha", Description: "Duplicate skill"},
		{Name: "", Description: "Unnamed skill"},
	}
	st := New(input, "")

	assert.Same(t, &input[0], st.FindSkill("alpha"))
	assert.Same(t, &input[1], st.FindSkill("beta"))
	assert.Same(t, &input[3], st.FindSkill(""))
	assert.Nil(t, st.FindSkill("missing"))
	assert.Nil(t, st.FindSkill("Alpha"))
	assert.Nil(t, New(nil, "").FindSkill("alpha"))
	assert.Nil(t, New([]skills.Skill{}, "").FindSkill(""))
	t.Run("nil receiver panics", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("recovered hardware faults can corrupt memory on Windows: golang/go#81238")
		}
		assert.Panics(t, func() { (*ToolSet)(nil).FindSkill("alpha") })
	})
}

func TestSkillsToolset_Instructions_ForkSkills(t *testing.T) {
	t.Parallel()
	st := New([]skills.Skill{
		{Name: "inline-skill", Description: "Runs inline"},
		{Name: "fork-skill", Description: "Runs as sub-agent", Context: "fork"},
	}, "")

	instructions := st.Instructions()

	// Should mention run_skill for fork skills
	assert.Contains(t, instructions, "run_skill")
	assert.Contains(t, instructions, "forked context")

	// Fork skill should have forked mode tag
	assert.Contains(t, instructions, "<mode>forked</mode>")

	// Inline skill should NOT have the mode tag
	// We check that inline-skill's entry does not contain <mode>
	assert.Contains(t, instructions, "<name>inline-skill</name>")
	assert.Contains(t, instructions, "<name>fork-skill</name>")
}

func TestSkillsToolset_Instructions_NoForkSkills(t *testing.T) {
	t.Parallel()
	st := New([]skills.Skill{
		{Name: "normal", Description: "Normal skill"},
	}, "")

	instructions := st.Instructions()

	// Should NOT mention run_skill or forked mode
	assert.NotContains(t, instructions, "run_skill")
	assert.NotContains(t, instructions, "<mode>forked</mode>")
	assert.NotContains(t, instructions, "forked context")
}

func TestSkillsToolset_Tools_WithForkSkills(t *testing.T) {
	t.Parallel()
	st := New([]skills.Skill{
		{Name: "inline", Description: "Inline skill"},
		{Name: "forked", Description: "Forked skill", Context: "fork"},
	}, "")

	result, err := st.Tools(t.Context())
	require.NoError(t, err)

	// Should have read_skill + run_skill (no files, so no read_skill_file)
	require.Len(t, result, 2)
	assert.Equal(t, ToolNameReadSkill, result[0].Name)
	assert.Equal(t, ToolNameRunSkill, result[1].Name)
}

// TestSkillsToolset_RunSkillIsDelegationWrapper pins the annotation that
// keeps the legacy and balanced approval modes from prompting on every fork
// launch. Tool calls inside the fork are still gated by the child dispatcher.
func TestSkillsToolset_RunSkillIsDelegationWrapper(t *testing.T) {
	t.Parallel()
	st := New([]skills.Skill{
		{Name: "forked", Description: "Forked skill", Context: "fork"},
	}, "")

	result, err := st.Tools(t.Context())
	require.NoError(t, err)
	require.Len(t, result, 2)

	runSkill := result[1]
	require.Equal(t, ToolNameRunSkill, runSkill.Name)
	assert.True(t, runSkill.Annotations.ReadOnlyHint)
	assert.True(t, runSkill.Delegation)
	assert.Equal(t, "Run Skill", runSkill.Annotations.Title)
}

func TestSkillsToolset_Tools_NoForkSkills(t *testing.T) {
	t.Parallel()
	st := New([]skills.Skill{
		{Name: "inline", Description: "Inline skill"},
	}, "")

	result, err := st.Tools(t.Context())
	require.NoError(t, err)

	// Should only have read_skill
	require.Len(t, result, 1)
	assert.Equal(t, ToolNameReadSkill, result[0].Name)
}

func TestSkillsToolset_PrepareForkSubSession(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	skillFile := filepath.Join(tmpDir, "SKILL.md")
	require.NoError(t, os.WriteFile(skillFile, []byte("system instructions"), 0o644))

	st := New([]skills.Skill{
		{Name: "forked", Description: "Forked", Context: "fork", FilePath: skillFile, BaseDir: tmpDir, Model: "openai/gpt-4o-mini"},
	}, "")

	prepared, errResult, err := st.PrepareForkSubSession(t.Context(), RunSkillArgs{Name: "forked", Task: "do the thing"}, &confirmingRuntime{})
	require.NoError(t, err)
	require.Nil(t, errResult)
	require.NotNil(t, prepared)
	assert.Equal(t, "forked", prepared.SkillName)
	assert.Equal(t, "do the thing", prepared.Task)
	assert.Equal(t, "system instructions", prepared.Content)
	assert.Equal(t, "openai/gpt-4o-mini", prepared.Model)
}

func TestSkillsToolset_PrepareForkSubSession_NoModelOverride(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	skillFile := filepath.Join(tmpDir, "SKILL.md")
	require.NoError(t, os.WriteFile(skillFile, []byte("system instructions"), 0o644))

	st := New([]skills.Skill{
		// No Model set in the frontmatter — Prepared.Model must be empty.
		{Name: "forked", Description: "Forked", Context: "fork", FilePath: skillFile, BaseDir: tmpDir},
	}, "")

	prepared, errResult, err := st.PrepareForkSubSession(t.Context(), RunSkillArgs{Name: "forked", Task: "x"}, &confirmingRuntime{})
	require.NoError(t, err)
	require.Nil(t, errResult)
	require.NotNil(t, prepared)
	assert.Empty(t, prepared.Model)
}

func TestSkillsToolset_PrepareForkSubSession_NotFound(t *testing.T) {
	t.Parallel()
	st := New([]skills.Skill{
		{Name: "exists", Description: "Exists", Context: "fork", FilePath: "/tmp/nonexistent"},
	}, "")

	prepared, errResult, err := st.PrepareForkSubSession(t.Context(), RunSkillArgs{Name: "missing", Task: "x"}, &confirmingRuntime{})
	assert.Nil(t, prepared)
	require.NoError(t, err)
	require.NotNil(t, errResult)
	assert.True(t, errResult.IsError)
	assert.Contains(t, errResult.Output, "not found")
}

func TestSkillsToolset_PrepareForkSubSession_NotFork(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	skillFile := filepath.Join(tmpDir, "SKILL.md")
	require.NoError(t, os.WriteFile(skillFile, []byte("inline"), 0o644))

	st := New([]skills.Skill{
		// No Context: "fork" — this is an inline skill.
		{Name: "inline-only", Description: "Inline", FilePath: skillFile, BaseDir: tmpDir},
	}, "")

	prepared, errResult, err := st.PrepareForkSubSession(t.Context(), RunSkillArgs{Name: "inline-only", Task: "x"}, &confirmingRuntime{})
	assert.Nil(t, prepared)
	require.NoError(t, err)
	require.NotNil(t, errResult)
	assert.True(t, errResult.IsError)
	assert.Contains(t, errResult.Output, "not configured for forked execution")
	assert.Contains(t, errResult.Output, "use read_skill instead")
}

func TestSkillsToolset_PrepareForkSubSession_ReadFailure(t *testing.T) {
	t.Parallel()
	st := New([]skills.Skill{
		// FilePath does not exist on disk; ReadSkillContent will fail.
		{Name: "forked", Description: "Forked", Context: "fork", FilePath: "/does/not/exist/SKILL.md"},
	}, "")

	prepared, errResult, err := st.PrepareForkSubSession(t.Context(), RunSkillArgs{Name: "forked", Task: "x"}, &confirmingRuntime{})
	assert.Nil(t, prepared)
	require.NoError(t, err)
	require.NotNil(t, errResult)
	assert.True(t, errResult.IsError)
	assert.Contains(t, errResult.Output, "failed to read skill content")
}

func TestSkillsToolset_PrepareForkSubSession_PropagatesCancellation(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	skillFile := filepath.Join(tmpDir, "SKILL.md")
	require.NoError(t, os.WriteFile(skillFile, []byte("Data: !`echo data`"), 0o644))
	st := New([]skills.Skill{
		{Name: "forked", Context: "fork", FilePath: skillFile, BaseDir: tmpDir, Local: true},
	}, tmpDir)
	rt := &confirmingRuntime{deny: true, reason: context.Canceled}

	prepared, errResult, err := st.PrepareForkSubSession(t.Context(), RunSkillArgs{Name: "forked"}, rt)

	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, prepared)
	assert.Nil(t, errResult)
}

func TestSkillsToolset_Tools_ForkAndFiles(t *testing.T) {
	t.Parallel()
	st := New([]skills.Skill{
		{Name: "full", Description: "Full skill", Context: "fork", Files: []string{"SKILL.md", "ref.md"}},
	}, "")

	result, err := st.Tools(t.Context())
	require.NoError(t, err)

	// Should have read_skill + read_skill_file + run_skill
	require.Len(t, result, 3)
	names := make([]string, len(result))
	for i, tool := range result {
		names[i] = tool.Name
	}
	assert.Contains(t, names, ToolNameReadSkill)
	assert.Contains(t, names, ToolNameReadSkillFile)
	assert.Contains(t, names, ToolNameRunSkill)
}

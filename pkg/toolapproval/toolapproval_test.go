package toolapproval

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/docker/docker-agent/pkg/runtime"
)

func TestResumeRequest(t *testing.T) {
	t.Parallel()

	assert.Equal(t, runtime.ResumeApprove(), ResumeRequest(Approve, "", "shell:cmd=ls*"))
	assert.Equal(t, runtime.ResumeApproveTool("shell:cmd=ls*"), ResumeRequest(ApproveInContext, "", "shell:cmd=ls*"))
	assert.Equal(t, runtime.ResumeReject("no"), ResumeRequest(Reject, "no", "shell:cmd=ls*"))
	assert.Equal(t, runtime.ResumeReject(""), ResumeRequest("unknown", "", "shell:cmd=ls*"))
	// Without a grant, approve-in-context must not grant the whole tool.
	assert.Equal(t, runtime.ResumeReject("why"), ResumeRequest(ApproveInContext, "why", ""))
}

func TestResponseSchema(t *testing.T) {
	t.Parallel()

	scoped := ResponseSchema("lookup", "thread (threadId)")["properties"].(map[string]any)["decision"].(map[string]any)
	assert.Equal(t, []any{Approve, ApproveInContext, Reject}, scoped["enum"])
	assert.Contains(t, scoped["description"], `matching "lookup" in this thread (threadId)`)

	unscoped := ResponseSchema("", "thread (threadId)")["properties"].(map[string]any)["decision"].(map[string]any)
	assert.Equal(t, []any{Approve, Reject}, unscoped["enum"])
}

func TestDecodeArgs(t *testing.T) {
	t.Parallel()

	args, ok := DecodeArgs(` {"cmd":"ls"} `)
	assert.True(t, ok)
	assert.Equal(t, map[string]any{"cmd": "ls"}, args)
	for _, raw := range []string{`{"cmd":`, `[]`, `null`, `"ls"`} {
		_, ok := DecodeArgs(raw)
		assert.False(t, ok, raw)
	}
	args, ok = DecodeArgs("  ")
	assert.True(t, ok)
	assert.Nil(t, args)
}

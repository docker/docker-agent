package acp

import (
	"unicode"
	"unicode/utf8"

	"github.com/coder/acp-go-sdk"
)

func validToolName(name string) (string, bool) {
	if name == "" || len(name) > 1024 || !utf8.ValidString(name) {
		return "", false
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "", false
		}
	}
	return name, true
}

func withValidStartName(name string) acp.ToolCallStartOpt {
	if valid, ok := validToolName(name); ok {
		return acp.WithStartName(valid)
	}
	return func(*acp.SessionUpdateToolCall) {}
}

func withValidUpdateName(name string) acp.ToolCallUpdateOpt {
	if valid, ok := validToolName(name); ok {
		return acp.WithUpdateName(valid)
	}
	return func(*acp.SessionToolCallUpdate) {}
}

func patchValidToolName(name string) acp.Patch[string] {
	if valid, ok := validToolName(name); ok {
		return acp.PatchSet(valid)
	}
	return acp.Patch[string]{}
}

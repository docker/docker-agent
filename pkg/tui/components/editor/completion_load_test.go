package editor

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/tui/components/completion"
	"github.com/docker/docker-agent/pkg/tui/components/editor/completions"
)

func TestCloseCancelsPendingFileOpen(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"delete trigger", "space", "history"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			e := New(nil).(*editor)
			open := e.startCompletion(completions.NewFileCompletionAt(t.Context(), t.TempDir()))
			require.NotNil(t, e.fileLoader)
			switch action {
			case "history":
				e.EnterHistorySearch()
			case "space":
				e.textarea.SetValue("@file ")
				e.textarea.MoveToEnd()
				e.updateCompletionQuery()
			default:
				e.updateCompletionQuery()
			}
			assert.Nil(t, e.fileLoader)
			popup := completion.New()
			popup.Update(open())
			assert.False(t, popup.Open())
		})
	}
}

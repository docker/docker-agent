package testutil

import (
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
)

func TestIsTickCmd(t *testing.T) {
	t.Parallel()
	assert.True(t, isTickCmd(tea.Tick(time.Hour, func(time.Time) tea.Msg { return "tick" })))
	assert.True(t, isTickCmd(tea.Every(time.Hour, func(time.Time) tea.Msg { return "every" })))
	assert.False(t, isTickCmd(func() tea.Msg { return "plain" }))
	assert.False(t, isTickCmd(nil))
}

func TestCollectMsgsSkipsTickCmd(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		batch := tea.Batch(
			tea.Tick(time.Hour, func(time.Time) tea.Msg { return "tick" }),
			tea.Every(time.Hour, func(time.Time) tea.Msg { return "every" }),
			func() tea.Msg { return "immediate" },
		)
		seq := tea.Sequence(
			tea.Tick(time.Hour, func(time.Time) tea.Msg { return "seq-tick" }),
			func() tea.Msg { return "seq-immediate" },
		)
		allTickBatch := tea.Batch(
			tea.Tick(time.Hour, func(time.Time) tea.Msg { return "tick" }),
			tea.Every(time.Hour, func(time.Time) tea.Msg { return "every" }),
		)
		allTickSeq := tea.Sequence(
			tea.Tick(time.Hour, func(time.Time) tea.Msg { return "seq-tick" }),
			tea.Every(time.Hour, func(time.Time) tea.Msg { return "seq-every" }),
		)

		assert.Equal(t, []tea.Msg{"immediate"}, CollectMsgs(batch))
		assert.Equal(t, []tea.Msg{"seq-immediate"}, CollectMsgs(seq))
		assert.Empty(t, CollectMsgs(allTickBatch))
		assert.Empty(t, CollectMsgs(allTickSeq))
	})
}

func TestCollectAllMsgsIncludesTickCmd(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		cmd := tea.Batch(
			tea.Tick(10*time.Millisecond, func(time.Time) tea.Msg { return "tick" }),
			func() tea.Msg { return "immediate" },
		)
		assert.Equal(t, []tea.Msg{"tick", "immediate"}, CollectAllMsgs(cmd))
	})
}

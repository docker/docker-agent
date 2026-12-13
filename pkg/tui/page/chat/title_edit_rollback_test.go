package chat

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/animation"
	msgtypes "github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/service"
)

type failingTitleUpdateRuntime struct {
	queueTestRuntime

	err   error
	calls *atomic.Int32
}

func (r failingTitleUpdateRuntime) UpdateSessionTitle(context.Context, *session.Session, string) error {
	if r.calls != nil {
		r.calls.Add(1)
	}
	return r.err
}

func TestChatPage_FailedInlineTitleEditRollsBackSidebarPin(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	sess := session.New(session.WithID("root"))
	a := app.New(ctx, failingTitleUpdateRuntime{err: errors.New("server unreachable")}, sess)
	ss := service.NewSessionState(sess)
	page := New(animation.NewRuntime(), ctx, a, ss)
	cp := page.(*chatPage)
	cp.SetRoutingID("tab-1")
	_ = cp.SetSize(120, 40)

	// Initial automatic title v1.
	_, _ = cp.Update(runtime.SessionTitleVersioned("root", "Auto Title V1", 1, session.TitleSourceAuto))
	assert.Contains(t, cp.sidebar.View(), "Auto Title V1")

	// Start inline editing, append text, and commit via Enter.
	cp.sidebar.BeginTitleEdit()
	for _, r := range " - Failed" {
		cp.sidebar.UpdateTitleInput(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	edited := cp.sidebar.CommitTitleEdit()
	editID := cp.sidebar.PendingTitleEditID()
	require.Equal(t, "Auto Title V1 - Failed", edited)
	assert.Contains(t, cp.sidebar.View(), "Auto Title V1 - Failed")

	// Persistence fails and returns a RoutedMsg targeting tab-1.
	cmd := cp.persistSessionTitle(edited, editID)
	require.NotNil(t, cmd)
	msg := cmd()
	routed, ok := msg.(msgtypes.RoutedMsg)
	require.True(t, ok, "failure result must be wrapped in RoutedMsg for tab routing")
	assert.Equal(t, "tab-1", routed.SessionID)
	require.IsType(t, titlePersistFailedMsg{}, routed.Inner)

	// Delivering the unwrapped failure message rolls back the sidebar title and manual pin.
	_, _ = cp.Update(routed.Inner)
	assert.Contains(t, cp.sidebar.View(), "Auto Title V1")
	assert.NotContains(t, cp.sidebar.View(), "Auto Title V1 - Failed")

	// A subsequent valid automatic refinement v2 must now be accepted by the sidebar.
	_, _ = cp.Update(runtime.SessionTitleVersioned("root", "Refined Auto V2", 2, session.TitleSourceAuto))
	assert.Contains(t, cp.sidebar.View(), "Refined Auto V2")
}

func TestChatPage_BlankInlineTitleSubmissionDoesNotPersistOrRollbackPriorEdit(t *testing.T) {
	t.Parallel()

	t.Run("while prior edit is pending", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		var calls atomic.Int32
		sess := session.New(session.WithID("root"))
		a := app.New(ctx, failingTitleUpdateRuntime{
			err:   errors.New("transient error"),
			calls: &calls,
		}, sess)
		ss := service.NewSessionState(sess)
		page := New(animation.NewRuntime(), ctx, a, ss)
		cp := page.(*chatPage)
		cp.SetRoutingID("tab-1")
		_ = cp.SetSize(120, 40)

		// Confirmed automatic title v1.
		_, _ = cp.Update(runtime.SessionTitleVersioned("root", "Auto Title V1", 1, session.TitleSourceAuto))

		// Commit an optimistic edit via Enter; leave its persist cmd unexecuted (in flight).
		cp.sidebar.BeginTitleEdit()
		for range len("Auto Title V1") {
			cp.sidebar.UpdateTitleInput(tea.KeyPressMsg{Code: tea.KeyBackspace})
		}
		for _, r := range "Pending Edit" {
			cp.sidebar.UpdateTitleInput(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
		_, firstCmd := cp.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		require.NotNil(t, firstCmd)
		pendingID := cp.sidebar.PendingTitleEditID()
		require.NotZero(t, pendingID)
		assert.Contains(t, cp.sidebar.View(), "Pending Edit")

		// Re-open inline editing while the first edit is still pending, clear to
		// whitespace only, and press Enter.
		cp.sidebar.BeginTitleEdit()
		for range len("Pending Edit") {
			cp.sidebar.UpdateTitleInput(tea.KeyPressMsg{Code: tea.KeyBackspace})
		}
		for _, r := range "   " {
			cp.sidebar.UpdateTitleInput(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
		_, blankCmd := cp.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		assert.False(t, cp.sidebar.IsEditingTitle())
		assert.Equal(t, pendingID, cp.sidebar.PendingTitleEditID(), "blank submission must keep prior pending edit ID unchanged")
		assert.Contains(t, cp.sidebar.View(), "Pending Edit")

		// Executing the command from the blank submission must only return focus,
		// never persist or trigger a rollback of the prior pending edit.
		require.NotNil(t, blankCmd)
		msg := blankCmd()
		assert.Equal(t, msgtypes.RequestFocusMsg{Target: msgtypes.PanelEditor}, msg)
		assert.Zero(t, calls.Load(), "blank inline submission must not call UpdateSessionTitle")
		assert.Contains(t, cp.sidebar.View(), "Pending Edit")
	})

	t.Run("with no pending edit", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		var calls atomic.Int32
		sess := session.New(session.WithID("root"))
		a := app.New(ctx, failingTitleUpdateRuntime{
			err:   errors.New("should not be called"),
			calls: &calls,
		}, sess)
		ss := service.NewSessionState(sess)
		page := New(animation.NewRuntime(), ctx, a, ss)
		cp := page.(*chatPage)
		cp.SetRoutingID("tab-1")
		_ = cp.SetSize(120, 40)

		// Confirmed automatic title v1.
		_, _ = cp.Update(runtime.SessionTitleVersioned("root", "Auto Title V1", 1, session.TitleSourceAuto))

		// Open inline edit, clear to empty, and press Enter.
		cp.sidebar.BeginTitleEdit()
		for range len("Auto Title V1") {
			cp.sidebar.UpdateTitleInput(tea.KeyPressMsg{Code: tea.KeyBackspace})
		}
		_, blankCmd := cp.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		assert.False(t, cp.sidebar.IsEditingTitle())
		assert.Zero(t, cp.sidebar.PendingTitleEditID())

		require.NotNil(t, blankCmd)
		assert.Equal(t, msgtypes.RequestFocusMsg{Target: msgtypes.PanelEditor}, blankCmd())
		assert.Zero(t, calls.Load(), "blank inline submission must not call UpdateSessionTitle")

		// Existing automatic title remains unpinned so subsequent auto refinement v2 applies.
		_, _ = cp.Update(runtime.SessionTitleVersioned("root", "Refined Auto V2", 2, session.TitleSourceAuto))
		assert.Contains(t, cp.sidebar.View(), "Refined Auto V2")
	})
}

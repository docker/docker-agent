package sidebar

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/service"
)

func TestSidebar_TitleEditStateTransitions(t *testing.T) {
	t.Parallel()

	sess := session.New()
	sessionState := service.NewSessionState(sess)
	sb := New(animation.NewRuntime(), t.Context(), sessionState)

	// Initially not editing
	assert.False(t, sb.IsEditingTitle(), "should not be editing initially")

	// Begin editing
	sb.BeginTitleEdit()
	assert.True(t, sb.IsEditingTitle(), "should be editing after BeginTitleEdit")

	// Cancel editing
	sb.CancelTitleEdit()
	assert.False(t, sb.IsEditingTitle(), "should not be editing after CancelTitleEdit")

	// Begin editing again
	sb.BeginTitleEdit()
	assert.True(t, sb.IsEditingTitle(), "should be editing after second BeginTitleEdit")

	// Commit editing
	title := sb.CommitTitleEdit()
	assert.False(t, sb.IsEditingTitle(), "should not be editing after CommitTitleEdit")
	require.NotEmpty(t, title, "committed title should not be empty")
}

func TestSidebar_TitleEditPreservesInput(t *testing.T) {
	t.Parallel()

	sess := session.New()
	sessionState := service.NewSessionState(sess)
	sb := New(animation.NewRuntime(), t.Context(), sessionState)

	// Set initial title by simulating session load
	m := sb.(*model)
	m.sessionTitle = "Original Title"

	// Begin editing - should populate input with current title
	sb.BeginTitleEdit()

	// The input should have the original title
	assert.Equal(t, "Original Title", m.titleInput.Value())

	// Commit should return the title
	title := sb.CommitTitleEdit()
	assert.Equal(t, "Original Title", title)
}

func TestSidebar_TitleEditCancelRestoresOriginal(t *testing.T) {
	t.Parallel()

	sess := session.New()
	sessionState := service.NewSessionState(sess)
	sb := New(animation.NewRuntime(), t.Context(), sessionState)

	// Set initial title
	m := sb.(*model)
	m.sessionTitle = "Original Title"

	// Begin editing
	sb.BeginTitleEdit()

	// Simulate typing a new title
	m.titleInput.SetValue("New Title")

	// Cancel should not change the session title
	sb.CancelTitleEdit()
	assert.Equal(t, "Original Title", m.sessionTitle, "cancel should preserve original title")
}

func TestSidebar_HandleClickType(t *testing.T) {
	t.Parallel()

	sess := session.New()
	sessionState := service.NewSessionState(sess)
	sb := New(animation.NewRuntime(), t.Context(), sessionState)

	m := sb.(*model)
	m.sessionHasContent = true // Enable star visibility

	// Default PaddingLeft is 1, so coordinates need to account for this
	paddingLeft := m.layoutCfg.PaddingLeft // 1

	// In vertical mode, the title line is at verticalStarY
	// Click on the star area (adjusted x = 0-2, so raw x = 1-3)
	result, _ := sb.HandleClickType(paddingLeft+1, verticalStarY)
	assert.Equal(t, ClickStar, result, "click on star area should return ClickStar")

	// Set up a title with titleGenerated=true so ClickTitle can be returned
	m.sessionTitle = "Hi"
	m.titleGenerated = true

	// Click anywhere on the title area (after star) should return ClickTitle
	// Star "☆ " = 2 chars, so title area starts at position 2
	titleX := paddingLeft + 3 // middle of title
	result, _ = sb.HandleClickType(titleX, verticalStarY)
	assert.Equal(t, ClickTitle, result, "click on title area should return ClickTitle")

	// Click at the end (where pencil icon is) should also return ClickTitle
	pencilX := paddingLeft + 4
	result, _ = sb.HandleClickType(pencilX, verticalStarY)
	assert.Equal(t, ClickTitle, result, "click on pencil icon area should return ClickTitle")

	// Click elsewhere (wrong y)
	result, _ = sb.HandleClickType(10, 0)
	assert.Equal(t, ClickNone, result, "click elsewhere should return ClickNone")
}

func TestSidebar_TitleRegenerating(t *testing.T) {
	t.Parallel()

	sess := session.New()
	sessionState := service.NewSessionState(sess)
	sb := New(animation.NewRuntime(), t.Context(), sessionState)

	m := sb.(*model)
	m.sessionTitle = "Original Title"

	// Initially not regenerating
	assert.False(t, m.titleRegenerating, "should not be regenerating initially")
	assert.False(t, m.needsSpinner(), "should not need spinner initially")

	// Start regenerating. The spinner registers with the shared animation
	// coordinator; the returned command carries the first global tick only
	// when no other animation is running, so assert on the model-local
	// registration instead: parallel tests may hold coordinator
	// registrations of their own.
	_ = sb.SetTitleRegenerating(true)
	assert.True(t, m.titleRegenerating, "should be regenerating after SetTitleRegenerating(true)")
	assert.True(t, m.needsSpinner(), "should need spinner when regenerating")
	assert.True(t, m.spinnerActive, "should register the spinner")

	// Stop regenerating
	cmd := sb.SetTitleRegenerating(false)
	assert.False(t, m.titleRegenerating, "should not be regenerating after SetTitleRegenerating(false)")
	assert.False(t, m.needsSpinner(), "should not need spinner after stopping regeneration")
	assert.Nil(t, cmd, "should return nil command when stopping")
}

func TestSidebar_HandleClickType_WrappedTitle_Collapsed(t *testing.T) {
	t.Parallel()

	sess := session.New()
	sessionState := service.NewSessionState(sess)
	sb := New(animation.NewRuntime(), t.Context(), sessionState)

	m := sb.(*model)
	m.sessionHasContent = true
	m.titleGenerated = true
	m.mode = ModeCollapsed

	// Set a narrow width that will cause wrapping
	m.width = 10

	// Use a title long enough to wrap: "☆ " (2) + "LongTitle" (9) + " ✎" (2) = 13 chars
	m.sessionTitle = "LongTitle"

	paddingLeft := m.layoutCfg.PaddingLeft // 1

	// Title wraps to multiple lines - clicks on any title line should return ClickTitle
	titleLines := m.titleLineCount()
	assert.Greater(t, titleLines, 1, "title should wrap to multiple lines")

	// Click on line 0 (first title line) after star should return ClickTitle
	result, _ := sb.HandleClickType(paddingLeft+3, 0)
	assert.Equal(t, ClickTitle, result, "click on first title line should return ClickTitle")

	// Click on line 1 (wrapped title line) should also return ClickTitle
	result, _ = sb.HandleClickType(paddingLeft+1, 1)
	assert.Equal(t, ClickTitle, result, "click on wrapped title line should return ClickTitle")

	// Star should still be clickable on line 0
	result, _ = sb.HandleClickType(paddingLeft+1, 0)
	assert.Equal(t, ClickStar, result, "star should still be clickable on line 0")
}

func TestSidebar_HandleClickType_WrappedTitle_Vertical(t *testing.T) {
	t.Parallel()

	sess := session.New()
	sessionState := service.NewSessionState(sess)
	sb := New(animation.NewRuntime(), t.Context(), sessionState)

	m := sb.(*model)
	m.sessionHasContent = true
	m.titleGenerated = true
	m.mode = ModeVertical

	// Set a narrow width that will cause wrapping
	m.width = 10

	// Use a title long enough to wrap
	m.sessionTitle = "LongTitle"

	paddingLeft := m.layoutCfg.PaddingLeft // 1

	// Title wraps to multiple lines
	titleLines := m.titleLineCount()
	assert.Greater(t, titleLines, 1, "title should wrap to multiple lines")

	// In vertical mode, title starts at verticalStarY
	// Click on verticalStarY (first title line) after star should return ClickTitle
	result, _ := sb.HandleClickType(paddingLeft+3, verticalStarY)
	assert.Equal(t, ClickTitle, result, "click on first title line should return ClickTitle")

	// Click on verticalStarY+1 (wrapped title line) should also return ClickTitle
	result, _ = sb.HandleClickType(paddingLeft+1, verticalStarY+1)
	assert.Equal(t, ClickTitle, result, "click on wrapped title line should return ClickTitle")

	// Star should still be clickable on verticalStarY
	result, _ = sb.HandleClickType(paddingLeft+1, verticalStarY)
	assert.Equal(t, ClickStar, result, "star should still be clickable on verticalStarY")
}

func TestSidebar_HandleClickType_NoWrap(t *testing.T) {
	t.Parallel()

	sess := session.New()
	sessionState := service.NewSessionState(sess)
	sb := New(animation.NewRuntime(), t.Context(), sessionState)

	m := sb.(*model)
	m.sessionHasContent = true
	m.titleGenerated = true
	m.mode = ModeVertical

	// Use a wide enough width that title won't wrap
	m.width = 50

	// Short title that won't wrap
	m.sessionTitle = "Hi"

	paddingLeft := m.layoutCfg.PaddingLeft

	// Title should be on a single line
	titleLines := m.titleLineCount()
	assert.Equal(t, 1, titleLines, "title should be on single line when it doesn't wrap")

	// Click on the title area should return ClickTitle
	result, _ := sb.HandleClickType(paddingLeft+3, verticalStarY)
	assert.Equal(t, ClickTitle, result, "click on title should return ClickTitle")

	// Star should still be clickable
	result, _ = sb.HandleClickType(paddingLeft+1, verticalStarY)
	assert.Equal(t, ClickStar, result, "star should still be clickable")
}

func TestSidebar_HandleClickType_WorkingDir_Vertical(t *testing.T) {
	t.Parallel()

	sess := session.New()
	sessionState := service.NewSessionState(sess)
	sb := New(animation.NewRuntime(), t.Context(), sessionState)

	m := sb.(*model)
	m.sessionHasContent = true
	m.titleGenerated = true
	m.mode = ModeVertical
	m.width = 50
	m.sessionTitle = "Hi"
	m.workingDirectory = "~/projects/myapp"

	paddingLeft := m.layoutCfg.PaddingLeft

	// In vertical mode, working dir is at verticalStarY + titleLineCount + 1 (empty separator)
	titleLines := m.titleLineCount()
	wdY := verticalStarY + titleLines + 1

	// Click on the working directory line
	result, _ := sb.HandleClickType(paddingLeft+3, wdY)
	assert.Equal(t, ClickWorkingDir, result, "click on working dir line should return ClickWorkingDir")

	// Click on the title line should still return ClickTitle
	result, _ = sb.HandleClickType(paddingLeft+3, verticalStarY)
	assert.Equal(t, ClickTitle, result, "click on title should still return ClickTitle")

	// Click on the empty separator line should return ClickNone
	result, _ = sb.HandleClickType(paddingLeft+3, verticalStarY+titleLines)
	assert.Equal(t, ClickNone, result, "click on separator line should return ClickNone")
}

func TestSidebar_HandleClickType_WorkingDir_Collapsed(t *testing.T) {
	t.Parallel()

	sess := session.New()
	sessionState := service.NewSessionState(sess)
	sb := New(animation.NewRuntime(), t.Context(), sessionState)

	m := sb.(*model)
	m.sessionHasContent = true
	m.titleGenerated = true
	m.mode = ModeCollapsed
	m.width = 50
	m.sessionTitle = "Hi"
	m.workingDirectory = "~/projects/myapp"

	paddingLeft := m.layoutCfg.PaddingLeft

	// In collapsed mode, title occupies 1 line, then working dir
	titleLines := m.titleLineCount()
	assert.Equal(t, 1, titleLines, "title should be on single line")

	// Click on the working directory line (right after title)
	result, _ := sb.HandleClickType(paddingLeft+3, titleLines)
	assert.Equal(t, ClickWorkingDir, result, "click on working dir line should return ClickWorkingDir")

	// Click on the title should still return ClickTitle
	result, _ = sb.HandleClickType(paddingLeft+3, 0)
	assert.Equal(t, ClickTitle, result, "click on title should still return ClickTitle")
}

func TestSidebar_HandleClickType_HiddenPath_Vertical(t *testing.T) {
	t.Parallel()

	sess := session.New()
	sessionState := service.NewSessionState(sess)
	sb := New(animation.NewRuntime(), t.Context(), sessionState)

	m := sb.(*model)
	m.sessionHasContent = true
	m.titleGenerated = true
	m.mode = ModeVertical
	m.width = 50
	m.sessionTitle = "Hi"
	m.workingDirectory = "~/projects/myapp"
	m.SetSectionVisibility(SectionVisibility{HideSessionPath: true})

	paddingLeft := m.layoutCfg.PaddingLeft
	wdY := verticalStarY + m.titleLineCount() + 1

	// The line where the path used to be must not keep a copyable hit target.
	result, _ := sb.HandleClickType(paddingLeft+3, wdY)
	assert.Equal(t, ClickNone, result, "a hidden path must not be clickable")

	result, _ = sb.HandleClickType(paddingLeft+3, verticalStarY)
	assert.Equal(t, ClickTitle, result, "the title stays clickable")
}

func TestSidebar_HandleClickType_HiddenPath_Collapsed(t *testing.T) {
	t.Parallel()

	sess := session.New()
	sessionState := service.NewSessionState(sess)
	sb := New(animation.NewRuntime(), t.Context(), sessionState)

	m := sb.(*model)
	m.sessionHasContent = true
	m.titleGenerated = true
	m.mode = ModeCollapsed
	m.width = 50
	m.sessionTitle = "Hi"
	m.workingDirectory = "~/projects/myapp"
	m.SetSectionVisibility(SectionVisibility{HideSessionPath: true})

	paddingLeft := m.layoutCfg.PaddingLeft

	// The row after the title must not keep a copyable hit target; with the
	// path hidden the usage reading moves up into that row instead.
	result, _ := sb.HandleClickType(paddingLeft+1, m.titleLineCount())
	assert.Equal(t, ClickUsageContext, result, "a hidden path must not be clickable; the usage line's context segment takes the row")

	result, _ = sb.HandleClickType(paddingLeft+3, 0)
	assert.Equal(t, ClickTitle, result, "the title stays clickable")
}

func TestSidebar_WorkingDirectory(t *testing.T) {
	t.Parallel()

	sess := session.New()
	sessionState := service.NewSessionState(sess)
	sb := New(animation.NewRuntime(), t.Context(), sessionState)

	m := sb.(*model)
	m.workingDirectory = "~/projects/myapp"

	assert.Equal(t, "~/projects/myapp", sb.WorkingDirectory())
}

func TestSidebar_ManualTitleNotOverwrittenByDelayedAutoTitle(t *testing.T) {
	t.Parallel()

	sess := session.New(session.WithID("root"))
	sessionState := service.NewSessionState(sess)
	sb := New(animation.NewRuntime(), t.Context(), sessionState)
	m := sb.(*model)

	// Manual title v2 arrives first.
	_, _ = sb.Update(runtime.SessionTitleVersioned("root", "Manual Sidebar Title", 2, session.TitleSourceManual))
	assert.Equal(t, "Manual Sidebar Title", m.sessionTitle)

	// Delayed auto title v1 arrives afterward and must be ignored.
	_, _ = sb.Update(runtime.SessionTitleVersioned("root", "Delayed Auto Title", 1, session.TitleSourceAuto))
	assert.Equal(t, "Manual Sidebar Title", m.sessionTitle)

	// Inline title edit also protects against delayed auto-title while PATCH is in flight.
	m.BeginTitleEdit()
	m.titleInput.SetValue("Inline Edited Title")
	committed := m.CommitTitleEdit()
	assert.Equal(t, "Inline Edited Title", committed)

	_, _ = sb.Update(runtime.SessionTitleVersioned("root", "Delayed Auto After Inline", 5, session.TitleSourceAuto))
	assert.Equal(t, "Inline Edited Title", m.sessionTitle)

	// Confirmed manual v3 updates normally.
	_, _ = sb.Update(runtime.SessionTitleVersioned("root", "Confirmed Manual V3", 3, session.TitleSourceManual))
	assert.Equal(t, "Confirmed Manual V3", m.sessionTitle)
}

func TestSidebar_FailedInlineEditRollsBackPinAndAcceptsNextAutoTitle(t *testing.T) {
	t.Parallel()

	sess := session.New(session.WithID("root"))
	sessionState := service.NewSessionState(sess)
	sb := New(animation.NewRuntime(), t.Context(), sessionState)
	m := sb.(*model)

	// Start with an automatic v1 title.
	_, _ = sb.Update(runtime.SessionTitleVersioned("root", "Auto V1", 1, session.TitleSourceAuto))
	assert.Equal(t, "Auto V1", m.sessionTitle)

	// User starts and commits an optimistic inline edit.
	m.BeginTitleEdit()
	m.titleInput.SetValue("Optimistic Failed Edit")
	assert.Equal(t, "Optimistic Failed Edit", m.CommitTitleEdit())
	editID := sb.PendingTitleEditID()
	assert.NotZero(t, editID)
	assert.Equal(t, "Optimistic Failed Edit", m.sessionTitle)

	// While persistence is in flight, a stale auto-title cannot overwrite the edit.
	_, _ = sb.Update(runtime.SessionTitleVersioned("root", "In-Flight Auto", 1, session.TitleSourceAuto))
	assert.Equal(t, "Optimistic Failed Edit", m.sessionTitle)

	// Persistence fails -> roll back the optimistic title and manual pin.
	sb.RollbackTitleEdit(editID)
	assert.Equal(t, "Auto V1", m.sessionTitle)

	// Subsequent valid automatic refinement v2 is now accepted.
	_, _ = sb.Update(runtime.SessionTitleVersioned("root", "Refined Auto V2", 2, session.TitleSourceAuto))
	assert.Equal(t, "Refined Auto V2", m.sessionTitle)
}

func TestSidebar_OverlappingFailedInlineEditsRestoreConfirmedAutoTitle(t *testing.T) {
	t.Parallel()

	sess := session.New(session.WithID("root"))
	sessionState := service.NewSessionState(sess)
	sb := New(animation.NewRuntime(), t.Context(), sessionState)
	m := sb.(*model)

	// Start with confirmed automatic title v1.
	_, _ = sb.Update(runtime.SessionTitleVersioned("root", "Auto V1", 1, session.TitleSourceAuto))
	assert.Equal(t, "Auto V1", m.sessionTitle)

	// Commit edit A, then before A resolves commit edit B.
	m.BeginTitleEdit()
	m.titleInput.SetValue("Unsaved Edit A")
	assert.Equal(t, "Unsaved Edit A", m.CommitTitleEdit())
	idA := sb.PendingTitleEditID()

	m.BeginTitleEdit()
	m.titleInput.SetValue("Unsaved Edit B")
	assert.Equal(t, "Unsaved Edit B", m.CommitTitleEdit())
	idB := sb.PendingTitleEditID()
	assert.Greater(t, idB, idA)

	// Edit A fails first: ignored because edit B is still the latest pending attempt.
	sb.RollbackTitleEdit(idA)
	assert.Equal(t, "Unsaved Edit B", m.sessionTitle)

	// Edit B fails: must restore confirmed "Auto V1" (not unsaved A) and unpin manual.
	sb.RollbackTitleEdit(idB)
	assert.Equal(t, "Auto V1", m.sessionTitle)
	assert.Zero(t, sb.PendingTitleEditID())

	// Next valid automatic refinement v2 must be accepted.
	_, _ = sb.Update(runtime.SessionTitleVersioned("root", "Refined Auto V2", 2, session.TitleSourceAuto))
	assert.Equal(t, "Refined Auto V2", m.sessionTitle)
}

func TestSidebar_AutoRefinementDuringPendingEditUpdatesRollbackTarget(t *testing.T) {
	t.Parallel()

	t.Run("refinement_while_edit_pending_restored_on_rollback", func(t *testing.T) {
		t.Parallel()

		sess := session.New(session.WithID("root"))
		sessionState := service.NewSessionState(sess)
		sb := New(animation.NewRuntime(), t.Context(), sessionState)
		m := sb.(*model)

		// Start with confirmed automatic title v1.
		_, _ = sb.Update(runtime.SessionTitleVersioned("root", "Auto V1", 1, session.TitleSourceAuto))
		assert.Equal(t, "Auto V1", m.sessionTitle)

		// User commits an optimistic inline edit.
		m.BeginTitleEdit()
		m.titleInput.SetValue("Optimistic Edit")
		assert.Equal(t, "Optimistic Edit", m.CommitTitleEdit())
		editID := sb.PendingTitleEditID()

		// Auto refinement v2 arrives while the optimistic edit is still pending:
		// display remains pinned to the optimistic edit, but rollback state advances.
		_, _ = sb.Update(runtime.SessionTitleVersioned("root", "Refined Auto V2", 2, session.TitleSourceAuto))
		assert.Equal(t, "Optimistic Edit", m.sessionTitle)

		// A stale auto v1 arriving afterwards must not downgrade the rollback state.
		_, _ = sb.Update(runtime.SessionTitleVersioned("root", "Stale Auto V1", 1, session.TitleSourceAuto))
		assert.Equal(t, "Optimistic Edit", m.sessionTitle)

		// Optimistic edit fails -> rollback must restore Refined Auto V2 (not stale Auto V1).
		sb.RollbackTitleEdit(editID)
		assert.Equal(t, "Refined Auto V2", m.sessionTitle)
		assert.True(t, m.titleGenerated)
		assert.Zero(t, sb.PendingTitleEditID())

		// Delayed v1 is still rejected, while newer v3 is accepted.
		_, _ = sb.Update(runtime.SessionTitleVersioned("root", "Delayed V1", 1, session.TitleSourceAuto))
		assert.Equal(t, "Refined Auto V2", m.sessionTitle)
		_, _ = sb.Update(runtime.SessionTitleVersioned("root", "Refined Auto V3", 3, session.TitleSourceAuto))
		assert.Equal(t, "Refined Auto V3", m.sessionTitle)
	})

	t.Run("initial_auto_title_while_edit_pending_clears_spinner_and_updates_rollback", func(t *testing.T) {
		t.Parallel()

		sess := session.New(session.WithID("root"))
		sessionState := service.NewSessionState(sess)
		sb := New(animation.NewRuntime(), t.Context(), sessionState)
		m := sb.(*model)

		// Simulate stream started on untitled session so spinner is active.
		_, _ = sb.Update(runtime.StreamStarted("root", "agent"))
		assert.True(t, m.titleRegenerating)

		// User commits optimistic inline edit before initial auto title completes.
		m.BeginTitleEdit()
		m.titleInput.SetValue("Optimistic First Title")
		assert.Equal(t, "Optimistic First Title", m.CommitTitleEdit())
		editID := sb.PendingTitleEditID()

		// Initial auto title v1 arrives while edit is pending.
		_, _ = sb.Update(runtime.SessionTitleVersioned("root", "Initial Auto V1", 1, session.TitleSourceAuto))
		assert.Equal(t, "Optimistic First Title", m.sessionTitle)
		assert.False(t, m.titleRegenerating, "auto title completion must clear generating spinner")

		// Edit fails -> rollback restores Initial Auto V1 instead of empty string.
		sb.RollbackTitleEdit(editID)
		assert.Equal(t, "Initial Auto V1", m.sessionTitle)
		assert.True(t, m.titleGenerated)
	})
}

func TestSidebar_NestedChildStreamDoesNotRearmTitleSpinnerAfterEmptyCompletion(t *testing.T) {
	t.Parallel()

	sess := session.New(session.WithID("root"))
	sessionState := service.NewSessionState(sess)
	sb := New(animation.NewRuntime(), t.Context(), sessionState)
	m := sb.(*model)

	// Root stream starts on untitled session -> spinner active for title generation.
	_, _ = sb.Update(runtime.StreamStarted("root", "root-agent"))
	assert.True(t, m.titleRegenerating)
	assert.False(t, m.titleGenerated)

	// Empty completion clears the title spinner (e.g. budget exhausted or initial failure).
	_, _ = sb.Update(runtime.SessionTitle("root", ""))
	assert.False(t, m.titleRegenerating)
	assert.False(t, m.titleGenerated)

	// Delegated child stream starts and stops while root stream is active -> must not rearm title spinner.
	_, _ = sb.Update(runtime.StreamStarted("child-1", "sub-agent"))
	assert.False(t, m.titleRegenerating, "nested child StreamStartedEvent must not rearm root title spinner")

	_, _ = sb.Update(runtime.StreamStopped("child-1", "sub-agent", runtime.TurnEndReasonNormal))
	assert.False(t, m.titleRegenerating)

	// Root stream stops -> title spinner remains off and main spinner stops.
	_, _ = sb.Update(runtime.StreamStopped("root", "root-agent", runtime.TurnEndReasonNormal))
	assert.False(t, m.titleRegenerating)
	assert.False(t, m.spinnerActive)
}

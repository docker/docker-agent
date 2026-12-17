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

func TestSidebar_TitleEditRollbackAndManualProtection(t *testing.T) {
	t.Parallel()

	// Simulate restored version-0 legacy manual title.
	sess := session.New()
	sess.Title = "Legacy Manual"
	sessionState := service.NewSessionState(sess)
	sb := New(animation.NewRuntime(), t.Context(), sessionState)
	sb.LoadFromSession(sess)
	m := sb.(*model)

	// Unversioned/auto event must not overwrite restored manual title.
	sb.Update(runtime.SessionTitle(sess.ID, "Auto Overwrite"))
	assert.Equal(t, "Legacy Manual", m.sessionTitle)

	// Optimistic edit rollback must restore a newer confirmed refinement that
	// arrived while the edit was pending.
	sess2 := session.New()
	sb2 := New(animation.NewRuntime(), t.Context(), service.NewSessionState(sess2))
	m2 := sb2.(*model)
	sb2.Update(runtime.SessionTitleVersioned(sess2.ID, "Auto V1", 1, session.TitleSourceAuto))
	sb2.BeginTitleEdit()
	m2.titleInput.SetValue("User Typo")
	committed := sb2.CommitTitleEdit()
	assert.Equal(t, "User Typo", committed)
	editID := sb2.PendingTitleEditID()
	require.NotZero(t, editID)

	// Auto V2 arrives while optimistic edit is in flight: display stays pinned,
	// rollback target advances to Auto V2.
	sb2.Update(runtime.SessionTitleVersioned(sess2.ID, "Auto V2", 2, session.TitleSourceAuto))
	assert.Equal(t, "User Typo", m2.sessionTitle)

	sb2.RollbackTitleEdit(editID)
	assert.Equal(t, "Auto V2", m2.sessionTitle)
	assert.Zero(t, sb2.PendingTitleEditID())

	// Sub-session StreamStartedEvent must not rearm the title spinner.
	sb2.Update(runtime.StreamStarted("child", "worker"))
	assert.False(t, m2.titleRegenerating)
}

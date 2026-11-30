package tui

import (
	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/app"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tui/dialog"
	"github.com/docker/docker-agent/pkg/tui/messages"
)

// ProgramResumeTab is a read-only UI snapshot of one open tab for terminal resume.
type ProgramResumeTab struct {
	SessionID   string
	WorkingDir  string
	Safety      session.SafetyPolicy
	Permissions *session.PermissionsConfig
	Pending     bool
	Store       session.Store
}

// ProgramResumeSnapshot captures the ordered tabs and active tab index.
type ProgramResumeSnapshot struct {
	Tabs        []ProgramResumeTab
	ActiveIndex int
}

// InstanceTab represents an already-loaded persisted tab restored by --resume-instance.
type InstanceTab struct {
	App        *app.App
	Session    *session.Session
	WorkingDir string
	Cleanup    func()
}

func (m *appModel) programResumeSnapshot() ProgramResumeSnapshot {
	if m.supervisor == nil {
		return ProgramResumeSnapshot{ActiveIndex: -1}
	}
	tabs, activeIdx := m.supervisor.GetTabs()
	if len(tabs) == 0 || activeIdx < 0 || activeIdx >= len(tabs) {
		return ProgramResumeSnapshot{ActiveIndex: -1}
	}
	snapshot := ProgramResumeSnapshot{
		Tabs:        make([]ProgramResumeTab, 0, len(tabs)),
		ActiveIndex: activeIdx,
	}
	for _, info := range tabs {
		runner := m.supervisor.GetRunner(info.SessionID)
		tm := m.tabs[info.SessionID]
		var entry ProgramResumeTab
		switch {
		case tm != nil && tm.pendingRestore != nil:
			entry.SessionID = *tm.pendingRestore
			entry.Pending = true
			if runner != nil {
				entry.WorkingDir = runner.WorkingDir
				if runner.App != nil {
					entry.Store = runner.App.SessionStore()
				}
			}
		case runner != nil && runner.App != nil && runner.App.Session() != nil:
			sess := runner.App.Session()
			entry = ProgramResumeTab{
				SessionID:   sess.ID,
				WorkingDir:  sess.WorkingDir,
				Safety:      sess.GetSafetyPolicy(),
				Permissions: sess.ClonePermissions(),
				Store:       runner.App.SessionStore(),
			}
		default:
			entry.Pending = true
		}
		snapshot.Tabs = append(snapshot.Tabs, entry)
	}
	return snapshot
}

// shouldUpdateProgramResume filters out high-frequency keystrokes, mouse
// motion/scroll, animation ticks, and streaming token deltas that cannot
// change the tab set, active tab, session ID, working directory, safety
// policy, session permissions, or session persistence.
func shouldUpdateProgramResume(msg tea.Msg) bool {
	if routed, ok := msg.(messages.RoutedMsg); ok {
		return shouldUpdateProgramResume(routed.Inner)
	}
	switch msg.(type) {
	case tea.ResumeMsg,
		dialog.CloseDialogMsg,
		messages.TabsUpdatedMsg,
		messages.SpawnSessionMsg,
		messages.SwitchTabMsg,
		messages.CloseTabMsg,
		messages.ReorderTabMsg,
		messages.NewSessionMsg,
		messages.ClearSessionMsg,
		messages.ExitSessionMsg,
		messages.LoadSessionMsg,
		messages.BranchFromEditMsg,
		messages.ForkSessionMsg,
		messages.DeleteSessionMsg,
		messages.ToggleSessionStarMsg,
		messages.ToggleYoloMsg,
		messages.SendMsg,
		messages.ChangeModelMsg,
		*runtime.UserMessageEvent,
		*runtime.StreamStartedEvent,
		*runtime.StreamStoppedEvent,
		*runtime.SessionTitleEvent,
		*runtime.ToolCallResponseEvent,
		*runtime.ErrorEvent,
		*runtime.PausedEvent:
		return true
	default:
		return false
	}
}

// updateProgramResume hands the UI-owned tab snapshot to the reporter without
// performing persistence or filesystem I/O on the Bubble Tea loop.
func (m *appModel) updateProgramResume() {
	if m.resumeUpdate == nil || m.supervisor == nil || m.application == nil {
		return
	}
	select {
	case <-m.shutdownDone:
		return
	default:
	}
	m.resumeUpdate(m.programResumeSnapshot())
}

func (m *appModel) clearProgramResume() {
	if m.resumeClear == nil {
		return
	}
	select {
	case <-m.shutdownDone:
		return
	default:
	}
	m.resumeClear()
	m.resumeUpdate = nil
	m.resumeClear = nil
	m.resumeContinued = nil
}

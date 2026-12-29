package tui

import (
	tea "charm.land/bubbletea/v2"

	"github.com/docker/docker-agent/pkg/tui/components/contextbar"
)

func (m *appModel) ensureContextBar() {
	if m.layout.contextBar == nil && m.ar != nil {
		m.layout.contextBar = contextbar.New(m.ar)
		if used, limit, known := m.activeTab.chatPage.ActiveContextUsage(); known && !m.leanMode {
			m.layout.contextBar.SetContextUsageDirect(used, limit)
		}
	}
}

func (m *appModel) syncComposerContext() tea.Cmd {
	if m.layout.contextBar == nil {
		return nil
	}
	if m.view.valid {
		label := m.layout.contextBar.Label()
		defer func() {
			if label != m.layout.contextBar.Label() {
				m.view.invalidate()
			}
		}()
	}
	if m.leanMode {
		m.layout.contextBar.SetContextUsageDirect(0, 0)
		return nil
	}
	if m.startupContextPage != nil && m.startupContextPage != m.activeTab.chatPage {
		m.startupContextPage = nil
	}
	used, limit, known := m.activeTab.chatPage.ActiveContextUsage()
	if !known && m.activeConversationStarted() {
		// Until a conversation reports its own usage, keep the last visible
		// fill as the origin instead of restarting from an empty track.
		m.layout.contextBar.Hold()
		return nil
	}
	// A restored startup conversation has no previously displayed fill to sweep from.
	direct := m.startupContextPage != nil || m.view.paneHidden || m.layout.composer.stripRows == 0
	if !known || limit <= 0 {
		// Empty conversations have no usage to wait for, and usage without a
		// context window has no fill: ease to an empty track.
		if !direct {
			return m.layout.contextBar.SetContextUsage(0, 0)
		}
		// Clearing a held fill must repaint even when the event would
		// otherwise reuse the cached view.
		if m.layout.contextBar.Filled() {
			m.view.invalidate()
		}
		m.layout.contextBar.SetContextUsageDirect(0, 0)
		return nil
	}
	if direct {
		m.startupContextPage = nil
		m.layout.contextBar.SetContextUsageDirect(used, limit)
		return nil
	}
	return m.layout.contextBar.SetContextUsage(used, limit)
}

func (m *appModel) activeConversationStarted() bool {
	if m.application == nil || m.application.Session() == nil {
		return false
	}
	sess := m.application.Session()
	input, output := sess.Usage()
	return input != 0 || output != 0 || sess.MessageCount() > 0
}

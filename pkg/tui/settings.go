package tui

import (
	"log/slog"

	tea "charm.land/bubbletea/v2"

	messagecomponents "github.com/docker/docker-agent/pkg/tui/components/messages"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	"github.com/docker/docker-agent/pkg/tui/components/scrollview"
	"github.com/docker/docker-agent/pkg/tui/components/tool/editfile"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/dialog"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/userconfig"
)

// uiPreferences holds TUI-wide user preferences shared across every tab.
type uiPreferences struct {
	layoutSettings         messages.LayoutSettings
	sendMode               messages.SendMode
	interruptMode          messages.InterruptMode
	showBanner             bool
	showLinkURLs           bool
	startupBannerAnimation bool
	bannerSnow             bool
	compactWorkLog         bool
	visibleReplies         messages.VisibleReplies
}

func uiPreferencesFromConfig(s *userconfig.Settings) uiPreferences {
	return uiPreferences{
		layoutSettings: layoutSettingsFromConfig(s.GetLayout()),
		sendMode:       messages.ParseSendMode(s.GetBusySendMode()),
		interruptMode:  messages.ParseInterruptMode(s.GetInterruptConfirmation()),
		showBanner:     s.GetShowBanner(),
		showLinkURLs:   s.GetShowLinkURLs(),
		compactWorkLog: s.GetCompactWorkLog(),
		visibleReplies: messages.ParseVisibleReplies(s.GetVisibleReplies()),
	}
}

// handleOpenSettingsDialog opens the /settings dialog. The Visuals tab is
// omitted when there is no sidebar to customize (--sidebar=false); lean mode
// never gets here (it has no overlay support, the message is dropped).
func (m *appModel) handleOpenSettingsDialog() (tea.Model, tea.Cmd) {
	settings := userconfig.Get()
	preferences := messages.Preferences{
		Layout:                        m.prefs.layoutSettings,
		SendMode:                      m.prefs.sendMode,
		SplitDiffView:                 settings.GetSplitDiffView(),
		ExpandThinking:                settings.GetExpandThinking(),
		CompactWorkLog:                settings.GetCompactWorkLog(),
		VisibleReplies:                messages.ParseVisibleReplies(settings.GetVisibleReplies()),
		HideToolResults:               settings.HideToolResults,
		StickyUserMessage:             settings.GetStickyUserMessage(),
		RenderImages:                  settings.GetRenderImages(),
		ShowBanner:                    settings.GetShowBanner(),
		HideSingleTab:                 settings.GetHideSingleTab(),
		ShowLinkURLs:                  settings.GetShowLinkURLs(),
		TopMargin:                     m.layout.showTopMargin,
		FadeScrollEdges:               settings.GetFadeScrollEdges(),
		YOLO:                          settings.YOLO,
		RestoreTabs:                   settings.GetRestoreTabs(),
		Snapshot:                      settings.SnapshotsEnabled(),
		BackgroundCompaction:          settings.BackgroundCompaction,
		BackgroundCompactionThreshold: settings.GetBackgroundCompactionThreshold(),
		CacheStablePrompts:            settings.CacheStablePromptsEnabled(),
		WarnOnCacheMiss:               settings.CacheMissWarningsEnabled(),
		Lean:                          settings.Lean,
		TabTitleMaxLength:             settings.GetTabTitleMaxLength(),
		KeepAwake:                     settings.GetKeepAwake(),
		Sound:                         settings.GetSound(),
		SoundThreshold:                settings.GetSoundThreshold(),
		InterruptConfirmation:         messages.ParseInterruptMode(settings.GetInterruptConfirmation()),
	}
	return m, core.CmdHandler(dialog.OpenDialogMsg{
		Model: dialog.NewSettingsDialog(preferences, !m.hideSidebar),
	})
}

// applyVisibleReplies sets the visible-replies policy on every tab's transcript.
func (m *appModel) applyVisibleReplies(policy messages.VisibleReplies) {
	m.prefs.visibleReplies = policy
	for _, tab := range m.tabs {
		if tab.chatPage != nil {
			tab.chatPage.SetVisibleReplies(policy)
		}
	}
}

// handleApplySettings applies the settings chosen in the /settings dialog
// and persists them to the user config.
func (m *appModel) handleApplySettings(msg messages.ApplySettingsMsg) (tea.Model, tea.Cmd) {
	preferences := msg.Preferences
	model, cmd := m.applyLayoutSettings(preferences.Layout)

	m.prefs.sendMode = messages.ParseSendMode(string(preferences.SendMode))
	m.prefs.interruptMode = messages.ParseInterruptMode(string(preferences.InterruptConfirmation))
	m.prefs.showBanner = preferences.ShowBanner
	m.prefs.showLinkURLs = preferences.ShowLinkURLs
	scrollview.SetEdgeFadeEnabled(preferences.FadeScrollEdges)
	messagecomponents.SetStickyUserMessageEnabled(preferences.StickyUserMessage)
	m.prefs.compactWorkLog = preferences.CompactWorkLog
	m.applyVisibleReplies(preferences.VisibleReplies)
	for _, tab := range m.tabs {
		page := tab.chatPage
		if page == nil {
			continue
		}
		page.SetSendMode(m.prefs.sendMode)
		page.SetInterruptMode(m.prefs.interruptMode)
		page.SetShowBanner(m.prefs.showBanner)
		page.SetShowLinkURLs(m.prefs.showLinkURLs)
		cmd = tea.Batch(cmd, page.SetCompactWorkLog(m.prefs.compactWorkLog))
	}
	if m.activeTab.sessionState.SplitDiffView() != preferences.SplitDiffView {
		m.activeTab.sessionState.SetSplitDiffView(preferences.SplitDiffView)
		cmd = tea.Batch(cmd, m.updateChatCmd(editfile.ToggleDiffViewMsg{}))
	}
	m.activeTab.sessionState.SetExpandThinking(preferences.ExpandThinking)
	m.activeTab.sessionState.SetHideToolResults(preferences.HideToolResults)
	imagesNeedRestart := false
	if m.imageWriter != nil {
		imagesNeedRestart = preferences.RenderImages && !m.imageWriter.Enabled() && !m.imageWriter.Supported()
		before := m.imageWriter.RenderingEnabled()
		m.imageWriter.SetEnabled(preferences.RenderImages)
		cmd = tea.Batch(cmd, m.syncImageRendering(before))
	}
	m.tabBar.SetMaxTitleLength(preferences.TabTitleMaxLength)
	m.tabBar.SetHideSingle(preferences.HideSingleTab)
	m.statusBar.SetShowNewTab(m.tabBar.Height() == 0 && m.supervisor != nil && m.supervisor.Spawner() != nil)
	cmd = tea.Batch(cmd, m.updateChatCmd(messages.SessionToggleChangedMsg{}))
	oldMargin := m.topMargin()
	terminalHeight := m.layout.height + oldMargin
	m.layout.showTopMargin = preferences.TopMargin
	if m.ready && oldMargin != m.topMarginForHeight(terminalHeight) {
		cmd = tea.Batch(cmd, m.handleWindowResize(m.layout.width, terminalHeight))
	} else {
		cmd = tea.Batch(cmd, m.resizeAll())
	}

	if err := savePreferences(preferences); err != nil {
		slog.Warn("Failed to save settings to user config", "error", err)
		return model, tea.Batch(cmd, notification.WarningCmd("Settings applied but could not be saved"))
	}
	if imagesNeedRestart {
		return model, tea.Batch(cmd, notification.InfoCmd("Settings updated. Restart to check terminal image support."))
	}
	return model, tea.Batch(cmd, notification.SuccessCmd("Settings updated"))
}

// applyLayoutSettings applies the given layout to every chat page (all tabs
// share the same layout) without persisting it.
func (m *appModel) applyLayoutSettings(settings messages.LayoutSettings) (tea.Model, tea.Cmd) {
	wasEnabled := m.planSidebarEnabled()
	settings.SidebarPosition = messages.ParseSidebarPosition(string(settings.SidebarPosition))
	settings.SectionSpacing = messages.ParseSectionSpacing(string(settings.SectionSpacing))
	settings.SidebarInfoMode = messages.ParseSidebarInfoMode(string(settings.SidebarInfoMode))
	m.prefs.layoutSettings = settings
	if !m.planSidebarEnabled() {
		m.cancelSidebarPlanEdit()
	}

	var cmds []tea.Cmd
	for _, tab := range m.tabs {
		page := tab.chatPage
		if page == nil {
			continue
		}
		if cmd := page.SetLayoutSettings(settings); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	cmds = append(cmds, m.resizeAll())
	if !wasEnabled && m.planSidebarEnabled() {
		cmds = append(cmds, m.refreshPlanSidebarCmd())
	}

	return m, tea.Batch(cmds...)
}

// layoutSettingsFromConfig converts persisted layout settings to their runtime form.
func layoutSettingsFromConfig(l userconfig.LayoutSettings) messages.LayoutSettings {
	return messages.LayoutSettings{
		SidebarPosition:  messages.ParseSidebarPosition(l.SidebarPosition),
		SectionSpacing:   messages.ParseSectionSpacing(l.SectionSpacing),
		SidebarInfoMode:  messages.ParseSidebarInfoMode(l.SidebarInfoMode),
		ActiveAgentsOnly: l.ActiveAgentsOnly,
		HideSessionPath:  l.HideSessionPath,
		HideUsage:        l.HideUsage,
		HideAgents:       l.HideAgents,
		HideTools:        l.HideTools,
		ShowPlans:        l.ShowPlans,
		HideTodos:        l.HideTodos,
	}
}

// savePreferences persists every value managed by the settings dialog.
// Values matching their defaults are omitted to keep the config minimal.
func savePreferences(p messages.Preferences) error {
	return userconfig.Update(func(cfg *userconfig.Config) error {
		if cfg.Settings == nil {
			cfg.Settings = &userconfig.Settings{}
		}
		s := cfg.Settings
		if p.SendMode == messages.SendModeQueue {
			s.BusySendMode = string(messages.SendModeQueue)
		} else {
			s.BusySendMode = ""
		}
		s.SplitDiffView = boolPreference(p.SplitDiffView, true)
		s.ExpandThinking = boolPreference(p.ExpandThinking, false)
		s.RestoreTabs = boolPreference(p.RestoreTabs, false)
		s.Snapshot = boolPreference(p.Snapshot, false)
		s.CompactWorkLog = boolPreference(p.CompactWorkLog, false)
		visibleReplies := messages.ParseVisibleReplies(string(p.VisibleReplies))
		if visibleReplies == messages.VisibleRepliesThree {
			s.VisibleReplies = ""
		} else {
			s.VisibleReplies = string(visibleReplies)
		}
		s.CacheStablePrompts = boolPreference(p.CacheStablePrompts, false)
		s.BackgroundCompaction = p.BackgroundCompaction
		s.BackgroundCompactionThreshold = p.BackgroundCompactionThreshold
		if s.BackgroundCompactionThreshold == userconfig.DefaultBackgroundCompactionThreshold {
			s.BackgroundCompactionThreshold = 0
		}
		s.WarnOnCacheMiss = boolPreference(p.WarnOnCacheMiss, false)
		s.HideToolResults = p.HideToolResults
		s.StickyUserMessage = boolPreference(p.StickyUserMessage, true)
		s.RenderImages = boolPreference(p.RenderImages, true)
		s.ShowBanner = boolPreference(p.ShowBanner, true)
		s.HideSingleTab = p.HideSingleTab
		s.ShowLinkURLs = p.ShowLinkURLs
		s.TopMargin = p.TopMargin
		s.FadeScrollEdges = boolPreference(p.FadeScrollEdges, true)
		s.YOLO = p.YOLO
		s.Lean = p.Lean
		s.KeepAwake = p.KeepAwake
		s.Sound = p.Sound
		s.InterruptConfirmation = string(p.InterruptConfirmation)
		if p.SoundThreshold == userconfig.DefaultSoundThreshold {
			s.SoundThreshold = 0
		} else {
			s.SoundThreshold = p.SoundThreshold
		}
		if p.TabTitleMaxLength == userconfig.DefaultTabTitleMaxLength {
			s.TabTitleMaxLength = 0
		} else {
			s.TabTitleMaxLength = p.TabTitleMaxLength
		}

		layout := p.Layout
		// Normalize before the default comparison so an unnormalized zero
		// value ("") and the explicit default ("compact") both clear the entry.
		layout.SidebarInfoMode = messages.ParseSidebarInfoMode(string(layout.SidebarInfoMode))
		if layout == (messages.LayoutSettings{SidebarPosition: messages.SidebarRight, SectionSpacing: messages.SpacingNormal, SidebarInfoMode: messages.InfoModeCompact}) {
			s.Layout = nil
			return nil
		}
		position := string(layout.SidebarPosition)
		if layout.SidebarPosition == messages.SidebarRight {
			position = ""
		}
		spacing := string(layout.SectionSpacing)
		if layout.SectionSpacing == messages.SpacingNormal {
			spacing = ""
		}
		infoMode := string(layout.SidebarInfoMode)
		if layout.SidebarInfoMode == messages.InfoModeCompact {
			infoMode = ""
		}
		s.Layout = &userconfig.LayoutSettings{
			SidebarPosition: position, SectionSpacing: spacing, SidebarInfoMode: infoMode,
			ActiveAgentsOnly: layout.ActiveAgentsOnly,
			ShowPlans:        layout.ShowPlans,
			HideSessionPath:  layout.HideSessionPath, HideUsage: layout.HideUsage,
			HideAgents: layout.HideAgents, HideTools: layout.HideTools, HideTodos: layout.HideTodos,
		}
		return nil
	})
}

func boolPreference(value, defaultValue bool) *bool {
	if value == defaultValue {
		return nil
	}
	return &value
}

// saveSettingsToUserConfig remains as a narrow compatibility helper for callers
// that only update layout and send mode.
func saveSettingsToUserConfig(layout messages.LayoutSettings, mode messages.SendMode) error {
	settings := userconfig.Get()
	return savePreferences(messages.Preferences{
		Layout: layout, SendMode: mode, SplitDiffView: settings.GetSplitDiffView(),
		ExpandThinking: settings.GetExpandThinking(), HideToolResults: settings.HideToolResults,
		StickyUserMessage: settings.GetStickyUserMessage(),
		RenderImages:      settings.GetRenderImages(), ShowBanner: settings.GetShowBanner(),
		HideSingleTab:   settings.GetHideSingleTab(),
		ShowLinkURLs:    settings.GetShowLinkURLs(),
		TopMargin:       settings.GetTopMargin(),
		CompactWorkLog:  settings.GetCompactWorkLog(),
		VisibleReplies:  messages.ParseVisibleReplies(settings.GetVisibleReplies()),
		FadeScrollEdges: settings.GetFadeScrollEdges(),
		YOLO:            settings.YOLO, RestoreTabs: settings.GetRestoreTabs(), Snapshot: settings.SnapshotsEnabled(),
		BackgroundCompaction:          settings.BackgroundCompaction,
		BackgroundCompactionThreshold: settings.GetBackgroundCompactionThreshold(),
		CacheStablePrompts:            settings.CacheStablePromptsEnabled(),
		WarnOnCacheMiss:               settings.CacheMissWarningsEnabled(),
		Lean:                          settings.Lean, TabTitleMaxLength: settings.GetTabTitleMaxLength(),
		KeepAwake: settings.GetKeepAwake(),
		Sound:     settings.GetSound(), SoundThreshold: settings.GetSoundThreshold(),
		InterruptConfirmation: messages.ParseInterruptMode(settings.GetInterruptConfirmation()),
	})
}

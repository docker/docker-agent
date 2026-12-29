package tui

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/tui/components/editor"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/dialog"
	"github.com/docker/docker-agent/pkg/tui/messages"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

type themeFileWatcher interface {
	Run(ctx context.Context, themeRef string, ready func()) error
}

type themeController struct {
	// The lifetime context is immutable; mu guards run replacement and joining.
	mu        sync.Mutex
	ctx       context.Context //nolint:containedctx // Owns theme watching across UI and external shutdown.
	cancel    context.CancelFunc
	watcher   themeFileWatcher
	changes   chan messages.ThemeFileChangedMsg
	cancelRun context.CancelFunc
	runDone   <-chan struct{}
	runRef    string

	// lightDarkModeSet is true while DEC mode 2031 (terminal color-scheme
	// reports) is enabled. Set when the auto theme turns the mode on, so the
	// quit path knows to reset it and leave no stray reports in the shell.
	lightDarkModeSet bool
}

func (t *themeController) init(parent context.Context) {
	t.ctx, t.cancel = context.WithCancel(parent)
	t.changes = make(chan messages.ThemeFileChangedMsg)
}

func (t *themeController) startWatcher() {
	t.watcher = styles.NewThemeWatcher(t.sendChange)
	t.watchCurrent()
}

// watchCurrent points the theme watcher at the currently applied theme
// so edits to its backing file hot-reload it. The watcher no-ops for themes
// without a user theme file (e.g. built-ins).
func (t *themeController) watchCurrent() {
	t.mu.Lock()
	defer t.mu.Unlock()

	themeRef := styles.CurrentTheme().Ref
	if t.cancelRun != nil {
		select {
		case <-t.runDone:
		default:
			// Restarting would drop an edit still in the watcher's debounce window.
			if themeRef == t.runRef {
				return
			}
		}
		t.cancelRun()
		<-t.runDone
	}
	if t.watcher == nil || t.ctx.Err() != nil {
		return
	}
	if themeRef == "" {
		return
	}
	ctx, cancel := context.WithCancel(t.ctx)
	t.cancelRun = cancel
	watcher := t.watcher
	ready, done := make(chan struct{}), make(chan struct{})
	t.runDone = done
	t.runRef = themeRef
	go func() {
		defer close(done)
		defer cancel()
		if err := watcher.Run(ctx, themeRef, func() { close(ready) }); err != nil {
			slog.WarnContext(ctx, "Failed to watch theme file", "theme", themeRef, "error", err)
		}
	}()
	select {
	case <-ready:
	case <-done:
	}
}

// sendChange never ties filesystem cleanup to the UI consuming a message.
func (t *themeController) sendChange(ctx context.Context, themeRef string) {
	select {
	case t.changes <- messages.ThemeFileChangedMsg{ThemeRef: themeRef}:
	case <-ctx.Done():
	}
}

func (t *themeController) waitForChange() tea.Cmd {
	ctx, changes := t.ctx, t.changes
	if changes == nil {
		return nil
	}
	return func() tea.Msg {
		select {
		case msg := <-changes:
			return msg
		case <-ctx.Done():
			return nil
		}
	}
}

// autoInitCmd enables DEC mode 2031 (terminal color-scheme reports) so
// terminals that support it push light/dark changes live while the auto
// theme is active. Terminals without the mode ignore the sequence. When the
// auto theme is off nothing is emitted, keeping default runs byte-identical.
func (t *themeController) autoInitCmd() tea.Cmd {
	if !styles.AutoThemeEnabled() {
		return nil
	}
	t.lightDarkModeSet = true
	return tea.Raw(ansi.SetModeLightDark)
}

func (t *themeController) resetLightDarkModeCmd() tea.Cmd {
	if !t.lightDarkModeSet {
		return nil
	}
	t.lightDarkModeSet = false
	return tea.Raw(ansi.ResetModeLightDark)
}

// syncLightDarkModeCmds keeps terminal color-scheme reporting (DEC mode 2031)
// in sync with the auto selection: enable it and re-query the polarity when
// auto is picked mid-session, reset it when a concrete theme replaces auto.
func (t *themeController) syncLightDarkModeCmds(selectingAuto, wasAuto bool) []tea.Cmd {
	switch {
	case selectingAuto && !t.lightDarkModeSet:
		t.lightDarkModeSet = true
		return []tea.Cmd{tea.Raw(ansi.SetModeLightDark), tea.RequestBackgroundColor}
	case !selectingAuto && wasAuto && t.lightDarkModeSet:
		t.lightDarkModeSet = false
		return []tea.Cmd{tea.Raw(ansi.ResetModeLightDark)}
	default:
		return nil
	}
}

func (t *themeController) shutdown() {
	if t.cancel != nil {
		t.cancel()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.runDone != nil {
		<-t.runDone
	}
}

func (m *appModel) watchCurrentTheme() {
	m.theme.watchCurrent()
}

func (m *appModel) sendThemeChange(ctx context.Context, themeRef string) {
	m.theme.sendChange(ctx, themeRef)
}

func (m *appModel) waitForThemeChange() tea.Cmd {
	return m.theme.waitForChange()
}

func (m *appModel) autoThemeInitCmd() tea.Cmd {
	return m.theme.autoInitCmd()
}

// --- Theme picker ---

func (m *appModel) handleOpenThemePicker() (tea.Model, tea.Cmd) {
	themeRefs, err := styles.ListThemeRefs()
	if err != nil {
		return m, notification.ErrorCmd(fmt.Sprintf("Failed to list themes: %v", err))
	}
	currentTheme := styles.CurrentTheme()
	currentRef := currentTheme.Ref
	autoEnabled := styles.AutoThemeEnabled()

	// The auto entry resolves to the configured light/dark pair at apply
	// time. While it is active, the resolved concrete theme is not marked
	// current so only one entry carries the badge.
	choices := []dialog.ThemeChoice{{
		Ref:       styles.AutoThemeRef,
		Name:      styles.AutoThemeDisplayName,
		IsCurrent: autoEnabled,
		IsBuiltin: true,
	}}
	for _, ref := range themeRefs {
		theme, loadErr := styles.LoadTheme(ref)
		if loadErr != nil {
			continue
		}
		name := theme.Name
		if name == "" {
			name = strings.TrimPrefix(ref, styles.UserThemePrefix)
		}
		choices = append(choices, dialog.ThemeChoice{
			Ref:       ref,
			Name:      name,
			IsCurrent: !autoEnabled && ref == currentRef,
			IsDefault: ref == styles.DefaultThemeRef,
			IsBuiltin: styles.IsBuiltinTheme(ref),
		})
	}
	return m, core.CmdHandler(dialog.OpenDialogMsg{
		Model: dialog.NewThemePickerDialog(choices, currentRef),
	})
}

func (m *appModel) handleChangeTheme(themeRef string) (tea.Model, tea.Cmd) {
	selectingAuto := themeRef == styles.AutoThemeRef
	if styles.GetPersistedThemeRef() == themeRef && styles.AutoThemeEnabled() == selectingAuto {
		return m, nil
	}
	theme, err := styles.LoadTheme(styles.ResolveThemeRef(themeRef))
	if err != nil {
		return m, notification.ErrorCmd(fmt.Sprintf("Failed to load theme: %v", err))
	}
	wasAuto := styles.AutoThemeEnabled()
	styles.SetAutoThemeEnabled(selectingAuto)
	styles.ApplyTheme(theme)
	m.invalidateCachesForThemeChange()

	if err := styles.SaveThemeToUserConfig(themeRef); err != nil {
		slog.Warn("Failed to save theme to user config", "theme", themeRef, "error", err)
	}

	displayName := theme.Name
	if selectingAuto {
		displayName = styles.AutoThemeDisplayName
	}
	cmds := []tea.Cmd{
		notification.SuccessCmd("Theme changed to " + displayName),
		core.CmdHandler(messages.ThemeChangedMsg{}),
	}
	cmds = append(cmds, m.theme.syncLightDarkModeCmds(selectingAuto, wasAuto)...)
	return m, tea.Sequence(cmds...)
}

func (m *appModel) handleThemePreview(themeRef string) (tea.Model, tea.Cmd) {
	themeRef = styles.ResolveThemeRef(themeRef)
	if current := styles.CurrentTheme(); current != nil && current.Ref == themeRef {
		return m, nil
	}
	theme, err := styles.LoadTheme(themeRef)
	if err != nil {
		return m, nil
	}
	styles.ApplyTheme(theme)
	return m.applyThemeChanged()
}

func (m *appModel) handleThemeCancelPreview(originalRef string) (tea.Model, tea.Cmd) {
	if current := styles.CurrentTheme(); current != nil && current.Ref == originalRef {
		return m, nil
	}
	styles.ApplyThemeRef(originalRef)
	return m.applyThemeChanged()
}

func (m *appModel) invalidateCachesForThemeChange() {
	// markdown's style cache resets itself via styles.OnThemeChange.
	m.statusBar.InvalidateCache()
}

func (m *appModel) applyThemeChanged() (tea.Model, tea.Cmd) {
	m.invalidateCachesForThemeChange()
	// Re-target the file watcher: theme changes (picker selection, preview,
	// hot reload) can move the active theme to a different backing file.
	m.watchCurrentTheme()
	msg := messages.ThemeChangedMsg{}
	cmds := []tea.Cmd{m.updateDialogCmd(msg)}
	for _, tab := range m.tabs {
		if tab.chatPage != nil {
			updated, effects := tab.chatPage.UpdateEffects(msg)
			tab.chatPage = updated
			cmds = append(cmds, effects.Cmd(tab == m.activeTab))
		}
		if tab.editor != nil {
			updated, cmd := tab.editor.Update(msg)
			tab.editor = updated.(editor.Editor)
			cmds = append(cmds, cmd)
		}
		for event, parked := range tab.attentionDialogs {
			updated, cmd := parked.Update(msg)
			tab.attentionDialogs[event] = updated.(dialog.Dialog)
			cmds = append(cmds, cmd)
		}
	}
	return m, tea.Batch(cmds...)
}

// handleThemeFileChanged hot-reloads a theme that was modified on disk.
func (m *appModel) handleThemeFileChanged(themeRef string) (tea.Model, tea.Cmd) {
	// A canceled watcher may already have queued a notification for the old theme.
	if themeRef != styles.CurrentTheme().Ref {
		return m, nil
	}
	theme, err := styles.LoadTheme(themeRef)
	if err != nil {
		return m, notification.ErrorCmd(fmt.Sprintf("Failed to hot-reload theme: %v", err))
	}
	styles.ApplyTheme(theme)
	return m, tea.Batch(
		notification.SuccessCmd("Theme hot-reloaded"),
		core.CmdHandler(messages.ThemeChangedMsg{}),
	)
}

// handleColorSchemeChange reacts to a terminal light/dark report (a DEC mode
// 2031 event or an OSC 11 response). The polarity is always recorded so a
// later switch to the auto theme starts from the freshest value; the theme
// itself only changes while the auto theme is active.
func (m *appModel) handleColorSchemeChange(dark bool) (tea.Model, tea.Cmd) {
	styles.SetTerminalDark(dark)
	if !styles.AutoThemeEnabled() {
		return m, nil
	}
	resolved := styles.ResolveThemeRef(styles.AutoThemeRef)
	if current := styles.CurrentTheme(); current != nil && current.Ref == resolved {
		return m, nil
	}
	theme, err := styles.LoadTheme(resolved)
	if err != nil {
		slog.Warn("Failed to load auto theme for terminal background change", "theme", resolved, "error", err)
		return m, nil
	}
	styles.ApplyTheme(theme)
	return m, core.CmdHandler(messages.ThemeChangedMsg{})
}

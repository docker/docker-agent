package dialog

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	messagecomponents "github.com/docker/docker-agent/pkg/tui/components/messages"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	"github.com/docker/docker-agent/pkg/tui/components/scrollview"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

// CloseLogoutDialogMsg removes the matching /logout dialog instance from the
// dialog stack without popping any other dialog (such as a tool confirmation)
// that may have stacked on top before this message was delivered.
type CloseLogoutDialogMsg struct {
	Owner Dialog
}

type logoutStep int

const (
	logoutStepConfirm logoutStep = iota
	logoutStepRemoving
	logoutStepSuccess
	logoutStepError
)

type logoutStatusLoadedMsg struct {
	owner  *logoutDialog
	seq    int
	status LoginStatus
}

// BroadcastToDialogs implements Broadcastable so async status completion is
// not dropped if another dialog temporarily stacks on top of the logout dialog.
func (logoutStatusLoadedMsg) BroadcastToDialogs() {}

type logoutCompletedMsg struct {
	owner   *logoutDialog
	seq     int
	removed bool
	err     error
}

// BroadcastToDialogs implements Broadcastable.
func (logoutCompletedMsg) BroadcastToDialogs() {}

type logoutTickMsg struct {
	owner *logoutDialog
}

// BroadcastToDialogs implements Broadcastable.
func (logoutTickMsg) BroadcastToDialogs() {}

var logoutSpinnerFrames = []string{"⠋", "⠙", "⠹", "⠸"}

var logoutDialogKeys = struct {
	Close, Enter, Yes, No, Retry, Copy key.Binding
}{
	Close: key.NewBinding(key.WithKeys("esc")),
	Enter: key.NewBinding(key.WithKeys("enter")),
	Yes:   key.NewBinding(key.WithKeys("y", "Y")),
	No:    key.NewBinding(key.WithKeys("n", "N")),
	Retry: key.NewBinding(key.WithKeys("r")),
	Copy:  key.NewBinding(key.WithKeys("c")),
}

// logoutDialog implements the /logout TUI modal for a single provider. Both
// status inspection and credential removal run asynchronously off the UI
// goroutine. Destructive confirmation requires explicit y input, and compact
// viewports scroll warnings while keeping the confirmation prompt and keys
// fixed at the bottom.
type logoutDialog struct {
	authDialogChrome

	step          logoutStep
	status        LoginStatus
	statusLoading bool
	verifyOnClose bool
	statusSeq     int
	logoutSeq     int
	cancel        context.CancelFunc
	cancelling    bool
	removed       bool
	staleNotice   string
	err           error
}

// LogoutDialogOption configures a sign-out dialog.
type LogoutDialogOption func(*logoutDialog)

// WithLogoutSuccessCommand runs cmd after the user dismisses a successful logout.
func WithLogoutSuccessCommand(cmd tea.Cmd) LogoutDialogOption {
	return func(d *logoutDialog) { d.onSuccess = cmd }
}

// NewLogoutDialog creates the /logout modal for provider. It always opens on
// the confirmation view (never removing credentials automatically) and loads
// credential status asynchronously in Init so construction never blocks the UI.
func NewLogoutDialog(ctx context.Context, provider LoginProvider, opts ...LogoutDialogOption) Dialog {
	d := &logoutDialog{
		authDialogChrome: newAuthDialogChrome(ctx, provider, scrollview.WithWheelStep(1)),
		step:             logoutStepConfirm,
		statusLoading:    provider.Status != nil,
	}
	for _, opt := range opts {
		opt(d)
	}
	return d
}

// IsLogoutDialog reports whether d is the /logout dialog.
func IsLogoutDialog(d Dialog) bool {
	_, ok := d.(*logoutDialog)
	return ok
}

// FixedPosition keeps confirmation, progress, and results centered.
func (d *logoutDialog) FixedPosition() bool { return true }

func (d *logoutDialog) closeSelfCmd() tea.Cmd {
	return core.CmdHandler(CloseLogoutDialogMsg{Owner: d})
}

func (d *logoutDialog) closeAfterResult() tea.Cmd {
	if d.onSuccess != nil && d.provider.Status != nil && !d.status.Unreadable {
		// Another session can sign in while the result is on screen.
		d.verifyOnClose = true
		return d.startStatusLoad()
	}
	d.Close()
	return tea.Sequence(d.closeSelfCmd(), d.onDiscard)
}

func (d *logoutDialog) Init() tea.Cmd {
	return d.startStatusLoad()
}

// Close cancels any in-flight sign-out operation without blocking the UI thread.
func (d *logoutDialog) Close() {
	d.closed = true
	d.statusSeq++
	d.statusLoading = false
	d.cancelActive()
}

func (d *logoutDialog) cancelActive() {
	d.logoutSeq++
	if d.cancel != nil {
		d.cancel()
		d.cancel = nil
	}
	d.cancelling = false
}

func (d *logoutDialog) hasRemovableCredentials() bool {
	return !d.status.Unreadable && (d.status.SignedIn || d.status.Corrupt || d.status.HasStoredFile)
}

func (d *logoutDialog) startStatusLoad() tea.Cmd {
	if d.closed {
		return nil
	}
	d.statusSeq++
	d.scrollview.SetScrollOffset(0)
	if d.provider.Status == nil {
		d.status = LoginStatus{}
		d.statusLoading = false
		return nil
	}

	d.statusLoading = true
	d.resetSpinner()
	seq := d.statusSeq
	statusFn := d.provider.Status

	loadCmd := func() tea.Msg {
		return logoutStatusLoadedMsg{
			owner:  d,
			seq:    seq,
			status: statusFn(),
		}
	}
	return tea.Batch(loadCmd, d.spinnerTick(logoutTickMsg{owner: d}))
}

func (d *logoutDialog) startLogout() tea.Cmd {
	if d.closed {
		return nil
	}
	d.statusSeq++
	d.statusLoading = false
	d.cancelActive()
	d.err = nil
	d.removed = false
	d.staleNotice = ""
	d.scrollview.SetScrollOffset(0)

	if d.provider.Logout == nil {
		d.step = logoutStepError
		d.err = fmt.Errorf("sign-out is not configured for provider %q", d.providerDisplayName())
		return nil
	}

	expected := d.status.Fingerprint
	d.step = logoutStepRemoving
	d.resetSpinner()
	seq := d.logoutSeq
	logoutCtx, cancel := context.WithCancel(d.ctx)
	d.cancel = cancel
	logoutFn := d.provider.Logout

	removeCmd := func() tea.Msg {
		removed, err := logoutFn(logoutCtx, expected)
		return logoutCompletedMsg{
			owner:   d,
			seq:     seq,
			removed: removed,
			err:     err,
		}
	}
	return tea.Batch(removeCmd, d.spinnerTick(logoutTickMsg{owner: d}))
}

func (d *logoutDialog) Update(msg tea.Msg) (layout.Model, tea.Cmd) {
	if d.closed {
		return d, nil
	}

	if keyMsg, ok := msg.(tea.KeyPressMsg); ok {
		if cmd := HandleQuit(keyMsg); cmd != nil {
			d.Close()
			return d, cmd
		}
	}

	if handled, cmd := d.scrollview.Update(msg); handled {
		return d, cmd
	}

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		cmd := d.SetSize(msg.Width, msg.Height)
		return d, cmd

	case logoutStatusLoadedMsg:
		if msg.owner != d || msg.seq != d.statusSeq {
			return d, nil
		}
		d.status = msg.status
		d.statusLoading = false
		d.scrollview.SetScrollOffset(0)
		if d.verifyOnClose || d.step == logoutStepSuccess {
			closing := d.verifyOnClose
			d.verifyOnClose = false
			// Interactive sign-out can report a replacement login without offering to remove it.
			reportReplacement := d.onSuccess == nil && d.status.SignedIn
			if d.status.Unreadable || (!reportReplacement && d.hasRemovableCredentials()) {
				d.step = logoutStepConfirm
				d.staleNotice = "Stored credentials changed. Review the updated status before continuing."
			} else if closing {
				d.Close()
				return d, tea.Sequence(d.closeSelfCmd(), d.onSuccess)
			}
		}
		return d, nil

	case logoutCompletedMsg:
		if msg.owner != d || msg.seq != d.logoutSeq {
			return d, nil
		}
		if d.cancel != nil {
			d.cancel()
			d.cancel = nil
		}
		if d.cancelling {
			d.closed = true
			d.cancelling = false
			cmd := d.closeAfterCancellation(msg.removed, msg.err)
			return d, cmd
		}
		if msg.err != nil {
			if errors.Is(msg.err, context.Canceled) {
				d.closed = true
				cmd := d.closeAfterCancellation(false, msg.err)
				return d, cmd
			}
			if errors.Is(msg.err, ErrLogoutCredentialsChanged) {
				d.staleNotice = "Stored credentials changed before sign-out (for example, another session signed in). Review the updated status below."
				d.step = logoutStepConfirm
				cmd := d.startStatusLoad()
				return d, cmd
			}
			d.step = logoutStepError
			d.err = msg.err
			d.scrollview.SetScrollOffset(0)
			return d, nil
		}
		d.removed = msg.removed
		d.step = logoutStepSuccess
		d.scrollview.SetScrollOffset(0)
		cmd := d.startStatusLoad()
		return d, cmd

	case logoutTickMsg:
		if msg.owner != d {
			return d, nil
		}
		if d.step == logoutStepRemoving || d.statusLoading {
			d.advanceSpinner()
			cmd := d.spinnerTick(logoutTickMsg{owner: d})
			return d, cmd
		}
		return d, nil

	case tea.KeyPressMsg:
		cmd := d.handleKey(msg)
		return d, cmd
	}

	return d, nil
}

func (d *logoutDialog) handleKey(msg tea.KeyPressMsg) tea.Cmd {
	switch d.step {
	case logoutStepConfirm:
		switch {
		case key.Matches(msg, logoutDialogKeys.Copy) && d.canCopyPath():
			return messagecomponents.CopyTextToClipboard(d.status.CredentialsPath)
		case !d.statusLoading && !d.hasRemovableCredentials() &&
			(key.Matches(msg, logoutDialogKeys.Enter) || key.Matches(msg, logoutDialogKeys.Close)):
			return d.closeAfterResult()
		case key.Matches(msg, logoutDialogKeys.Close), key.Matches(msg, logoutDialogKeys.No):
			d.Close()
			return tea.Sequence(d.closeSelfCmd(), d.onDiscard)
		case key.Matches(msg, logoutDialogKeys.Yes):
			if !d.statusLoading && d.hasRemovableCredentials() && d.layout().compact == "" {
				return d.startLogout()
			}
		}

	case logoutStepRemoving:
		if key.Matches(msg, logoutDialogKeys.Close) {
			if !d.cancelling {
				d.cancelling = true
				if d.cancel != nil {
					d.cancel()
				}
				return nil
			}
			// Second Esc force-closes without blocking if the underlying
			// filesystem call has not returned yet.
			d.Close()
			return tea.Sequence(
				d.closeSelfCmd(),
				notification.InfoCmd(d.providerDisplayName()+" sign-out cancellation requested; removal may still finish if already in progress."),
				d.onDiscard,
			)
		}

	case logoutStepSuccess:
		if d.statusLoading {
			if key.Matches(msg, logoutDialogKeys.Close) {
				d.Close()
				return tea.Sequence(d.closeSelfCmd(), d.onDiscard)
			}
			return nil
		}
		if key.Matches(msg, logoutDialogKeys.Close) || key.Matches(msg, logoutDialogKeys.Enter) {
			return d.closeAfterResult()
		}

	case logoutStepError:
		switch {
		case key.Matches(msg, logoutDialogKeys.Close):
			d.Close()
			return tea.Sequence(d.closeSelfCmd(), d.onDiscard)
		case key.Matches(msg, logoutDialogKeys.Retry):
			return d.startLogout()
		}
	}
	return nil
}

func (d *logoutDialog) closeAfterCancellation(removed bool, err error) tea.Cmd {
	name := d.providerDisplayName()
	var notice tea.Cmd
	switch {
	case errors.Is(err, context.Canceled):
		notice = notification.InfoCmd(name + " sign-out cancelled. Stored credentials were not removed.")
	case err == nil && removed:
		notice = notification.InfoCmd(name + " sign-out completed before cancellation; local credentials were removed.")
	case err == nil:
		notice = notification.InfoCmd(name + " sign-out cancelled; no stored credentials were found.")
	default:
		notice = notification.ErrorCmd(fmt.Sprintf("%s sign-out failed before cancellation completed: %s", name, sanitizeTerminalText(err.Error())))
	}
	return tea.Sequence(d.closeSelfCmd(), notice, d.onDiscard)
}

func (d *logoutDialog) layout() authModalLayout {
	// On confirm with removable credentials, refuse blind confirmation if the
	// terminal cannot display the status and the first line of warnings.
	confirming := d.step == logoutStepConfirm && !d.statusLoading && d.hasRemovableCredentials()
	var minViewport func(int) int
	if confirming {
		minViewport = func(innerWidth int) int {
			return lipgloss.Height(d.renderStatusSummary(innerWidth)) + 1
		}
	}
	return d.computeModalLayout(authModalSpec{
		title:         d.formatTitle("Sign Out"),
		renderBody:    d.renderBody,
		renderFooter:  d.renderFooterLines,
		minViewport:   minViewport,
		renderCompact: func() string { return d.compactView(confirming) },
	})
}

// Keep the active keys visible without the frame, even on a single row.
func (d *logoutDialog) compactView(confirming bool) string {
	width, height := max(1, d.Width()), max(1, d.Height())
	var body, help string
	if confirming {
		message := "Terminal too small. Resize to confirm."
		if width < len(message) {
			message = "Resize to confirm"
		}
		body = styles.WarningStyle.Render(ansi.Truncate(message, width, "…"))
		help = "Esc cancel"
	} else {
		body = d.renderBody(width)
		help = strings.Join(d.renderFooterLines(width, false), "\n")
	}
	if lipgloss.Width(help) > width || lipgloss.Height(help) > height || !strings.Contains(ansi.Strip(help), "Esc") {
		help = ansi.Truncate("Esc", width, "")
	}
	lines := strings.Split(body, "\n")
	lines = lines[:min(len(lines), height-lipgloss.Height(help))]
	for i, line := range lines {
		lines[i] = ansi.Truncate(line, width, "…")
	}
	return strings.Join(append(lines, help), "\n")
}

func (d *logoutDialog) renderFooterLines(width int, scrollable bool) []string {
	var lines []string
	var pairs []string
	switch d.step {
	case logoutStepConfirm:
		switch {
		case d.statusLoading:
			pairs = []string{"Esc", "cancel"}
		case d.hasRemovableCredentials():
			question := fmt.Sprintf("Remove local %s credentials?", d.providerDisplayName())
			if d.status.Corrupt {
				question = fmt.Sprintf("Remove corrupt local %s credentials file?", d.providerDisplayName())
			}
			lines = append(lines, strings.Split(styles.DialogQuestionStyle.Width(width).Render(question), "\n")...)
			if scrollable {
				pairs = append(pairs, "↑/↓", "scroll")
			}
			pairs = append(pairs, "y", "remove", "n/Esc", "cancel")
		default:
			if scrollable {
				pairs = append(pairs, "↑/↓", "scroll")
			}
			if d.canCopyPath() {
				pairs = append(pairs, "c", "copy path")
			}
			pairs = append(pairs, "Enter/Esc", "close")
		}
	case logoutStepRemoving:
		if d.cancelling {
			pairs = []string{"Esc", "force close"}
		} else {
			pairs = []string{"Esc", "cancel"}
		}
	case logoutStepSuccess:
		if d.statusLoading {
			pairs = []string{"Esc", "cancel"}
			break
		}
		if scrollable {
			pairs = append(pairs, "↑/↓", "scroll")
		}
		pairs = append(pairs, "Enter/Esc", "close")
	case logoutStepError:
		if scrollable {
			pairs = append(pairs, "↑/↓", "scroll")
		}
		pairs = append(pairs, "r", "retry", "Esc", "close")
	}
	return append(lines, renderWrappedHelpLines(width, pairs...)...)
}

func (d *logoutDialog) Position() (row, col int) {
	return d.centerModalPosition(d.layout())
}

func (d *logoutDialog) View() string {
	return d.renderModal(d.layout())
}

func (d *logoutDialog) renderBody(width int) string {
	switch d.step {
	case logoutStepConfirm:
		return d.renderConfirmBody(width)
	case logoutStepRemoving:
		return d.renderRemovingBody(width)
	case logoutStepSuccess:
		return d.renderSuccessBody(width)
	case logoutStepError:
		return d.renderErrorBody(width)
	default:
		return ""
	}
}

func (d *logoutDialog) renderStatusSummary(width int) string {
	switch {
	case d.status.Unreadable:
		return styles.WarningStyle.Width(width).Render("Status: Credentials entry is unreadable, a directory, or a symlink")
	case d.status.SignedIn && d.status.AccountLabel != "":
		return styles.SuccessStyle.Width(width).Render("Status: Signed in as " + sanitizeTerminalText(d.status.AccountLabel))
	case d.status.SignedIn:
		return styles.SuccessStyle.Width(width).Render("Status: Signed in")
	case d.status.Corrupt:
		return styles.WarningStyle.Width(width).Render("Status: Stored credentials file is corrupt")
	case d.status.HasStoredFile:
		return styles.WarningStyle.Width(width).Render("Status: Incomplete local credentials file found")
	default:
		return styles.MutedStyle.Width(width).Render("Status: Not signed in (no local credentials file found)")
	}
}

func (d *logoutDialog) renderConfirmBody(width int) string {
	if d.statusLoading {
		return styles.InfoStyle.Width(width).Render(
			d.spinnerGlyph(logoutSpinnerFrames) + " Checking local " + d.providerDisplayName() + " credentials…",
		)
	}

	if d.status.Unreadable {
		path := d.status.CredentialsPath
		label := "Inspect and remove it manually:"
		if path == "" {
			path = "~/.config/cagent/chatgpt-auth.json"
		} else if !d.canCopyPath() {
			label = "Escaped path (display only)"
			path = strings.ReplaceAll(strconv.QuoteToASCII(path), " ", `\x20`)
		}
		blocks := []string{d.renderStatusSummary(width)}
		if d.staleNotice != "" {
			blocks = append(blocks, "", styles.WarningStyle.Width(width).Render(d.staleNotice))
		}
		blocks = append(blocks,
			"",
			styles.WarningStyle.Width(width).Render(
				"For safety, /logout will not remove an entry whose contents cannot be read and verified.",
			),
			"",
			styles.DialogContentStyle.Width(width).Render(label),
			styles.DialogContentStyle.Render(ansi.Hardwrap(path, width, true)),
		)
		return strings.Join(blocks, "\n")
	}

	if !d.hasRemovableCredentials() {
		blocks := []string{d.renderStatusSummary(width)}
		if d.staleNotice != "" {
			blocks = append(blocks, "", styles.WarningStyle.Width(width).Render(d.staleNotice))
		}
		blocks = append(blocks, "", styles.DialogContentStyle.Width(width).Render(
			"There are no stored local credentials to remove.",
		))
		if d.status.EnvOverrideActive {
			blocks = append(blocks, "", styles.WarningStyle.Width(width).Render(
				"An explicit token (CHATGPT_OAUTH_TOKEN or token_key) remains configured.",
			))
		} else {
			blocks = append(blocks, "", styles.MutedStyle.Width(width).Render(
				"Any CHATGPT_OAUTH_TOKEN or custom model token_key set via environment, env file, or secrets is not managed by /logout.",
			))
		}
		return strings.Join(blocks, "\n")
	}

	name := d.providerDisplayName()
	blocks := []string{d.renderStatusSummary(width)}
	if d.staleNotice != "" {
		blocks = append(blocks, styles.WarningStyle.Width(width).Render(d.staleNotice))
	}

	warnings := []string{
		"• Stop older Docker Agent processes. They can recreate credentials in this config.",
		"• Shared config: signs out all tabs and Docker Agent sessions.",
		"• Local only: browser sign-in and server tokens stay active.",
	}
	if d.status.EnvOverrideActive {
		warnings = append(warnings, "• Explicit token (CHATGPT_OAUTH_TOKEN or token_key) remains configured.")
	} else {
		warnings = append(warnings, "• Env / token_key: explicit CHATGPT_OAUTH_TOKEN or custom model token_key values remain active.")
	}
	if d.status.ActiveModelUsesProvider {
		warnings = append(warnings, fmt.Sprintf(
			"• Current %s model: requests relying on stored credentials may fail.",
			name,
		))
	} else {
		warnings = append(warnings, fmt.Sprintf(
			"• Active %s models: requests relying on stored credentials may fail.",
			name,
		))
	}

	for _, w := range warnings {
		blocks = append(blocks, styles.WarningStyle.Width(width).Render(w))
	}
	return strings.Join(blocks, "\n")
}

func (d *logoutDialog) renderRemovingBody(width int) string {
	msg := d.spinnerGlyph(logoutSpinnerFrames) + " Removing local " + d.providerDisplayName() + " credentials…"
	if d.cancelling {
		msg = d.spinnerGlyph(logoutSpinnerFrames) + " Cancelling sign-out…"
	}
	return styles.InfoStyle.Width(width).Render(msg)
}

func (d *logoutDialog) renderSuccessBody(width int) string {
	if d.statusLoading {
		return styles.MutedStyle.Width(width).Render("Checking active configuration…")
	}
	name := d.providerDisplayName()
	var blocks []string

	switch {
	case d.status.SignedIn:
		blocks = append(blocks, styles.WarningStyle.Width(width).Render(
			"New local credentials are active (for example, from a concurrent sign-in).",
		))
	case d.removed:
		blocks = append(blocks,
			styles.SuccessStyle.Width(width).Render(fmt.Sprintf("✓ Signed out of %s locally.", name)),
			"",
			styles.DialogContentStyle.Width(width).Render(
				"Local credentials were removed. Other tabs and sessions sharing this config will no longer use the stored login.",
			),
			"",
			styles.MutedStyle.Width(width).Render(
				"This is a local-only sign-out; your browser session and server-side tokens were not revoked.",
			),
		)
	default:
		blocks = append(blocks,
			styles.InfoStyle.Width(width).Render(fmt.Sprintf("No stored %s credentials were found.", name)),
			"",
			styles.DialogContentStyle.Width(width).Render(
				"The local credentials file was already absent (for example, removed by another session).",
			),
		)
	}

	if d.status.EnvOverrideActive {
		blocks = append(blocks, "", styles.WarningStyle.Width(width).Render(
			"An explicit token (CHATGPT_OAUTH_TOKEN or token_key) remains configured.",
		))
	}
	if d.status.ActiveModelUsesProvider && !d.status.SignedIn {
		blocks = append(blocks, "", styles.WarningStyle.Width(width).Render(
			fmt.Sprintf("Your current agent uses a %s model; requests relying on stored credentials may fail until /login or /model.", name),
		))
	} else if !d.status.EnvOverrideActive && !d.status.SignedIn {
		blocks = append(blocks, "", styles.MutedStyle.Width(width).Render(
			"Sign in again anytime with /login, or switch models with /model.",
		))
	}

	return strings.Join(blocks, "\n")
}

func (d *logoutDialog) renderErrorBody(width int) string {
	errText := "unknown error"
	if d.err != nil {
		errText = sanitizeTerminalText(d.err.Error())
	}

	blocks := []string{
		styles.ErrorStyle.Width(width).Render("✗ Sign-out failed: " + errText),
	}

	switch {
	case errors.Is(d.err, syscall.EROFS):
		blocks = append(blocks, "", styles.WarningStyle.Width(width).Render(
			"The config directory is mounted read-only (for example, inside a sandbox with a read-only config mount). Remove the credentials file from a host where the config directory is writable.",
		))
	case errors.Is(d.err, fs.ErrPermission):
		blocks = append(blocks, "", styles.WarningStyle.Width(width).Render(
			"Permission denied removing the stored credentials file. Check config directory permissions or remove the file manually.",
		))
	}

	blocks = append(blocks, "", styles.DialogContentStyle.Width(width).Render(
		"Stored credentials may still be present on disk.",
	))
	return strings.Join(blocks, "\n")
}

// Keep terminal controls and invisible formatting out of both the view and clipboard.
func (d *logoutDialog) canCopyPath() bool {
	path := d.status.CredentialsPath
	if d.statusLoading || !d.status.Unreadable || path == "" || !utf8.ValidString(path) {
		return false
	}
	for _, r := range path {
		if !strconv.IsPrint(r) {
			return false
		}
	}
	return true
}

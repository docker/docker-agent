package dialog

import (
	"context"
	"errors"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/scrollview"
	"github.com/docker/docker-agent/pkg/tui/dialog/common"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

const (
	authDialogWidthPercent    = 75
	authDialogMinWidth        = 52
	authDialogMaxWidth        = 92
	loginSpinnerFrameDuration = animation.ChatSpinnerFrameDuration
)

// ErrLogoutCredentialsChanged is returned by LoginProvider.Logout when the
// stored credentials changed (or became unverifiable) between confirmation and
// removal.
var ErrLogoutCredentialsChanged = errors.New("stored credentials changed before sign-out")

// LoginStatus describes a provider's current local credential state for
// display in the /login and /logout dialogs. It intentionally excludes secrets.
type LoginStatus struct {
	SignedIn                bool
	HasStoredFile           bool
	AccountLabel            string
	Corrupt                 bool
	Unreadable              bool
	CredentialsPath         string
	EnvOverrideActive       bool
	ActiveModelUsesProvider bool
	// Fingerprint carries an opaque non-secret snapshot token passed back to
	// LoginProvider.Logout so sign-out can refuse deleting a replacement login.
	Fingerprint any
}

// LoginOutcome summarizes a completed sign-in for display. It carries only
// non-secret display metadata.
type LoginOutcome struct {
	AccountLabel string
}

// LoginFlow represents an in-progress interactive login started by a
// LoginProvider. Implementations own any local callback listener and must
// release resources when Cancel or Close is called.
type LoginFlow interface {
	AuthURL() string
	OpenBrowser(ctx context.Context) error
	Wait(ctx context.Context) (LoginOutcome, error)
	// Cancel returns context.Canceled or the result that settled first.
	Cancel() (LoginOutcome, error)
	Close() error
}

// LoginProvider describes one authentication provider supported by /login
// and /logout.
type LoginProvider struct {
	ID           string
	Name         string
	CallbackNote string
	EffectNote   string
	Status       func() LoginStatus
	Start        func(ctx context.Context) (LoginFlow, error)
	Logout       func(ctx context.Context, expected any) (removed bool, err error)
}

type authDiscardable interface {
	Close()
	setDiscardCommand(cmd tea.Cmd)
	discardCommand() tea.Cmd
}

// IsAuthDialog reports whether d is either the /login or /logout dialog.
func IsAuthDialog(d Dialog) bool {
	return IsLoginDialog(d) || IsLogoutDialog(d)
}

// SetAuthDiscardCommand configures cmd before an authentication dialog opens.
func SetAuthDiscardCommand(d Dialog, cmd tea.Cmd) {
	if ad, ok := d.(authDiscardable); ok {
		ad.setDiscardCommand(cmd)
	}
}

// DiscardAuthDialog releases a rejected dialog and reports any held prompts.
func DiscardAuthDialog(d Dialog) tea.Cmd {
	if ad, ok := d.(authDiscardable); ok {
		ad.Close()
		return ad.discardCommand()
	}
	return nil
}

// authDialogChrome holds shared modal state, timing, spinner, scrollview, and
// frame-rendering plumbing embedded by the /login and /logout dialogs.
type authDialogChrome struct {
	BaseDialog

	ctx        context.Context //nolint:containedctx // Dialog owns the interactive auth cancellation scope.
	provider   LoginProvider
	closed     bool
	now        func() time.Time
	startedAt  time.Time
	frame      int
	onSuccess  tea.Cmd
	onDiscard  tea.Cmd
	scrollview *scrollview.Model
}

func newAuthDialogChrome(ctx context.Context, provider LoginProvider, scrollOpts ...scrollview.Option) authDialogChrome {
	opts := append([]scrollview.Option{
		scrollview.WithReserveScrollbarSpace(true),
		scrollview.WithKeyMap(scrollview.ReadOnlyScrollKeyMap()),
	}, scrollOpts...)
	return authDialogChrome{
		ctx:        ctx,
		provider:   provider,
		now:        time.Now,
		scrollview: scrollview.New(opts...),
	}
}

func (c *authDialogChrome) setDiscardCommand(cmd tea.Cmd) { c.onDiscard = cmd }
func (c *authDialogChrome) discardCommand() tea.Cmd       { return c.onDiscard }

func (c *authDialogChrome) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *authDialogChrome) resetSpinner() {
	c.startedAt = c.currentTime()
	c.frame = 0
}

func (c *authDialogChrome) advanceSpinner() {
	c.frame = animation.TimedStep(c.currentTime().Sub(c.startedAt), loginSpinnerFrameDuration)
}

func (c *authDialogChrome) spinnerTick(msg tea.Msg) tea.Cmd {
	return tea.Tick(loginSpinnerFrameDuration, func(time.Time) tea.Msg { return msg })
}

func (c *authDialogChrome) spinnerGlyph(frames []string) string {
	if len(frames) == 0 {
		return "⠋"
	}
	return frames[c.frame%len(frames)]
}

func (c *authDialogChrome) providerDisplayName() string {
	if c.provider.Name != "" {
		return c.provider.Name
	}
	return "Provider"
}

func (c *authDialogChrome) formatTitle(prefix string) string {
	if c.provider.Name != "" {
		return prefix + " — " + c.provider.Name
	}
	return prefix
}

type authModalSpec struct {
	title           string
	renderBody      func(innerWidth int) string
	renderFooter    func(contentWidth int, scrollable bool) []string
	minViewport     func(innerWidth int) int
	renderCompact   func() string
	trimFooterToFit bool
}

type authModalLayout struct {
	dialogWidth  int
	contentWidth int
	viewport     int
	title        string
	bodyLines    []string
	footerLines  []string
	compact      string
}

func (l authModalLayout) dialogHeight() int {
	if l.compact != "" {
		return lipgloss.Height(l.compact)
	}
	return l.viewport + styles.DialogStyle.GetVerticalFrameSize() + lipgloss.Height(l.title) + 1 + footerRows(l.footerLines)
}

func (c *authDialogChrome) computeModalLayout(spec authModalSpec) authModalLayout {
	dialogWidth := c.ComputeDialogWidth(authDialogWidthPercent, authDialogMinWidth, authDialogMaxWidth)
	contentWidth := max(1, c.ContentWidth(dialogWidth, 2))
	innerWidth := max(1, contentWidth-c.scrollview.ReservedCols())

	title := RenderTitle(spec.title, contentWidth, styles.DialogTitleStyle)
	maxHeight := 32
	if screenH := c.Height(); screenH > 0 {
		if screenH <= 18 {
			maxHeight = screenH
		} else {
			maxHeight = min(screenH, max(12, screenH*85/100))
		}
	}

	fixedHeight := styles.DialogStyle.GetVerticalFrameSize() + lipgloss.Height(title) + 1
	bodyLines := strings.Split(spec.renderBody(innerWidth), "\n")
	footerLines := spec.renderFooter(contentWidth, false)

	avail := maxHeight - fixedHeight - footerRows(footerLines)
	if len(bodyLines) > max(1, avail) {
		footerLines = spec.renderFooter(contentWidth, true)
		avail = maxHeight - fixedHeight - footerRows(footerLines)
	}

	if spec.renderCompact != nil {
		minViewport := 1
		if spec.minViewport != nil {
			minViewport = max(1, spec.minViewport(innerWidth))
		}
		if (c.Width() > 0 && dialogWidth > c.Width()) || (c.Height() > 0 && avail < minViewport) {
			view := spec.renderCompact()
			return authModalLayout{dialogWidth: lipgloss.Width(view), compact: view}
		}
	}

	if spec.trimFooterToFit {
		// Keep the last footer line (which contains Esc) visible on short screens.
		maxFooter := max(1, maxHeight-fixedHeight-2)
		if len(footerLines) > maxFooter {
			footerLines = footerLines[len(footerLines)-maxFooter:]
			avail = maxHeight - fixedHeight - footerRows(footerLines)
		}
	}

	viewport := max(1, min(len(bodyLines), avail))
	return authModalLayout{
		dialogWidth:  dialogWidth,
		contentWidth: contentWidth,
		viewport:     viewport,
		title:        title,
		bodyLines:    bodyLines,
		footerLines:  footerLines,
	}
}

func (c *authDialogChrome) centerModalPosition(l authModalLayout) (row, col int) {
	return CenterPosition(c.Width(), c.Height(), l.dialogWidth, l.dialogHeight())
}

func (c *authDialogChrome) renderModal(l authModalLayout) string {
	if l.compact != "" {
		return l.compact
	}
	c.scrollview.SetSize(l.contentWidth, l.viewport)
	c.scrollview.SetContent(l.bodyLines, len(l.bodyLines))

	row, col := c.centerModalPosition(l)
	frameTop := styles.DialogStyle.GetBorderTopSize() + styles.DialogStyle.GetPaddingTop()
	frameLeft := styles.DialogStyle.GetBorderLeftSize() + styles.DialogStyle.GetPaddingLeft()
	c.scrollview.SetPosition(col+frameLeft, row+frameTop+lipgloss.Height(l.title)+1)

	parts := []string{
		l.title,
		RenderSeparator(l.contentWidth),
	}
	parts = append(parts, strings.Split(c.scrollview.View(), "\n")...)
	if len(l.footerLines) > 0 {
		parts = append(parts, "")
		parts = append(parts, l.footerLines...)
	}

	return styles.DialogStyle.Width(l.dialogWidth).Render(lipgloss.JoinVertical(lipgloss.Left, parts...))
}

func footerRows(lines []string) int {
	if len(lines) == 0 {
		return 0
	}
	return 1 + len(lines)
}

func renderWrappedHelpLines(width int, pairs ...string) []string {
	if len(pairs) == 0 {
		return nil
	}
	var lines []string
	start := 0
	for i := 2; i <= len(pairs); i += 2 {
		if i > start+2 && common.HelpKeysWidth(pairs[start:i]...) > width {
			lines = append(lines, strings.Split(RenderHelpKeys(width, pairs[start:i-2]...), "\n")...)
			start = i - 2
		}
	}
	return append(lines, strings.Split(RenderHelpKeys(width, pairs[start:]...), "\n")...)
}

// sanitizeTerminalText strips ANSI escape sequences and replaces any remaining
// C0/C1 control characters so untrusted error strings cannot inject terminal
// control sequences into the rendered modal.
func sanitizeTerminalText(s string) string {
	stripped := ansi.Strip(s)
	return strings.Map(func(r rune) rune {
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
			return ' '
		}
		return r
	}, stripped)
}

// wrapHard breaks s into lines of at most width runes so long URLs stay inside
// the dialog border without truncating query parameters.
func wrapHard(s string, width int) string {
	if width <= 0 || len(s) <= width {
		return s
	}
	runes := []rune(s)
	var b strings.Builder
	for i := 0; i < len(runes); i += width {
		if i > 0 {
			b.WriteByte('\n')
		}
		end := min(i+width, len(runes))
		b.WriteString(string(runes[i:end]))
	}
	return b.String()
}

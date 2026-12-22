package dialog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/atotto/clipboard"
	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/tui/animation"
	"github.com/docker/docker-agent/pkg/tui/components/notification"
	"github.com/docker/docker-agent/pkg/tui/components/scrollview"
	"github.com/docker/docker-agent/pkg/tui/core"
	"github.com/docker/docker-agent/pkg/tui/core/layout"
	"github.com/docker/docker-agent/pkg/tui/dialog/common"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

const (
	loginDialogWidthPercent   = 75
	loginDialogMinWidth       = 52
	loginDialogMaxWidth       = 92
	loginSpinnerFrameDuration = animation.ChatSpinnerFrameDuration
	loginAuthURLHyperlinkID   = "id=login-auth-url"
)

// CloseLoginDialogMsg removes the matching /login dialog instance from the
// dialog stack without popping any other dialog (such as a tool confirmation)
// that may have stacked on top before this message was delivered.
type CloseLoginDialogMsg struct {
	Owner Dialog
}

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

// LoginDialogOption customizes a login dialog (primarily for testing).
type LoginDialogOption func(*loginDialog)

// WithLoginClipboardWriter overrides the platform clipboard writer used when
// copying the authorization URL.
func WithLoginClipboardWriter(fn func(string) error) LoginDialogOption {
	return func(d *loginDialog) {
		if fn != nil {
			d.clipboardWrite = fn
		}
	}
}

// WithLoginSuccessCommand runs cmd after the user dismisses a successful login.
func WithLoginSuccessCommand(cmd tea.Cmd) LoginDialogOption {
	return func(d *loginDialog) { d.onSuccess = cmd }
}

// SetAuthDiscardCommand configures cmd before an authentication dialog opens.
func SetAuthDiscardCommand(d Dialog, cmd tea.Cmd) {
	switch d := d.(type) {
	case *loginDialog:
		d.onDiscard = cmd
	case *logoutDialog:
		d.onDiscard = cmd
	}
}

// DiscardAuthDialog releases a rejected dialog and reports any held prompts.
func DiscardAuthDialog(d Dialog) tea.Cmd {
	switch d := d.(type) {
	case *loginDialog:
		d.Close()
		return d.onDiscard
	case *logoutDialog:
		d.Close()
		return d.onDiscard
	default:
		return nil
	}
}

type loginStep int

const (
	loginStepStarting loginStep = iota
	loginStepAuthorizing
	loginStepSuccess
	loginStepError
)

// loginStartSlot pairs a starting goroutine with dialog cancellation so that
// cancelling before loginStartedMsg is delivered still closes the bound flow
// and releases its callback listener, even if the dialog has already been
// removed from the dialog manager stack.
type loginStartSlot struct {
	mu        sync.Mutex
	cancelled bool
	flow      LoginFlow
}

func (s *loginStartSlot) bind(ctx context.Context, flow LoginFlow) bool {
	s.mu.Lock()
	if s.cancelled || ctx.Err() != nil {
		s.cancelled = true
		s.mu.Unlock()
		if flow != nil {
			_, _ = flow.Cancel()
		}
		return false
	}
	s.flow = flow
	s.mu.Unlock()
	return true
}

func (s *loginStartSlot) cancel() (LoginOutcome, error) {
	s.mu.Lock()
	s.cancelled = true
	flow := s.flow
	s.flow = nil
	s.mu.Unlock()
	if flow == nil {
		return LoginOutcome{}, context.Canceled
	}
	return flow.Cancel()
}

type loginStartedMsg struct {
	owner *loginDialog
	flow  LoginFlow
	err   error
}

// BroadcastToDialogs implements Broadcastable so async start completion is not
// dropped if another dialog (e.g. help or exit confirmation) temporarily stacks
// on top of the login dialog.
func (loginStartedMsg) BroadcastToDialogs() {}

type loginCompletedMsg struct {
	owner   *loginDialog
	outcome LoginOutcome
	err     error
}

// BroadcastToDialogs implements Broadcastable.
func (loginCompletedMsg) BroadcastToDialogs() {}

type loginBrowserOpenedMsg struct {
	owner *loginDialog
	err   error
}

// BroadcastToDialogs implements Broadcastable.
func (loginBrowserOpenedMsg) BroadcastToDialogs() {}

type loginClipboardCopiedMsg struct {
	owner *loginDialog
	err   error
}

// BroadcastToDialogs implements Broadcastable.
func (loginClipboardCopiedMsg) BroadcastToDialogs() {}

type loginURLSavedMsg struct {
	owner *loginDialog
	path  string
	err   error
}

func (loginURLSavedMsg) BroadcastToDialogs() {}

type loginTickMsg struct {
	owner *loginDialog
}

// BroadcastToDialogs implements Broadcastable.
func (loginTickMsg) BroadcastToDialogs() {}

var loginDialogKeys = struct {
	Close, Enter, Open, Copy, Save, Plain, Up, Down, PgUp, PgDown, Home, End key.Binding
}{
	Close:  key.NewBinding(key.WithKeys("esc")),
	Enter:  key.NewBinding(key.WithKeys("enter")),
	Open:   key.NewBinding(key.WithKeys("o")),
	Copy:   key.NewBinding(key.WithKeys("c")),
	Save:   key.NewBinding(key.WithKeys("s")),
	Plain:  key.NewBinding(key.WithKeys("p")),
	Up:     key.NewBinding(key.WithKeys("up", "k")),
	Down:   key.NewBinding(key.WithKeys("down", "j")),
	PgUp:   key.NewBinding(key.WithKeys("pgup")),
	PgDown: key.NewBinding(key.WithKeys("pgdown")),
	Home:   key.NewBinding(key.WithKeys("home")),
	End:    key.NewBinding(key.WithKeys("end")),
}

// loginDialog implements the /login TUI modal for a single provider attempt.
// Each instance starts once on Init(); to retry after an error, dismiss with
// Esc and run /login again.
type loginDialog struct {
	BaseDialog

	ctx            context.Context //nolint:containedctx // Dialog owns the interactive login cancellation scope.
	provider       LoginProvider
	step           loginStep
	status         LoginStatus
	wasSignedIn    bool
	activeSlot     *loginStartSlot
	flow           LoginFlow
	flowCtx        context.Context //nolint:containedctx // Current login attempt's cancellation scope shared by Start and Wait.
	authURL        string
	cancel         context.CancelFunc
	stopShutdown   func() bool
	closed         bool
	plainCopy      bool
	plainOffset    int
	now            func() time.Time
	startedAt      time.Time
	frame          int
	browserNotice  string
	browserFailed  bool
	copiedNotice   string
	copyPending    bool
	saveNotice     string
	copyFailed     bool
	outcome        LoginOutcome
	err            error
	clipboardWrite func(string) error
	onSuccess      tea.Cmd
	onDiscard      tea.Cmd
	scrollview     *scrollview.Model
}

// NewLoginDialog creates the /login modal for provider and starts its sign-in
// flow on Init (without auto-launching a browser).
func NewLoginDialog(ctx context.Context, provider LoginProvider, opts ...LoginDialogOption) Dialog {
	d := &loginDialog{
		ctx:            ctx,
		provider:       provider,
		step:           loginStepStarting,
		now:            time.Now,
		clipboardWrite: clipboard.WriteAll,
		scrollview: scrollview.New(
			scrollview.WithReserveScrollbarSpace(true),
			scrollview.WithKeyMap(scrollview.ReadOnlyScrollKeyMap()),
		),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(d)
		}
	}
	d.refreshStatus()
	return d
}

// IsLoginDialog reports whether d is the /login dialog.
func IsLoginDialog(d Dialog) bool {
	_, ok := d.(*loginDialog)
	return ok
}

// IsAuthDialog reports whether d is either the /login or /logout dialog.
func IsAuthDialog(d Dialog) bool {
	return IsLoginDialog(d) || IsLogoutDialog(d)
}

// FixedPosition reports whether the dialog is currently showing the borderless
// full-width plain-text URL copy view, which must stay anchored at column 0
// with no drag offset.
func (d *loginDialog) FixedPosition() bool {
	return d.step == loginStepAuthorizing && d.plainCopy
}

// UsesNativeTextSelection reports whether the dialog is showing its borderless
// plain-text copy view, where terminal mouse reporting must be disabled so
// ordinary drag-to-select copies the URL cleanly.
func (d *loginDialog) UsesNativeTextSelection() bool {
	return d.FixedPosition()
}

func (d *loginDialog) setPlainCopy(on bool) {
	if d.plainCopy == on {
		return
	}
	d.plainCopy = on
	d.plainOffset = 0
	if on {
		// Release any active scrollbar pointer/animation lease before
		// activeScrollview() hides the scrollview from the dialog manager.
		d.scrollview.ClearScrollbarPointer()
	}
}

func (d *loginDialog) currentTime() time.Time {
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}

func (d *loginDialog) closeSelfCmd() tea.Cmd {
	return core.CmdHandler(CloseLoginDialogMsg{Owner: d})
}

func (d *loginDialog) Init() tea.Cmd {
	return d.start()
}

// Close cancels any active login flow, releases its local callback listener,
// and clears the ephemeral authorization URL. Called on Esc as well as
// programmatic dialog dismissal (CloseAllDialogsMsg, tab reset, app shutdown).
func (d *loginDialog) Close() {
	d.closed = true
	d.cancelActive()
}

func (d *loginDialog) cancelActive() <-chan loginCompletedMsg {
	if d.stopShutdown != nil {
		d.stopShutdown()
		d.stopShutdown = nil
	}
	if d.cancel != nil {
		d.cancel()
		d.cancel = nil
	}
	d.flowCtx = nil
	var cancel func() (LoginOutcome, error)
	if d.activeSlot != nil {
		cancel = d.activeSlot.cancel
		d.activeSlot = nil
	} else if d.flow != nil {
		cancel = d.flow.Cancel
	}
	d.flow = nil
	d.authURL = ""
	d.plainCopy = false
	d.plainOffset = 0
	d.browserNotice = ""
	d.browserFailed = false
	d.copiedNotice = ""
	d.copyFailed = false
	d.scrollview.ClearScrollbarPointer()
	if cancel == nil {
		return nil
	}
	// Cleanup must run even when the dialog manager discards the command.
	done := make(chan loginCompletedMsg, 1)
	go func() {
		outcome, err := cancel()
		done <- loginCompletedMsg{owner: d, outcome: outcome, err: err}
	}()
	return done
}

func (d *loginDialog) refreshStatus() {
	if d.provider.Status == nil {
		d.status = LoginStatus{}
		return
	}
	d.status = d.provider.Status()
}

func (d *loginDialog) start() tea.Cmd {
	if d.closed {
		return nil
	}
	d.cancelActive()
	d.refreshStatus()
	d.wasSignedIn = d.status.SignedIn
	d.err = nil
	d.outcome = LoginOutcome{}
	d.scrollview.SetScrollOffset(0)

	if d.provider.Start == nil {
		d.step = loginStepError
		d.err = fmt.Errorf("login is not configured for provider %q", d.provider.Name)
		return nil
	}

	d.step = loginStepStarting
	d.startedAt = d.currentTime()
	d.frame = 0
	flowCtx, cancel := context.WithCancel(d.ctx)
	d.flowCtx = flowCtx
	d.cancel = cancel
	slot := &loginStartSlot{}
	d.activeSlot = slot
	// Tie listener cleanup directly to parent-context shutdown so cancelling the
	// TUI context aborts both starting and waiting logins even if Bubble Tea
	// exits without delivering loginStartedMsg.
	d.stopShutdown = context.AfterFunc(flowCtx, func() {
		_, _ = slot.cancel()
	})

	startFn := d.provider.Start
	startCmd := func() tea.Msg {
		flow, err := startFn(flowCtx)
		if err == nil && flow != nil {
			if !slot.bind(flowCtx, flow) {
				return loginStartedMsg{owner: d, err: context.Canceled}
			}
		}
		return loginStartedMsg{owner: d, flow: flow, err: err}
	}
	return tea.Batch(startCmd, d.tick())
}

func (d *loginDialog) waitForFlow(flow LoginFlow, waitCtx context.Context) tea.Cmd {
	return func() tea.Msg {
		outcome, err := flow.Wait(waitCtx)
		return loginCompletedMsg{owner: d, outcome: outcome, err: err}
	}
}

func (d *loginDialog) tick() tea.Cmd {
	return tea.Tick(loginSpinnerFrameDuration, func(time.Time) tea.Msg {
		return loginTickMsg{owner: d}
	})
}

func (d *loginDialog) openInBrowser() tea.Cmd {
	if d.step != loginStepAuthorizing || d.flow == nil {
		return nil
	}
	flow := d.flow
	ctx := d.flowCtx
	d.browserNotice = "Launching browser…"
	d.browserFailed = false
	return func() tea.Msg {
		err := ctx.Err()
		if err == nil {
			err = flow.OpenBrowser(ctx)
		}
		return loginBrowserOpenedMsg{owner: d, err: err}
	}
}

func (d *loginDialog) copyAuthURL() tea.Cmd {
	if d.step != loginStepAuthorizing || d.authURL == "" || d.copyPending {
		return nil
	}
	authURL, ctx := d.authURL, d.flowCtx
	writer := d.clipboardWrite
	d.copyFailed = false
	d.copyPending = true
	d.copiedNotice = "Requesting clipboard copy…"
	return tea.Sequence(
		func() tea.Msg {
			if ctx.Err() != nil {
				return nil
			}
			return tea.SetClipboard(authURL)()
		},
		func() tea.Msg {
			err := ctx.Err()
			if err == nil {
				err = writer(authURL)
			}
			return loginClipboardCopiedMsg{owner: d, err: err}
		},
	)
}

func (d *loginDialog) saveAuthURL() tea.Cmd {
	ctx, authURL := d.flowCtx, d.authURL
	if ctx == nil || authURL == "" {
		return nil
	}
	return func() tea.Msg {
		path, err := writeLoginURL(ctx, authURL)
		return loginURLSavedMsg{owner: d, path: path, err: err}
	}
}

func writeLoginURL(ctx context.Context, authURL string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	file, err := os.CreateTemp("", "docker-login-*.txt")
	if err != nil {
		return "", err
	}
	path := file.Name()
	_, writeErr := file.WriteString(authURL)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	context.AfterFunc(ctx, func() { _ = os.Remove(path) })
	return path, nil
}

func (d *loginDialog) Update(msg tea.Msg) (layout.Model, tea.Cmd) {
	if d.closed {
		if started, ok := msg.(loginStartedMsg); ok && started.owner == d && started.flow != nil {
			go func() { _ = started.flow.Close() }()
		}
		return d, nil
	}

	if keyMsg, ok := msg.(tea.KeyPressMsg); ok {
		if cmd := HandleQuit(keyMsg); cmd != nil {
			d.Close()
			return d, cmd
		}
	}

	if !d.FixedPosition() {
		if handled, cmd := d.scrollview.Update(msg); handled {
			return d, cmd
		}
	}

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		cmd := d.SetSize(msg.Width, msg.Height)
		if d.FixedPosition() {
			_, _, offset, _ := d.plainCopyLayout()
			d.plainOffset = offset
		}
		return d, cmd

	case loginStartedMsg:
		if msg.owner != d {
			return d, nil
		}
		if d.step != loginStepStarting {
			if msg.flow != nil {
				go func() { _ = msg.flow.Close() }()
			}
			return d, nil
		}
		if msg.err != nil {
			d.cancelActive()
			if errors.Is(msg.err, context.Canceled) {
				d.closed = true
				cmd := d.closeWithCancelNotice()
				return d, cmd
			}
			d.step = loginStepError
			d.err = msg.err
			d.scrollview.SetScrollOffset(0)
			return d, nil
		}
		if msg.flow == nil {
			d.cancelActive()
			d.step = loginStepError
			d.err = errors.New("login provider returned no flow")
			d.scrollview.SetScrollOffset(0)
			return d, nil
		}
		waitCtx := d.flowCtx
		if waitCtx == nil {
			var cancel context.CancelFunc
			waitCtx, cancel = context.WithCancel(d.ctx)
			d.flowCtx = waitCtx
			d.cancel = cancel
		}
		d.flow = msg.flow
		d.authURL = msg.flow.AuthURL()
		d.step = loginStepAuthorizing
		d.scrollview.SetScrollOffset(0)
		cmd := d.waitForFlow(msg.flow, waitCtx)
		return d, cmd

	case loginCompletedMsg:
		if msg.owner != d || (d.step != loginStepStarting && d.step != loginStepAuthorizing) {
			return d, nil
		}
		// Release flow resources and drop the ephemeral authorization URL.
		if d.stopShutdown != nil {
			d.stopShutdown()
			d.stopShutdown = nil
		}
		if d.cancel != nil {
			d.cancel()
			d.cancel = nil
		}
		d.flowCtx = nil
		d.activeSlot = nil
		if d.flow != nil {
			_ = d.flow.Close()
			d.flow = nil
		}
		d.authURL = ""
		d.setPlainCopy(false)
		d.browserNotice = ""
		d.browserFailed = false
		d.copiedNotice = ""
		d.copyPending = false
		d.copyFailed = false
		d.saveNotice = ""
		d.scrollview.SetScrollOffset(0)

		if msg.err != nil {
			if errors.Is(msg.err, context.Canceled) {
				d.closed = true
				cmd := d.closeWithCancelNotice()
				return d, cmd
			}
			d.step = loginStepError
			d.err = msg.err
			return d, nil
		}
		d.outcome = msg.outcome
		d.refreshStatus()
		d.step = loginStepSuccess
		return d, nil

	case loginBrowserOpenedMsg:
		if msg.owner != d || d.step != loginStepAuthorizing {
			return d, nil
		}
		if msg.err != nil {
			d.browserFailed = true
			d.browserNotice = fmt.Sprintf("Could not launch browser (%s). Copy the URL with c, or save it with s.", sanitizeTerminalText(msg.err.Error()))
		} else {
			d.browserFailed = false
			d.browserNotice = "Browser launch requested. Complete sign-in there and return here, or copy the URL with c."
		}
		return d, nil

	case loginURLSavedMsg:
		if msg.owner != d || d.step != loginStepAuthorizing {
			return d, nil
		}
		d.setPlainCopy(false)
		d.scrollview.SetScrollOffset(0)
		d.saveNotice = "URL saved for this sign-in: " + strconv.QuoteToASCII(msg.path)
		if msg.err != nil {
			d.saveNotice = "Could not save URL: " + sanitizeTerminalText(msg.err.Error())
		} else if d.Height() < 12 {
			d.saveNotice = filepath.Base(msg.path) + "\nIn your temporary directory."
		}
		return d, nil

	case loginClipboardCopiedMsg:
		if msg.owner != d || d.step != loginStepAuthorizing {
			return d, nil
		}
		d.copyPending = false
		if msg.err != nil {
			d.copyFailed = true
			d.copiedNotice = fmt.Sprintf("Requested terminal copy (OSC 52); local clipboard unavailable (%s). Press s to save the complete URL.", sanitizeTerminalText(msg.err.Error()))
			d.setPlainCopy(true)
		} else {
			d.copyFailed = false
			d.copiedNotice = "Authorization URL copied to clipboard."
		}
		return d, nil

	case loginTickMsg:
		if msg.owner != d {
			return d, nil
		}
		if d.step == loginStepStarting || d.step == loginStepAuthorizing {
			d.frame = animation.TimedStep(d.currentTime().Sub(d.startedAt), loginSpinnerFrameDuration)
			cmd := d.tick()
			return d, cmd
		}
		return d, nil

	case tea.KeyPressMsg:
		cmd := d.handleKey(msg)
		return d, cmd
	}

	return d, nil
}

func (d *loginDialog) handleKey(msg tea.KeyPressMsg) tea.Cmd {
	switch d.step {
	case loginStepStarting, loginStepAuthorizing:
		if key.Matches(msg, loginDialogKeys.Close) {
			d.closed = true
			done := d.cancelActive()
			if done == nil {
				return d.closeWithCancelNotice()
			}
			return tea.Sequence(d.closeSelfCmd(), func() tea.Msg {
				result := <-done
				return d.cancelNotice(result.outcome, result.err)()
			})
		}
		if d.step == loginStepAuthorizing {
			switch {
			case key.Matches(msg, loginDialogKeys.Open):
				return d.openInBrowser()
			case key.Matches(msg, loginDialogKeys.Copy):
				return d.copyAuthURL()
			case key.Matches(msg, loginDialogKeys.Save):
				return d.saveAuthURL()
			case key.Matches(msg, loginDialogKeys.Plain):
				d.setPlainCopy(!d.plainCopy)
			default:
				if d.FixedPosition() {
					d.handlePlainCopyScrollKey(msg)
				}
			}
		}

	case loginStepSuccess, loginStepError:
		if key.Matches(msg, loginDialogKeys.Close) || key.Matches(msg, loginDialogKeys.Enter) {
			d.Close()
			switch d.step {
			case loginStepSuccess:
				return tea.Sequence(d.closeSelfCmd(), d.onSuccess)
			default:
				return tea.Sequence(d.closeSelfCmd(), d.onDiscard)
			}
		}
	}
	return nil
}

func (d *loginDialog) providerDisplayName() string {
	if d.provider.Name != "" {
		return d.provider.Name
	}
	return "Provider"
}

func (d *loginDialog) dialogTitle() string {
	if d.provider.Name != "" {
		return "Sign In — " + d.provider.Name
	}
	return "Sign In"
}

func (d *loginDialog) closeWithCancelNotice() tea.Cmd {
	return tea.Sequence(d.closeSelfCmd(), d.cancelNotice(LoginOutcome{}, context.Canceled))
}

func (d *loginDialog) cancelNotice(outcome LoginOutcome, err error) tea.Cmd {
	providerName := d.providerDisplayName()
	if errors.Is(err, context.Canceled) {
		msg := providerName + " sign-in cancelled."
		if d.wasSignedIn {
			msg += " Existing credentials were not changed."
		}
		return tea.Sequence(notification.InfoCmd(msg), d.onDiscard)
	}
	if err != nil {
		msg := providerName + " sign-in failed: " + sanitizeTerminalText(err.Error())
		return tea.Sequence(notification.ErrorCmd(msg), d.onDiscard)
	}
	msg := providerName + " sign-in completed before cancellation; stored credentials were updated."
	if outcome.AccountLabel != "" {
		msg = fmt.Sprintf("%s sign-in completed as %s before cancellation; stored credentials were updated.", providerName, sanitizeTerminalText(outcome.AccountLabel))
	}
	return tea.Sequence(notification.SuccessCmd(msg), d.onSuccess)
}

type loginLayout struct {
	dialogWidth  int
	contentWidth int
	viewport     int
	title        string
	bodyLines    []string
	helpLines    []string
}

func (l loginLayout) dialogHeight() int {
	footer := 0
	if len(l.helpLines) > 0 {
		footer = 1 + len(l.helpLines)
	}
	return l.viewport + styles.DialogStyle.GetVerticalFrameSize() + lipgloss.Height(l.title) + 1 + footer
}

func (d *loginDialog) layout() loginLayout {
	dialogWidth := d.ComputeDialogWidth(loginDialogWidthPercent, loginDialogMinWidth, loginDialogMaxWidth)
	contentWidth := max(1, d.ContentWidth(dialogWidth, 2))
	innerWidth := max(1, contentWidth-d.scrollview.ReservedCols())

	bodyLines := strings.Split(d.renderBody(innerWidth), "\n")
	title := RenderTitle(d.dialogTitle(), contentWidth, styles.DialogTitleStyle)

	maxHeight := 32
	if screenH := d.Height(); screenH > 0 {
		if screenH <= 18 {
			maxHeight = screenH
		} else {
			maxHeight = min(screenH, max(12, screenH*85/100))
		}
	}

	fixedHeight := styles.DialogStyle.GetVerticalFrameSize() + lipgloss.Height(title) + 1
	helpLines := d.renderHelpLines(contentWidth, false)
	viewport := max(1, min(len(bodyLines), maxHeight-fixedHeight-footerRows(helpLines)))
	if len(bodyLines) > viewport {
		helpLines = d.renderHelpLines(contentWidth, true)
	}

	// Keep the last help line (which contains Esc) visible on short screens.
	maxHelp := max(1, maxHeight-fixedHeight-2)
	if len(helpLines) > maxHelp {
		helpLines = helpLines[len(helpLines)-maxHelp:]
	}
	viewport = max(1, min(len(bodyLines), maxHeight-fixedHeight-footerRows(helpLines)))

	return loginLayout{
		dialogWidth:  dialogWidth,
		contentWidth: contentWidth,
		viewport:     viewport,
		title:        title,
		bodyLines:    bodyLines,
		helpLines:    helpLines,
	}
}

func footerRows(helpLines []string) int {
	if len(helpLines) == 0 {
		return 0
	}
	return 1 + len(helpLines)
}

func (d *loginDialog) helpPairs(scrollable bool) []string {
	var pairs []string
	switch d.step {
	case loginStepStarting:
		pairs = []string{"Esc", "cancel"}
	case loginStepAuthorizing:
		pairs = []string{"o", "open", "c", "copy", "s", "save", "p", "plain"}
		if scrollable {
			pairs = append(pairs, "↑/↓", "scroll")
		}
		pairs = append(pairs, "Esc", "cancel")
	case loginStepSuccess, loginStepError:
		if scrollable {
			pairs = append(pairs, "↑/↓", "scroll")
		}
		pairs = append(pairs, "Enter/Esc", "close")
	}
	return pairs
}

func (d *loginDialog) renderHelpLines(width int, scrollable bool) []string {
	pairs := d.helpPairs(scrollable)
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

func (d *loginDialog) handlePlainCopyScrollKey(msg tea.KeyPressMsg) {
	_, urlLines, offset, visible := d.plainCopyLayout()
	maxOffset := max(0, len(urlLines)-visible)
	if maxOffset == 0 {
		d.plainOffset = 0
		return
	}
	switch {
	case key.Matches(msg, loginDialogKeys.Up):
		d.plainOffset = max(0, offset-1)
	case key.Matches(msg, loginDialogKeys.Down):
		d.plainOffset = min(maxOffset, offset+1)
	case key.Matches(msg, loginDialogKeys.PgUp):
		d.plainOffset = max(0, offset-visible)
	case key.Matches(msg, loginDialogKeys.PgDown):
		d.plainOffset = min(maxOffset, offset+visible)
	case key.Matches(msg, loginDialogKeys.Home):
		d.plainOffset = 0
	case key.Matches(msg, loginDialogKeys.End):
		d.plainOffset = maxOffset
	}
}

func (d *loginDialog) plainCopyWidth() int {
	if d.Width() > 0 {
		return d.Width()
	}
	return loginDialogMaxWidth
}

func (d *loginDialog) plainCopyLayout() (width int, urlLines []string, offset, visible int) {
	width = max(1, d.plainCopyWidth())
	urlLines = strings.Split(wrapHard(d.authURL, width), "\n")
	visible = len(urlLines)
	if screenH := d.Height(); screenH > 0 {
		visible = min(visible, max(1, screenH-1))
	}
	maxOffset := max(0, len(urlLines)-visible)
	offset = min(max(0, d.plainOffset), maxOffset)
	return width, urlLines, offset, visible
}

func (d *loginDialog) Position() (row, col int) {
	if d.FixedPosition() {
		_, _, _, visible := d.plainCopyLayout()
		height := visible + 1
		return max(0, (d.Height()-height)/2), 0
	}
	l := d.layout()
	return CenterPosition(d.Width(), d.Height(), l.dialogWidth, l.dialogHeight())
}

func (d *loginDialog) View() string {
	if d.FixedPosition() {
		return d.renderPlainCopy()
	}

	l := d.layout()
	d.scrollview.SetSize(l.contentWidth, l.viewport)
	d.scrollview.SetContent(l.bodyLines, len(l.bodyLines))

	row, col := CenterPosition(d.Width(), d.Height(), l.dialogWidth, l.dialogHeight())
	frameTop := styles.DialogStyle.GetBorderTopSize() + styles.DialogStyle.GetPaddingTop()
	frameLeft := styles.DialogStyle.GetBorderLeftSize() + styles.DialogStyle.GetPaddingLeft()
	d.scrollview.SetPosition(col+frameLeft, row+frameTop+lipgloss.Height(l.title)+1)

	parts := []string{
		l.title,
		RenderSeparator(l.contentWidth),
	}
	parts = append(parts, strings.Split(d.scrollview.View(), "\n")...)
	if len(l.helpLines) > 0 {
		parts = append(parts, "")
		parts = append(parts, l.helpLines...)
	}

	return styles.DialogStyle.Width(l.dialogWidth).Render(lipgloss.JoinVertical(lipgloss.Left, parts...))
}

func (d *loginDialog) renderPlainCopy() string {
	width, urlLines, offset, visible := d.plainCopyLayout()
	rows := make([]string, 0, visible+1)
	for _, seg := range urlLines[offset : offset+visible] {
		pad := strings.Repeat(" ", max(0, width-ansi.StringWidth(seg)))
		rows = append(rows,
			ansi.SetHyperlink(d.authURL, loginAuthURLHyperlinkID)+
				styles.InfoStyle.Render(seg)+
				ansi.ResetHyperlink()+
				styles.BaseStyle.Render(pad),
		)
	}
	rows = append(rows, d.renderPlainCopyHelpLine(width, offset, visible, len(urlLines)))
	return strings.Join(rows, "\n")
}

func (d *loginDialog) renderPlainCopyHelpLine(width, offset, visible, total int) string {
	var prefix string
	switch {
	case d.copyPending:
		prefix = styles.MutedStyle.Render("Copying…") + "  "
	case d.copyFailed:
		prefix = styles.WarningStyle.Render("Copy failed") + "  "
	case d.copiedNotice != "":
		prefix = styles.SuccessStyle.Render("Copied") + "  "
	case total > visible:
		prefix = styles.MutedStyle.Render(fmt.Sprintf("%d-%d/%d", offset+1, offset+visible, total)) + "  "
	default:
		prefix = styles.MutedStyle.Render("Select URL") + "  "
	}

	var keys []string
	if total > visible {
		keys = []string{"s", "save", "↑/↓", "", "p", "dialog", "Esc", "cancel"}
	} else {
		keys = []string{"s", "save", "p", "dialog", "Esc", "cancel", "o", "open", "c", "copy"}
	}
	parts := make([]string, 0, len(keys)/2)
	for i := 0; i < len(keys); i += 2 {
		part := styles.HighlightWhiteStyle.Render(keys[i])
		if keys[i+1] != "" {
			part += " " + styles.SecondaryStyle.Render(keys[i+1])
		}
		parts = append(parts, part)
	}
	line := ansi.Truncate(prefix+strings.Join(parts, " "), width, "…")
	pad := strings.Repeat(" ", max(0, width-ansi.StringWidth(line)))
	return line + styles.BaseStyle.Render(pad)
}

func (d *loginDialog) renderBody(width int) string {
	switch d.step {
	case loginStepStarting:
		return d.renderStartingBody(width)
	case loginStepAuthorizing:
		return d.renderAuthorizingBody(width)
	case loginStepSuccess:
		return d.renderSuccessBody(width)
	case loginStepError:
		return d.renderErrorBody(width)
	default:
		return ""
	}
}

func (d *loginDialog) spinnerGlyph() string {
	frames := animation.Chat.Frames()
	if len(frames) == 0 {
		return "⠋"
	}
	return frames[d.frame%len(frames)]
}

func (d *loginDialog) renderStartingBody(width int) string {
	return styles.InfoStyle.Width(width).Render(d.spinnerGlyph() + " Starting local sign-in callback…")
}

func (d *loginDialog) renderAuthorizingBody(width int) string {
	c := NewContent(width)
	if d.saveNotice != "" {
		c.AddContent(styles.InfoStyle.Width(width).Render(d.saveNotice))
	}
	c.AddContent(styles.InfoStyle.Width(width).Render(d.spinnerGlyph() + " Waiting for sign-in to complete…"))

	// Keep the shared-scope warning visible before authorization on short screens.

	switch {
	case d.wasSignedIn:
		c.AddContent(styles.WarningStyle.Width(width).Render(
			"Warning: replaces shared login for all tabs & processes (Esc cancels).",
		))
	case d.status.Corrupt || d.status.Unreadable:
		c.AddContent(styles.WarningStyle.Width(width).Render(
			"Warning: replaces unreadable shared login for all tabs & processes (Esc cancels).",
		))
	default:
		c.AddContent(styles.MutedStyle.Width(width).Render(
			"Shared login applies to all tabs & processes using this config dir.",
		))
	}

	c.AddContent(styles.MutedStyle.Width(width).Render("Authorization URL (not saved to history):")).
		AddContent(renderHyperlinkedURL(d.authURL, width)).
		AddSpace()

	switch {
	case d.browserFailed && d.browserNotice != "":
		c.AddContent(styles.WarningStyle.Width(width).Render(d.browserNotice))
	case d.browserNotice != "":
		c.AddContent(styles.DialogContentStyle.Width(width).Render(d.browserNotice))
	default:
		c.AddContent(styles.DialogContentStyle.Width(width).Render("Press o to open in your browser, c to copy, p for plain view, or s to save the complete URL."))
	}

	if d.copiedNotice != "" {
		style := styles.SuccessStyle
		switch {
		case d.copyFailed:
			style = styles.WarningStyle
		case d.copyPending:
			style = styles.MutedStyle
		}
		c.AddContent(style.Width(width).Render(d.copiedNotice))
	}

	if d.status.EnvOverrideActive {
		c.AddSpace().AddContent(styles.WarningStyle.Width(width).Render(
			"Note: An explicit token (CHATGPT_OAUTH_TOKEN or token_key) may take precedence over this stored login.",
		))
	}

	switch {
	case d.wasSignedIn && d.status.AccountLabel != "":
		c.AddSpace().AddContent(styles.MutedStyle.Width(width).Render(
			fmt.Sprintf("Currently signed in as %s. Other conversations using the same config directory switch on their next stored-login request unless you cancel with Esc.", sanitizeTerminalText(d.status.AccountLabel)),
		))
	case d.wasSignedIn:
		c.AddSpace().AddContent(styles.MutedStyle.Width(width).Render(
			"Other conversations using the same config directory switch on their next stored-login request unless you cancel with Esc.",
		))
	}

	if d.provider.CallbackNote != "" {
		c.AddSpace().AddContent(styles.MutedStyle.Width(width).Render(d.provider.CallbackNote))
	}
	return c.Build()
}

func (d *loginDialog) renderSuccessBody(width int) string {
	headline := "✓ Signed in."
	switch {
	case d.outcome.AccountLabel != "":
		headline = fmt.Sprintf("✓ Signed in as %s.", sanitizeTerminalText(d.outcome.AccountLabel))
	case d.provider.Name != "":
		headline = fmt.Sprintf("✓ Signed in to %s.", d.provider.Name)
	}

	c := NewContent(width).
		AddContent(styles.SuccessStyle.Width(width).Render(headline)).
		AddSpace()

	switch {
	case d.status.EnvOverrideActive:
		c.AddContent(styles.WarningStyle.Width(width).Render(
			"Credentials were saved locally. Note: An explicit token (CHATGPT_OAUTH_TOKEN or token_key) may take precedence over this stored login.",
		))
	case d.wasSignedIn:
		c.AddContent(styles.DialogContentStyle.Width(width).Render(
			"Stored credentials were replaced and take effect on the next request using the stored login (unless overridden by CHATGPT_OAUTH_TOKEN or a model's token_key).",
		))
	case d.provider.EffectNote != "":
		c.AddContent(styles.DialogContentStyle.Width(width).Render(d.provider.EffectNote))
	default:
		c.AddContent(styles.DialogContentStyle.Width(width).Render(
			"Credentials were saved locally and take effect on the next request using the stored login (unless overridden by CHATGPT_OAUTH_TOKEN or a model's token_key).",
		))
	}
	return c.Build()
}

func (d *loginDialog) renderErrorBody(width int) string {
	errText := "unknown error"
	if d.err != nil {
		errText = sanitizeTerminalText(d.err.Error())
	}

	c := NewContent(width).
		AddContent(styles.ErrorStyle.Width(width).Render("✗ Sign-in failed: " + errText)).
		AddSpace()

	if d.wasSignedIn {
		c.AddContent(styles.DialogContentStyle.Width(width).Render("Your existing stored credentials were not modified."))
	} else {
		c.AddContent(styles.DialogContentStyle.Width(width).Render("No credentials were saved."))
	}
	return c.Build()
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

func renderHyperlinkedURL(url string, width int) string {
	lines := strings.Split(wrapHard(url, width), "\n")
	for i, seg := range lines {
		lines[i] = ansi.SetHyperlink(url, loginAuthURLHyperlinkID) + styles.InfoStyle.Render(seg) + ansi.ResetHyperlink()
	}
	return strings.Join(lines, "\n")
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

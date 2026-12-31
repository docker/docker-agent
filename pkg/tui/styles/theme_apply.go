package styles

import (
	"sync/atomic"

	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/textinput"
	"charm.land/lipgloss/v2"
)

// currentTheme stores the currently applied theme for reference.
var currentTheme atomic.Pointer[Theme]

var spinnerPalette atomic.Pointer[[4]lipgloss.Style]

// CurrentSpinnerPalette returns the spinner label styles in descending brightness.
// The returned palette is read-only, and its identity changes on each theme application.
func CurrentSpinnerPalette() *[4]lipgloss.Style {
	return spinnerPalette.Load()
}

var themeGeneration atomic.Uint64

// ThemeGeneration identifies the palette used by cached renders.
func ThemeGeneration() uint64 { return themeGeneration.Load() }

// CurrentTheme returns the currently applied theme, or the default if none applied.
func CurrentTheme() *Theme {
	t := currentTheme.Load()
	if t == nil {
		return DefaultTheme()
	}
	return t
}

// ApplyTheme applies the given theme to all style variables.
// This updates all exported color and style variables in the styles package.
// After calling this, send ThemeChangedMsg to invalidate all TUI caches.
func ApplyTheme(theme *Theme) {
	if theme == nil {
		theme = DefaultTheme()
	}

	// Store current theme
	currentTheme.Store(theme)

	// Update color variables
	c := theme.Colors
	// Background colors
	Background = lipgloss.Color(c.Background)
	BackgroundAlt = lipgloss.Color(c.BackgroundAlt)
	// Text colors
	White = lipgloss.Color(c.SelectedFg)
	TextBright = lipgloss.Color(c.TextBright)
	TextPrimary = lipgloss.Color(c.TextPrimary)
	TextSecondary = lipgloss.Color(c.TextSecondary)
	TextMuted = lipgloss.Color(c.AccentMuted)
	TextMutedGray = lipgloss.Color(c.TextMuted)
	// Accent & brand colors
	Accent = lipgloss.Color(c.Accent)
	MobyBlue = lipgloss.Color(c.Brand)
	// Status colors
	Success = lipgloss.Color(c.Success)
	Error = lipgloss.Color(c.Error)
	Warning = lipgloss.Color(c.Warning)
	Info = lipgloss.Color(c.Info)
	Highlight = lipgloss.Color(c.Highlight)
	// Border colors
	BorderPrimary = lipgloss.Color(c.Accent)
	BorderSecondary = lipgloss.Color(c.BorderSecondary)
	BorderMuted = lipgloss.Color(c.BackgroundAlt)
	BorderWarning = lipgloss.Color(c.Warning)
	// Diff colors
	DiffAddBg = lipgloss.Color(c.DiffAddBg)
	DiffRemoveBg = lipgloss.Color(c.DiffRemoveBg)
	DiffAddFg = lipgloss.Color(c.Success)
	DiffRemoveFg = lipgloss.Color(c.Error)
	DiffAddEmphBg = deriveEmphasisBg(c.DiffAddBg)
	DiffRemoveEmphBg = deriveEmphasisBg(c.DiffRemoveBg)
	// UI element colors
	LineNumber = lipgloss.Color(c.LineNumber)
	Separator = lipgloss.Color(c.Separator)
	Selected = lipgloss.Color(c.Selected)
	SelectedFg = lipgloss.Color(c.TextPrimary)
	PlaceholderColor = lipgloss.Color(c.Placeholder)
	// Badge colors
	AgentBadgeBg = MobyBlue
	AgentBadgeFg = lipgloss.Color(bestForegroundHex(
		c.Brand,
		c.TextBright,
		c.Background,
		"#000000",
		"#ffffff",
	))
	BadgePurple = lipgloss.Color(c.BadgeAccent)
	BadgeCyan = lipgloss.Color(c.BadgeInfo)
	BadgeGreen = lipgloss.Color(c.BadgeSuccess)
	// Error colors
	ErrorStrong = lipgloss.Color(c.ErrorStrong)
	ErrorDark = lipgloss.Color(c.ErrorDark)
	// Other UI colors
	FadedGray = lipgloss.Color(c.TextFaint)
	TabBg = lipgloss.Color(c.TabBg)
	TabPrimaryFg = lipgloss.Color(c.TextMuted)
	TabAccentFg = lipgloss.Color(c.Highlight)
	EditorBg = raisedEditorColor(c)
	TabActiveBg = EditorBg
	TabActiveFg = lipgloss.Color(c.TabActiveFg)
	TabInactiveFg = lipgloss.Color(c.TabInactiveFg)
	TabBorder = lipgloss.Color(c.TabBorder)

	// Rebuild all derived styles
	rebuildStyles(c)

	// Rebuild cached agent color styles with new theme contrast values
	InvalidateAgentColorCache()

	// Clear style sequence cache (used by RenderComposite)
	clearStyleSeqCache()

	// Let dependent packages invalidate their own memoized rendering
	// (e.g. the markdown renderer's style cache).
	themeGeneration.Add(1)
	runThemeChangeHooks()
}

// rebuildStyles rebuilds all derived lipgloss.Style variables from the current color values.
func rebuildStyles(c ThemeColors) {
	// Base styles
	BaseStyle = NoStyle.Foreground(TextPrimary)
	AppStyle = BaseStyle.Padding(0, AppPadding, 0, AppPadding)

	// Text styles
	HighlightWhiteStyle = BaseStyle.Foreground(TextBright).Bold(true)
	MutedStyle = BaseStyle.Foreground(TextMutedGray)
	SecondaryStyle = BaseStyle.Foreground(TextSecondary)
	BoldStyle = BaseStyle.Bold(true)
	FadingStyle = NoStyle.Foreground(FadedGray)

	// Status styles
	SuccessStyle = BaseStyle.Foreground(Success)
	ErrorStyle = BaseStyle.Foreground(Error)
	WarningStyle = BaseStyle.Foreground(Warning)
	InfoStyle = BaseStyle.Foreground(Info)
	ActiveStyle = BaseStyle.Foreground(Success)
	ToBeDoneStyle = BaseStyle.Foreground(TextPrimary)
	InProgressStyle = BaseStyle.Foreground(Highlight)
	CompletedStyle = BaseStyle.Foreground(TextMutedGray)

	// Layout styles
	CenterStyle = BaseStyle.Align(lipgloss.Center, lipgloss.Center)

	// Border/message styles
	BaseMessageStyle = BaseStyle.
		Padding(1, 1).
		BorderLeft(true).
		BorderStyle(lipgloss.HiddenBorder()).
		BorderForeground(BorderPrimary)

	UserMessageStyle = BaseMessageStyle.
		BorderStyle(lipgloss.ThickBorder()).
		BorderForeground(BorderPrimary).
		Foreground(TextPrimary).
		Background(BackgroundAlt).
		Bold(true)

	StickyUserMessageStyle = BaseStyle.
		Foreground(TextSecondary).
		Background(BackgroundAlt).
		Italic(true)

	StickyUserMessageMarkerStyle = BaseStyle.
		Foreground(Accent).
		Background(BackgroundAlt).
		Bold(true)

	AssistantMessageStyle = BaseMessageStyle.Padding(0, 1)

	WelcomeMessageStyle = BaseMessageStyle.
		BorderStyle(lipgloss.DoubleBorder()).
		Bold(true)

	ErrorMessageStyle = BaseMessageStyle.
		BorderStyle(lipgloss.ThickBorder()).
		Foreground(Error)

	SelectedMessageStyle = AssistantMessageStyle.
		BorderStyle(lipgloss.NormalBorder()).
		BorderForeground(Success)

	SelectedUserMessageStyle = UserMessageStyle.
		BorderStyle(lipgloss.ThickBorder()).
		BorderForeground(Success)

	// Dialog styles
	DialogStyle = BaseStyle.
		Border(lipgloss.RoundedBorder()).
		BorderForeground(BorderSecondary).
		Foreground(TextPrimary).
		Padding(1, 2).
		Align(lipgloss.Left)

	DialogWarningStyle = BaseStyle.
		Border(lipgloss.RoundedBorder()).
		BorderForeground(BorderWarning).
		Foreground(TextPrimary).
		Padding(1, 2).
		Align(lipgloss.Left)

	DialogTitleStyle = BaseStyle.
		Bold(true).
		Foreground(TextSecondary).
		Align(lipgloss.Center)

	DialogTitleWarningStyle = BaseStyle.
		Bold(true).
		Foreground(Warning).
		Align(lipgloss.Center)

	DialogTitleInfoStyle = BaseStyle.
		Bold(true).
		Foreground(Info).
		Align(lipgloss.Center)

	DialogContentStyle = BaseStyle.Foreground(TextPrimary)

	DialogSeparatorStyle = BaseStyle.Foreground(BorderMuted)

	DialogQuestionStyle = BaseStyle.
		Bold(true).
		Foreground(TextPrimary).
		Align(lipgloss.Center)

	DialogOptionsStyle = BaseStyle.
		Foreground(TextMuted).
		Align(lipgloss.Center)

	DialogHelpStyle = BaseStyle.
		Foreground(TextMuted).
		Italic(true)

	TabTitleStyle = BaseStyle.Foreground(TabPrimaryFg)
	TabPrimaryStyle = BaseStyle.Foreground(TextPrimary)
	TabStyle = TabPrimaryStyle.Padding(1, 0)
	TabAccentStyle = BaseStyle.Foreground(TabAccentFg)

	// Command palette styles
	PaletteCategoryStyle = BaseStyle.
		Bold(true).
		Foreground(TextBright).
		MarginTop(1)

	PaletteUnselectedActionStyle = BaseStyle.
		Foreground(TextPrimary).
		Bold(true)

	PaletteSelectedActionStyle = PaletteUnselectedActionStyle.
		Background(MobyBlue).
		Foreground(White)

	PaletteUnselectedDescStyle = BaseStyle.Foreground(TextSecondary)

	PaletteSelectedDescStyle = PaletteUnselectedDescStyle.
		Background(MobyBlue).
		Foreground(White)

	// Badge styles
	BadgeAlloyStyle = BaseStyle.Foreground(BadgePurple)
	BadgeDefaultStyle = BaseStyle.Foreground(BadgeCyan)
	BadgeCurrentStyle = BaseStyle.Foreground(BadgeGreen)

	// Star styles
	StarredStyle = BaseStyle.Foreground(Success)
	UnstarredStyle = BaseStyle.Foreground(TextMuted)

	// Diff styles
	DiffAddStyle = BaseStyle.Background(DiffAddBg).Foreground(DiffAddFg)
	DiffRemoveStyle = BaseStyle.Background(DiffRemoveBg).Foreground(DiffRemoveFg)
	DiffUnchangedStyle = BaseStyle.Background(BackgroundAlt)
	DiffAddEmphStyle = BaseStyle.Background(DiffAddEmphBg).Foreground(DiffAddFg)
	DiffRemoveEmphStyle = BaseStyle.Background(DiffRemoveEmphBg).Foreground(DiffRemoveFg)
	DiffAddGutterStyle = BaseStyle.Foreground(LineNumber).Background(DiffAddBg)
	DiffRemoveGutterStyle = BaseStyle.Foreground(LineNumber).Background(DiffRemoveBg)
	DiffHunkHeaderStyle = BaseStyle.Foreground(LineNumber).Background(BackgroundAlt)

	// Syntax highlighting styles
	LineNumberStyle = BaseStyle.Foreground(LineNumber).Background(BackgroundAlt)
	SeparatorStyle = BaseStyle.Foreground(Separator).Background(BackgroundAlt)

	// Tool call styles
	ToolMessageStyle = BaseStyle.Foreground(TextMutedGray)
	ToolErrorMessageStyle = BaseStyle.Foreground(ErrorStrong)
	ToolName = ToolMessageStyle.Foreground(TextMutedGray).Padding(0, 1)
	ToolNameError = ToolName.
		Foreground(ErrorStrong).
		Background(ErrorDark)
	ToolNameDim = ToolMessageStyle.Foreground(TextMutedGray).Italic(true)
	ToolDescription = ToolMessageStyle.Foreground(TextPrimary)
	ToolCompletedIcon = BaseStyle.MarginLeft(2).Foreground(TextMutedGray)
	ToolErrorIcon = ToolCompletedIcon.Background(ErrorStrong)
	ToolPendingIcon = ToolCompletedIcon.Background(Warning)
	ToolCallArgs = ToolMessageStyle.Padding(0, 0, 0, 2)
	ToolCallResult = ToolMessageStyle.Padding(0, 0, 0, 2)

	// Input styles
	InputStyle = textarea.Styles{
		Focused: textarea.StyleState{
			Base:        BaseStyle,
			Placeholder: BaseStyle.Foreground(PlaceholderColor),
		},
		Blurred: textarea.StyleState{
			Base:        BaseStyle,
			Placeholder: BaseStyle.Foreground(PlaceholderColor),
		},
		Cursor: textarea.CursorStyle{
			Color: Accent,
		},
	}

	DialogInputStyle = textinput.Styles{
		Focused: textinput.StyleState{
			Text:        BaseStyle,
			Placeholder: BaseStyle.Foreground(PlaceholderColor),
		},
		Blurred: textinput.StyleState{
			Text:        BaseStyle,
			Placeholder: BaseStyle.Foreground(PlaceholderColor),
		},
		Cursor: textinput.CursorStyle{
			Color: Accent,
		},
	}

	EditorStyle = BaseStyle.Margin(0, EditorHMargin).Padding(1, AppPadding).Background(EditorBg)
	SuggestionGhostStyle = BaseStyle.Foreground(EnsureContrast(lipgloss.Color(c.SuggestionGhost), EditorBg)).Background(EditorBg)
	SuggestionCursorStyle = BaseStyle.Background(Accent).Foreground(lipgloss.Color(c.SuggestionGhost))

	// Attachment styles
	AttachmentBannerStyle = BaseStyle.Foreground(TextSecondary)
	AttachmentBadgeStyle = BaseStyle.Foreground(Info).Bold(true)
	AttachmentSizeStyle = BaseStyle.Foreground(TextMuted).Italic(true)
	AttachmentIconStyle = BaseStyle.Foreground(Info)

	// Scrollbar styles
	TrackStyle = lipgloss.NewStyle().Foreground(BorderSecondary)
	ThumbStyle = lipgloss.NewStyle().Foreground(Info).Background(BackgroundAlt)
	ThumbActiveStyle = lipgloss.NewStyle().Foreground(TextBright).Background(BackgroundAlt)

	// Resize handle styles
	ResizeHandleStyle = BaseStyle.Foreground(BorderSecondary)
	ResizeHandleHoverStyle = BaseStyle.Foreground(Info).Bold(true)
	ResizeHandleActiveStyle = BaseStyle.Foreground(TextBright).Bold(true)

	// Notification styles
	NotificationStyle = BaseStyle.
		Border(lipgloss.RoundedBorder()).
		BorderForeground(Success).
		Padding(0, 3, 0, 1)

	NotificationInfoStyle = BaseStyle.
		Border(lipgloss.RoundedBorder()).
		BorderForeground(Info).
		Padding(0, 3, 0, 1)

	NotificationWarningStyle = BaseStyle.
		Border(lipgloss.RoundedBorder()).
		BorderForeground(Warning).
		Padding(0, 3, 0, 1)

	NotificationErrorStyle = BaseStyle.
		Border(lipgloss.RoundedBorder()).
		BorderForeground(Error).
		Padding(0, 3, 0, 1)

	// Completion styles
	CompletionBoxStyle = BaseStyle.
		Border(lipgloss.RoundedBorder()).
		BorderForeground(BorderSecondary).
		Padding(0, 1)

	CompletionNormalStyle = BaseStyle.Foreground(TextPrimary).Bold(true)
	CompletionSelectedStyle = CompletionNormalStyle.Foreground(White).Background(MobyBlue)
	CompletionDescStyle = BaseStyle.Foreground(TextSecondary)
	CompletionSelectedDescStyle = CompletionDescStyle.Foreground(White).Background(MobyBlue)
	CompletionNoResultsStyle = BaseStyle.Foreground(TextMuted).Italic(true).Align(lipgloss.Center)
	CompletionDisabledStyle = BaseStyle.Foreground(TextMuted).Italic(true)
	CompletionDisabledSelectedStyle = CompletionDisabledStyle.Underline(true)
	CompletionDisabledDescStyle = CompletionDisabledStyle

	// Agent badge styles
	AgentBadgeStyle = BaseStyle.
		Foreground(AgentBadgeFg).
		Background(AgentBadgeBg).
		Padding(0, 1)

	ThinkingBadgeStyle = BaseStyle.
		Foreground(TextMuted).
		Bold(true).
		Italic(true)

	// Selection styles
	SelectionStyle = BaseStyle.Background(Selected).Foreground(SelectedFg)

	// Spinner styles
	SpinnerDotsAccentStyle = BaseStyle.Foreground(Accent)
	SpinnerDotsHighlightStyle = BaseStyle.Foreground(TabAccentFg)
	SpinnerTextBrightestStyle = BaseStyle.Foreground(lipgloss.Color(c.SpinnerBrightest))
	SpinnerTextBrightStyle = BaseStyle.Foreground(lipgloss.Color(c.SpinnerBright))
	SpinnerTextDimStyle = BaseStyle.Foreground(lipgloss.Color(c.SpinnerDim))
	SpinnerTextDimmestStyle = BaseStyle.Foreground(Accent)
	spinnerPalette.Store(&[4]lipgloss.Style{
		SpinnerTextBrightestStyle,
		SpinnerTextBrightStyle,
		SpinnerTextDimStyle,
		SpinnerTextDimmestStyle,
	})
}

// init applies the default theme at package initialization time.
// This ensures color variables are set before any code uses them,
// including tests that don't explicitly call ApplyTheme().
//
//nolint:gochecknoinits // Intentional: color vars must be initialized before use
func init() {
	ApplyTheme(DefaultTheme())
}

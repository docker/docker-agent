package styles

import (
	"fmt"
	"image/color"
	"strings"
	"time"

	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/textinput"
	"charm.land/glamour/v2/ansi"
	"charm.land/lipgloss/v2"
	"github.com/alecthomas/chroma/v2"

	"github.com/docker/docker-agent/pkg/compaction"
)

const (
	defaultListIndent = 2
	defaultMargin     = 2
)

// Color variables - initialized by ApplyTheme() before TUI starts.
// These are set from the theme's YAML values (see themes/default.yaml for defaults).
var (
	// Background colors
	Background    color.Color
	BackgroundAlt color.Color

	// Primary accent colors

	White    color.Color
	MobyBlue color.Color
	Accent   color.Color

	// Status colors

	Success   color.Color
	Error     color.Color
	Warning   color.Color
	Info      color.Color
	Highlight color.Color

	// Text hierarchy

	TextBright    color.Color
	TextPrimary   color.Color
	TextSecondary color.Color
	TextMuted     color.Color
	TextMutedGray color.Color

	// Border colors

	BorderPrimary   color.Color
	BorderSecondary color.Color
	BorderMuted     color.Color
	BorderWarning   color.Color

	// Diff colors

	DiffAddBg        color.Color
	DiffRemoveBg     color.Color
	DiffAddFg        color.Color
	DiffRemoveFg     color.Color
	DiffAddEmphBg    color.Color
	DiffRemoveEmphBg color.Color

	// UI element colors

	LineNumber color.Color
	Separator  color.Color

	// Interactive element colors

	Selected         color.Color
	SelectedFg       color.Color
	PlaceholderColor color.Color

	// Badge colors

	AgentBadgeFg color.Color
	AgentBadgeBg color.Color
	BadgePurple  color.Color
	BadgeCyan    color.Color
	BadgeGreen   color.Color

	// Error colors (extended)

	ErrorStrong color.Color
	ErrorDark   color.Color

	// Additional muted colors

	FadedGray color.Color

	// Tabs

	EditorBg      color.Color
	TabBg         color.Color
	TabPrimaryFg  color.Color
	TabAccentFg   color.Color
	TabActiveBg   color.Color
	TabActiveFg   color.Color
	TabInactiveFg color.Color
	TabBorder     color.Color
)

// Base Styles
const (
	EditorHMargin = 2
	AppPadding    = 1 // Symmetric left/right padding used by AppStyle and EditorStyle

	// DoubleClickThreshold is the maximum time between clicks to register as a double-click
	DoubleClickThreshold = 400 * time.Millisecond

	// ThinkingGlyph marks thinking/reasoning state in the TUI (reasoning-block
	// badge, sidebar thinking labels, Shift+Tab toast). U+273B is single-width
	// with no emoji-presentation variant, so it is safe for column alignment.
	ThinkingGlyph = "✻"

	// TokenGlyph marks token-budget figures (Token Usage tab, token-based
	// thinking badges). U+25C9 is single-width and non-emoji.
	TokenGlyph = "◉"

	// GaugeFilled and GaugeEmpty are the filled/empty cells of the compact
	// effort gauge shown in sidebar roster rows. U+25B0/U+25B1 are single-width
	// and non-emoji, so a fixed-width gauge keeps the badge column aligned.
	GaugeFilled = "▰"
	GaugeEmpty  = "▱"
)

// ContextPercent formats a context reading, preserving over-limit percentages.
func ContextPercent(used, limit int64) string {
	if limit <= 0 {
		return ""
	}
	return fmt.Sprintf("%.0f%%", (float64(used)/float64(limit))*100)
}

// ContextGaugeLevel classifies context-window fill relative to the agent's
// auto-compaction threshold, so context gauges can escalate their color
// (normal → warning → critical) before compaction kicks in.
type ContextGaugeLevel int

const (
	ContextGaugeNormal ContextGaugeLevel = iota
	ContextGaugeWarning
	ContextGaugeCritical
)

// The gauge escalates at fixed fractions of the compaction threshold rather
// than absolute percentages, so the visual runway stays proportional when a
// custom compaction_threshold is configured.
const (
	contextGaugeWarningRatio  = 0.75
	contextGaugeCriticalRatio = 0.95
)

// ContextGaugeLevelFor returns the warning level for a context window filled
// to the given fraction, measured against the agent's compaction threshold.
// Thresholds outside (0, 1] fall back to [compaction.DefaultThreshold],
// mirroring compaction.ShouldCompact.
func ContextGaugeLevelFor(fill, threshold float64) ContextGaugeLevel {
	if !(threshold > 0 && threshold <= 1) {
		threshold = compaction.DefaultThreshold
	}
	switch {
	case fill >= threshold*contextGaugeCriticalRatio:
		return ContextGaugeCritical
	case fill >= threshold*contextGaugeWarningRatio:
		return ContextGaugeWarning
	default:
		return ContextGaugeNormal
	}
}

// Theme-dependent styles are initialized by ApplyTheme.
var (
	NoStyle   = lipgloss.NewStyle()
	BaseStyle lipgloss.Style
	AppStyle  lipgloss.Style
)

// Text Styles
var (
	// HighlightWhiteStyle emphasizes text drawn on the app background (key
	// hints, selected values). It uses TextBright, not White: White is the
	// selection foreground and would be unreadable on light themes.
	HighlightWhiteStyle lipgloss.Style
	MutedStyle          lipgloss.Style
	SecondaryStyle      lipgloss.Style
	BoldStyle           lipgloss.Style
	FadingStyle         lipgloss.Style // Very dim for fade-out animations.
)

// Status Styles
var (
	SuccessStyle    lipgloss.Style
	ErrorStyle      lipgloss.Style
	WarningStyle    lipgloss.Style
	InfoStyle       lipgloss.Style
	ActiveStyle     lipgloss.Style
	ToBeDoneStyle   lipgloss.Style
	InProgressStyle lipgloss.Style
	CompletedStyle  lipgloss.Style
)

// Layout Styles
var (
	CenterStyle lipgloss.Style
)

// Border Styles
var (
	BaseMessageStyle         lipgloss.Style
	UserMessageStyle         lipgloss.Style
	AssistantMessageStyle    lipgloss.Style
	WelcomeMessageStyle      lipgloss.Style
	ErrorMessageStyle        lipgloss.Style
	SelectedMessageStyle     lipgloss.Style
	SelectedUserMessageStyle lipgloss.Style

	// StickyUserMessageStyle styles the floating header that pins the current
	// turn's user message while it is scrolled out of view.
	StickyUserMessageStyle lipgloss.Style
	// StickyUserMessageMarkerStyle styles the leading marker of that header.
	StickyUserMessageMarkerStyle lipgloss.Style
)

// Dialog Styles
var (
	DialogStyle             lipgloss.Style
	DialogWarningStyle      lipgloss.Style
	DialogTitleStyle        lipgloss.Style
	DialogTitleWarningStyle lipgloss.Style
	DialogTitleInfoStyle    lipgloss.Style
	DialogContentStyle      lipgloss.Style
	DialogSeparatorStyle    lipgloss.Style
	DialogQuestionStyle     lipgloss.Style
	DialogOptionsStyle      lipgloss.Style
	DialogHelpStyle         lipgloss.Style
	TabTitleStyle           lipgloss.Style
	TabPrimaryStyle         lipgloss.Style
	TabStyle                lipgloss.Style
	TabAccentStyle          lipgloss.Style
)

// Command Palette Styles - rebuilt by ApplyTheme()
var (
	PaletteCategoryStyle         lipgloss.Style
	PaletteUnselectedActionStyle lipgloss.Style
	PaletteSelectedActionStyle   lipgloss.Style
	PaletteUnselectedDescStyle   lipgloss.Style
	PaletteSelectedDescStyle     lipgloss.Style

	// Badge styles for model picker - use color vars set by ApplyTheme()

	BadgeAlloyStyle   lipgloss.Style
	BadgeDefaultStyle lipgloss.Style
	BadgeCurrentStyle lipgloss.Style
)

// Star Styles for session browser and sidebar
var (
	StarredStyle   lipgloss.Style
	UnstarredStyle lipgloss.Style
)

// StarIndicator returns the styled star indicator for a given starred status
func StarIndicator(starred bool) string {
	if starred {
		return StarredStyle.Render("★") + " "
	}
	return UnstarredStyle.Render("☆") + " "
}

// Diff Styles (matching glamour markdown theme)
var (
	DiffAddStyle       lipgloss.Style
	DiffRemoveStyle    lipgloss.Style
	DiffUnchangedStyle lipgloss.Style

	// DiffAddEmphStyle and DiffRemoveEmphStyle highlight the specific tokens
	// that changed within a modified line. They share the foreground of the
	// surrounding diff line but use a stronger background so the changed
	// words are unmistakable.
	DiffAddEmphStyle      lipgloss.Style
	DiffRemoveEmphStyle   lipgloss.Style
	DiffAddGutterStyle    lipgloss.Style
	DiffRemoveGutterStyle lipgloss.Style
	DiffHunkHeaderStyle   lipgloss.Style
)

// Syntax highlighting UI element styles
var (
	LineNumberStyle lipgloss.Style
	SeparatorStyle  lipgloss.Style
)

// Tool Call Styles
var (
	ToolMessageStyle      lipgloss.Style
	ToolErrorMessageStyle lipgloss.Style
	ToolName              lipgloss.Style
	ToolNameError         lipgloss.Style
	ToolNameDim           lipgloss.Style
	ToolDescription       lipgloss.Style
	ToolCompletedIcon     lipgloss.Style
	ToolErrorIcon         lipgloss.Style
	ToolPendingIcon       lipgloss.Style
	ToolCallArgs          lipgloss.Style
	ToolCallResult        lipgloss.Style
)

// Input Styles
var (
	InputStyle textarea.Styles

	// DialogInputStyle is the style for textinput fields in dialogs,
	// matching the main editor's look (cursor color, text color).
	DialogInputStyle textinput.Styles
	EditorStyle      lipgloss.Style
	// SuggestionGhostStyle renders inline auto-complete hints in a muted tone.
	// Use a distinct grey so suggestion text is visually separate from the user's input.
	SuggestionGhostStyle lipgloss.Style
	// SuggestionCursorStyle renders the first character of a suggestion inside the cursor.
	// Uses the same blue accent background as the normal cursor, with ghost-colored foreground text.
	SuggestionCursorStyle lipgloss.Style

	// Attachment banner styles - polished look with subtle border

	AttachmentBannerStyle lipgloss.Style
	AttachmentBadgeStyle  lipgloss.Style
	AttachmentSizeStyle   lipgloss.Style
	AttachmentIconStyle   lipgloss.Style
)

// Scrollbar
var (
	TrackStyle       lipgloss.Style
	ThumbStyle       lipgloss.Style
	ThumbActiveStyle lipgloss.Style
)

// Resize Handle Style
var (
	ResizeHandleStyle       lipgloss.Style
	ResizeHandleHoverStyle  lipgloss.Style
	ResizeHandleActiveStyle lipgloss.Style
)

// Notification Styles
var (
	NotificationStyle        lipgloss.Style
	NotificationInfoStyle    lipgloss.Style
	NotificationWarningStyle lipgloss.Style
	NotificationErrorStyle   lipgloss.Style
)

// Completion Styles
var (
	CompletionBoxStyle          lipgloss.Style
	CompletionNormalStyle       lipgloss.Style
	CompletionSelectedStyle     lipgloss.Style
	CompletionDescStyle         lipgloss.Style
	CompletionSelectedDescStyle lipgloss.Style
	CompletionNoResultsStyle    lipgloss.Style

	// CompletionDisabledStyle renders a completion item that is shown for
	// context but cannot be submitted (e.g. a non-restartable toolset for
	// /toolset-restart): dim and unbolded so it reads as inert next to the
	// selectable entries.
	CompletionDisabledStyle lipgloss.Style

	// CompletionDisabledSelectedStyle is CompletionDisabledStyle with the
	// cursor position still visible (underline) but without the selected
	// blue background, so the cursor can rest on a disabled row without it
	// looking submittable.
	CompletionDisabledSelectedStyle lipgloss.Style
	CompletionDisabledDescStyle     lipgloss.Style
)

// Agent and transfer badge styles
var (
	AgentBadgeStyle    lipgloss.Style
	ThinkingBadgeStyle lipgloss.Style
)

// Deprecated styles (kept for backward compatibility)
var (
	ChatStyle = NoStyle.Foreground(TextPrimary)
)

// Selection Styles
var (
	SelectionStyle lipgloss.Style
)

// Spinner Styles - rebuilt by ApplyTheme() with actual spinner colors from theme
var (
	SpinnerDotsAccentStyle    lipgloss.Style
	SpinnerDotsHighlightStyle lipgloss.Style
	SpinnerTextBrightestStyle lipgloss.Style
	SpinnerTextBrightStyle    lipgloss.Style
	SpinnerTextDimStyle       lipgloss.Style
	SpinnerTextDimmestStyle   lipgloss.Style
)

func toChroma(style ansi.StylePrimitive) string {
	var s []string

	if style.Color != nil {
		s = append(s, *style.Color)
	}
	if style.BackgroundColor != nil {
		s = append(s, "bg:"+*style.BackgroundColor)
	}
	if style.Italic != nil && *style.Italic {
		s = append(s, "italic")
	}
	if style.Bold != nil && *style.Bold {
		s = append(s, "bold")
	}
	if style.Underline != nil && *style.Underline {
		s = append(s, "underline")
	}

	return strings.Join(s, " ")
}

func getChromaTheme() chroma.StyleEntries {
	md := MarkdownStyle().CodeBlock
	return chroma.StyleEntries{
		chroma.Text:                toChroma(md.Chroma.Text),
		chroma.Error:               toChroma(md.Chroma.Error),
		chroma.Comment:             toChroma(md.Chroma.Comment),
		chroma.CommentPreproc:      toChroma(md.Chroma.CommentPreproc),
		chroma.Keyword:             toChroma(md.Chroma.Keyword),
		chroma.KeywordReserved:     toChroma(md.Chroma.KeywordReserved),
		chroma.KeywordNamespace:    toChroma(md.Chroma.KeywordNamespace),
		chroma.KeywordType:         toChroma(md.Chroma.KeywordType),
		chroma.Operator:            toChroma(md.Chroma.Operator),
		chroma.Punctuation:         toChroma(md.Chroma.Punctuation),
		chroma.Name:                toChroma(md.Chroma.Name),
		chroma.NameBuiltin:         toChroma(md.Chroma.NameBuiltin),
		chroma.NameTag:             toChroma(md.Chroma.NameTag),
		chroma.NameAttribute:       toChroma(md.Chroma.NameAttribute),
		chroma.NameClass:           toChroma(md.Chroma.NameClass),
		chroma.NameDecorator:       toChroma(md.Chroma.NameDecorator),
		chroma.NameFunction:        toChroma(md.Chroma.NameFunction),
		chroma.LiteralNumber:       toChroma(md.Chroma.LiteralNumber),
		chroma.LiteralString:       toChroma(md.Chroma.LiteralString),
		chroma.LiteralStringEscape: toChroma(md.Chroma.LiteralStringEscape),
		chroma.GenericDeleted:      toChroma(md.Chroma.GenericDeleted),
		chroma.GenericEmph:         toChroma(md.Chroma.GenericEmph),
		chroma.GenericInserted:     toChroma(md.Chroma.GenericInserted),
		chroma.GenericStrong:       toChroma(md.Chroma.GenericStrong),
		chroma.GenericSubheading:   toChroma(md.Chroma.GenericSubheading),
		chroma.Background:          toChroma(md.Chroma.Background),
	}
}

func ChromaStyle() *chroma.Style {
	style, err := chroma.NewStyle("cagent", getChromaTheme())
	if err != nil {
		panic(err)
	}
	return style
}

// MarkdownStyle returns the markdown style configuration, deriving colors from the current theme.
func MarkdownStyle() ansi.StyleConfig {
	theme := CurrentTheme()
	md := theme.Markdown
	ch := theme.Chroma
	colors := theme.Colors

	// Use theme markdown colors with fallbacks to theme.Colors
	headingColor := md.Heading
	if headingColor == "" {
		headingColor = colors.Accent
	}
	linkColor := md.Link
	if linkColor == "" {
		linkColor = colors.Accent
	}
	strongColor := md.Strong
	if strongColor == "" {
		strongColor = colors.TextPrimary
	}
	codeColor := md.Code
	if codeColor == "" {
		codeColor = colors.TextPrimary
	}
	codeBgColor := md.CodeBg
	if codeBgColor == "" {
		codeBgColor = colors.BackgroundAlt
	}
	blockquoteColor := md.Blockquote
	if blockquoteColor == "" {
		blockquoteColor = colors.TextSecondary
	}
	listColor := md.List
	if listColor == "" {
		listColor = colors.TextPrimary
	}
	hrColor := md.HR
	if hrColor == "" {
		hrColor = colors.BorderSecondary
	}
	// Use text primary for document text
	textColor := colors.TextPrimary
	textSecondary := colors.TextSecondary

	// Chroma colors with fallbacks from default theme
	defaults := DefaultTheme().Chroma
	chromaComment := ch.Comment
	if chromaComment == "" {
		chromaComment = defaults.Comment
	}
	chromaCommentPreproc := ch.CommentPreproc
	if chromaCommentPreproc == "" {
		chromaCommentPreproc = defaults.CommentPreproc
	}
	chromaKeyword := ch.Keyword
	if chromaKeyword == "" {
		chromaKeyword = defaults.Keyword
	}
	chromaKeywordReserved := ch.KeywordReserved
	if chromaKeywordReserved == "" {
		chromaKeywordReserved = defaults.KeywordReserved
	}
	chromaKeywordNamespace := ch.KeywordNamespace
	if chromaKeywordNamespace == "" {
		chromaKeywordNamespace = defaults.KeywordNamespace
	}
	chromaKeywordType := ch.KeywordType
	if chromaKeywordType == "" {
		chromaKeywordType = defaults.KeywordType
	}
	chromaOperator := ch.Operator
	if chromaOperator == "" {
		chromaOperator = defaults.Operator
	}
	chromaPunctuation := ch.Punctuation
	if chromaPunctuation == "" {
		chromaPunctuation = defaults.Punctuation
	}
	chromaNameBuiltin := ch.NameBuiltin
	if chromaNameBuiltin == "" {
		chromaNameBuiltin = defaults.NameBuiltin
	}
	chromaNameTag := ch.NameTag
	if chromaNameTag == "" {
		chromaNameTag = defaults.NameTag
	}
	chromaNameAttribute := ch.NameAttribute
	if chromaNameAttribute == "" {
		chromaNameAttribute = defaults.NameAttribute
	}
	chromaNameDecorator := ch.NameDecorator
	if chromaNameDecorator == "" {
		chromaNameDecorator = defaults.NameDecorator
	}
	chromaLiteralNumber := ch.LiteralNumber
	if chromaLiteralNumber == "" {
		chromaLiteralNumber = defaults.LiteralNumber
	}
	chromaLiteralString := ch.LiteralString
	if chromaLiteralString == "" {
		chromaLiteralString = defaults.LiteralString
	}
	chromaLiteralStringEscape := ch.LiteralStringEscape
	if chromaLiteralStringEscape == "" {
		chromaLiteralStringEscape = defaults.LiteralStringEscape
	}
	chromaGenericDeleted := ch.GenericDeleted
	if chromaGenericDeleted == "" {
		chromaGenericDeleted = defaults.GenericDeleted
	}
	chromaGenericSubheading := ch.GenericSubheading
	if chromaGenericSubheading == "" {
		chromaGenericSubheading = defaults.GenericSubheading
	}
	chromaBackground := ch.Background
	if chromaBackground == "" {
		chromaBackground = colors.BackgroundAlt
	}
	chromaErrorFg := ch.ErrorFg
	if chromaErrorFg == "" {
		chromaErrorFg = defaults.ErrorFg
	}
	chromaErrorBg := ch.ErrorBg
	if chromaErrorBg == "" {
		chromaErrorBg = defaults.ErrorBg
	}
	chromaSuccess := ch.Success
	if chromaSuccess == "" {
		chromaSuccess = colors.Success
	}

	customDarkStyle := ansi.StyleConfig{
		Document: ansi.StyleBlock{
			StylePrimitive: ansi.StylePrimitive{
				BlockPrefix: "",
				BlockSuffix: "",
				Color:       &textColor,
			},
			Margin: new(uint(0)),
		},
		BlockQuote: ansi.StyleBlock{
			StylePrimitive: ansi.StylePrimitive{
				Color: &blockquoteColor,
			},
			Indent:      new(uint(1)),
			IndentToken: nil,
		},
		List: ansi.StyleList{
			LevelIndent: defaultListIndent,
		},
		Heading: ansi.StyleBlock{
			StylePrimitive: ansi.StylePrimitive{
				BlockSuffix: "\n",
				Color:       &headingColor,
				Bold:        new(true),
			},
		},
		H1: ansi.StyleBlock{
			StylePrimitive: ansi.StylePrimitive{
				Prefix: "## ",
				Color:  &headingColor,
				Bold:   new(true),
			},
		},
		H2: ansi.StyleBlock{
			StylePrimitive: ansi.StylePrimitive{
				Prefix: "## ",
				Color:  &headingColor,
			},
		},
		H3: ansi.StyleBlock{
			StylePrimitive: ansi.StylePrimitive{
				Prefix: "### ",
				Color:  &headingColor,
			},
		},
		H4: ansi.StyleBlock{
			StylePrimitive: ansi.StylePrimitive{
				Prefix: "#### ",
				Color:  &headingColor,
			},
		},
		H5: ansi.StyleBlock{
			StylePrimitive: ansi.StylePrimitive{
				Prefix: "##### ",
				Color:  &headingColor,
			},
		},
		H6: ansi.StyleBlock{
			StylePrimitive: ansi.StylePrimitive{
				Prefix: "###### ",
				Color:  &headingColor,
			},
		},
		Strikethrough: ansi.StylePrimitive{
			CrossedOut: new(true),
		},
		Emph: ansi.StylePrimitive{
			Italic: new(true),
		},
		Strong: ansi.StylePrimitive{
			Color: &strongColor,
			Bold:  new(true),
		},
		HorizontalRule: ansi.StylePrimitive{
			Color:  &hrColor,
			Format: "\n--------\n",
		},
		Item: ansi.StylePrimitive{
			BlockPrefix: "• ",
		},
		Enumeration: ansi.StylePrimitive{
			BlockPrefix: ". ",
		},
		Task: ansi.StyleTask{
			StylePrimitive: ansi.StylePrimitive{},
			Ticked:         "[✓] ",
			Unticked:       "[ ] ",
		},
		Link: ansi.StylePrimitive{
			Color:     &linkColor,
			Underline: new(true),
		},
		LinkText: ansi.StylePrimitive{
			Color: &linkColor,
			Bold:  new(true),
		},
		Image: ansi.StylePrimitive{
			Color:     &linkColor,
			Underline: new(true),
		},
		ImageText: ansi.StylePrimitive{
			Color:  &textSecondary,
			Format: "Image: {{.text}} →",
		},
		Code: ansi.StyleBlock{
			StylePrimitive: ansi.StylePrimitive{
				Prefix:          " ",
				Suffix:          " ",
				Color:           &codeColor,
				BackgroundColor: &codeBgColor,
			},
		},
		CodeBlock: ansi.StyleCodeBlock{
			StyleBlock: ansi.StyleBlock{
				StylePrimitive: ansi.StylePrimitive{
					Color: &textSecondary,
				},
				Margin: new(uint(defaultMargin)),
			},
			Theme: "monokai",
			Chroma: &ansi.Chroma{
				Text: ansi.StylePrimitive{
					Color: &textColor,
				},
				Error: ansi.StylePrimitive{
					Color:           &chromaErrorFg,
					BackgroundColor: &chromaErrorBg,
				},
				Comment: ansi.StylePrimitive{
					Color: &chromaComment,
				},
				CommentPreproc: ansi.StylePrimitive{
					Color: &chromaCommentPreproc,
				},
				Keyword: ansi.StylePrimitive{
					Color: &chromaKeyword,
				},
				KeywordReserved: ansi.StylePrimitive{
					Color: &chromaKeywordReserved,
				},
				KeywordNamespace: ansi.StylePrimitive{
					Color: &chromaKeywordNamespace,
				},
				KeywordType: ansi.StylePrimitive{
					Color: &chromaKeywordType,
				},
				Operator: ansi.StylePrimitive{
					Color: &chromaOperator,
				},
				Punctuation: ansi.StylePrimitive{
					Color: &chromaPunctuation,
				},
				Name: ansi.StylePrimitive{
					Color: &textColor,
				},
				NameBuiltin: ansi.StylePrimitive{
					Color: &chromaNameBuiltin,
				},
				NameTag: ansi.StylePrimitive{
					Color: &chromaNameTag,
				},
				NameAttribute: ansi.StylePrimitive{
					Color: &chromaNameAttribute,
				},
				NameClass: ansi.StylePrimitive{
					Color:     &chromaErrorFg,
					Underline: new(true),
					Bold:      new(true),
				},
				NameDecorator: ansi.StylePrimitive{
					Color: &chromaNameDecorator,
				},
				NameFunction: ansi.StylePrimitive{
					Color: &chromaSuccess,
				},
				LiteralNumber: ansi.StylePrimitive{
					Color: &chromaLiteralNumber,
				},
				LiteralString: ansi.StylePrimitive{
					Color: &chromaLiteralString,
				},
				LiteralStringEscape: ansi.StylePrimitive{
					Color: &chromaLiteralStringEscape,
				},
				GenericDeleted: ansi.StylePrimitive{
					Color: &chromaGenericDeleted,
				},
				GenericEmph: ansi.StylePrimitive{
					Italic: new(true),
				},
				GenericInserted: ansi.StylePrimitive{
					Color: &chromaSuccess,
				},
				GenericStrong: ansi.StylePrimitive{
					Bold: new(true),
				},
				GenericSubheading: ansi.StylePrimitive{
					Color: &chromaGenericSubheading,
				},
				Background: ansi.StylePrimitive{
					BackgroundColor: &chromaBackground,
				},
			},
		},
		Table: ansi.StyleTable{
			StyleBlock: ansi.StyleBlock{
				StylePrimitive: ansi.StylePrimitive{},
			},
		},
		DefinitionDescription: ansi.StylePrimitive{
			BlockPrefix: "\n🠶 ",
		},
	}

	customDarkStyle.List.Color = &listColor
	customDarkStyle.CodeBlock.BackgroundColor = &codeBgColor

	return customDarkStyle
}

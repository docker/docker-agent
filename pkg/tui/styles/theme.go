package styles

import (
	"embed"
	"fmt"
	"sync"

	"github.com/goccy/go-yaml"
)

//go:embed themes/*.yaml
var builtinThemes embed.FS

// DefaultThemeRef is the reference for the built-in default theme.
const DefaultThemeRef = "default"

// UserThemePrefix is used to distinguish user themes from built-in themes
// when they have the same base name. A ref like "user:nord" refers to the
// user's custom nord theme, while "nord" refers to the built-in.
const UserThemePrefix = "user:"

// Theme represents a complete color theme for the TUI.
// All fields are optional; unset fields use the built-in defaults.
type Theme struct {
	Version  int           `yaml:"version,omitempty"`
	Name     string        `yaml:"name,omitempty"`
	Ref      string        `yaml:"-"` // Set by loader, not from YAML
	Colors   ThemeColors   `yaml:"colors,omitempty"`
	Chroma   ChromaColors  `yaml:"chroma,omitempty"`
	Markdown MarkdownTheme `yaml:"markdown,omitempty"`
}

// ThemeColors contains all color definitions for the TUI.
// Use hex color strings (e.g., "#7AA2F7") or ANSI color numbers (e.g., "39").
type ThemeColors struct {
	// Text colors
	TextBright    string `yaml:"text_bright,omitempty"`    // Bright/emphasized text
	TextPrimary   string `yaml:"text_primary,omitempty"`   // Primary text
	TextSecondary string `yaml:"text_secondary,omitempty"` // Secondary text
	TextMuted     string `yaml:"text_muted,omitempty"`     // Muted/subtle text
	TextFaint     string `yaml:"text_faint,omitempty"`     // Very faint text/decorations

	// Accent colors
	Accent      string `yaml:"accent,omitempty"`       // Primary accent color
	AccentMuted string `yaml:"accent_muted,omitempty"` // Muted accent color

	// Background colors
	Background    string `yaml:"background,omitempty"`     // Main background
	BackgroundAlt string `yaml:"background_alt,omitempty"` // Alternate background (cards, panels)

	// Border colors
	BorderSecondary string `yaml:"border_secondary,omitempty"`

	// Status colors
	Success   string `yaml:"success,omitempty"`   // Success/positive state
	Error     string `yaml:"error,omitempty"`     // Error/negative state
	Warning   string `yaml:"warning,omitempty"`   // Warning state
	Info      string `yaml:"info,omitempty"`      // Info/neutral state
	Highlight string `yaml:"highlight,omitempty"` // Highlighted elements

	// Brand colors
	Brand   string `yaml:"brand,omitempty"`    // Primary brand color
	BrandBg string `yaml:"brand_bg,omitempty"` // Brand background

	// Error-specific colors
	ErrorStrong string `yaml:"error_strong,omitempty"` // Strong error emphasis
	ErrorDark   string `yaml:"error_dark,omitempty"`   // Dark error background

	// Spinner colors
	SpinnerDim       string `yaml:"spinner_dim,omitempty"`
	SpinnerBright    string `yaml:"spinner_bright,omitempty"`
	SpinnerBrightest string `yaml:"spinner_brightest,omitempty"`

	// Diff colors
	DiffAddBg    string `yaml:"diff_add_bg,omitempty"`
	DiffRemoveBg string `yaml:"diff_remove_bg,omitempty"`

	// UI element colors
	LineNumber      string `yaml:"line_number,omitempty"`
	Separator       string `yaml:"separator,omitempty"`
	Selected        string `yaml:"selected,omitempty"`
	SelectedFg      string `yaml:"selected_fg,omitempty"` // Text on selected/brand backgrounds
	SuggestionGhost string `yaml:"suggestion_ghost,omitempty"`
	EditorBg        string `yaml:"editor_bg,omitempty"`
	TabBg           string `yaml:"tab_bg,omitempty"`
	TabActiveBg     string `yaml:"tab_active_bg,omitempty"`   // Active/focused tab background
	TabActiveFg     string `yaml:"tab_active_fg,omitempty"`   // Active/focused tab text
	TabInactiveFg   string `yaml:"tab_inactive_fg,omitempty"` // Inactive/unfocused tab text
	TabBorder       string `yaml:"tab_border,omitempty"`      // Tab left/right border color
	Placeholder     string `yaml:"placeholder,omitempty"`

	// Badge colors
	BadgeAccent  string `yaml:"badge_accent,omitempty"`  // Accent badge (e.g., purple highlights)
	BadgeInfo    string `yaml:"badge_info,omitempty"`    // Info badge (e.g., cyan)
	BadgeSuccess string `yaml:"badge_success,omitempty"` // Success badge (e.g., green)

	// Agent colors
	AgentHues []float64 `yaml:"agent_hues,omitempty"` // Hue values (0-360) for agent color generation
}

// ChromaColors contains syntax highlighting colors (for code blocks).
type ChromaColors struct {
	ErrorFg             string `yaml:"error_fg,omitempty"`
	ErrorBg             string `yaml:"error_bg,omitempty"`
	Success             string `yaml:"success,omitempty"`
	Comment             string `yaml:"comment,omitempty"`
	CommentPreproc      string `yaml:"comment_preproc,omitempty"`
	Keyword             string `yaml:"keyword,omitempty"`
	KeywordReserved     string `yaml:"keyword_reserved,omitempty"`
	KeywordNamespace    string `yaml:"keyword_namespace,omitempty"`
	KeywordType         string `yaml:"keyword_type,omitempty"`
	Operator            string `yaml:"operator,omitempty"`
	Punctuation         string `yaml:"punctuation,omitempty"`
	NameBuiltin         string `yaml:"name_builtin,omitempty"`
	NameTag             string `yaml:"name_tag,omitempty"`
	NameAttribute       string `yaml:"name_attribute,omitempty"`
	NameDecorator       string `yaml:"name_decorator,omitempty"`
	LiteralNumber       string `yaml:"literal_number,omitempty"`
	LiteralString       string `yaml:"literal_string,omitempty"`
	LiteralStringEscape string `yaml:"literal_string_escape,omitempty"`
	GenericDeleted      string `yaml:"generic_deleted,omitempty"`
	GenericSubheading   string `yaml:"generic_subheading,omitempty"`
	Background          string `yaml:"background,omitempty"`
}

// MarkdownTheme contains markdown-specific color overrides.
type MarkdownTheme struct {
	Heading    string `yaml:"heading,omitempty"`
	Link       string `yaml:"link,omitempty"`
	Strong     string `yaml:"strong,omitempty"`
	Code       string `yaml:"code,omitempty"`
	CodeBg     string `yaml:"code_bg,omitempty"`
	Blockquote string `yaml:"blockquote,omitempty"`
	List       string `yaml:"list,omitempty"`
	HR         string `yaml:"hr,omitempty"`
}

// cachedDefaultTheme holds the parsed default.yaml theme (loaded once).
var (
	cachedDefaultTheme   *Theme
	cachedDefaultThemeMu sync.Mutex
)

// DefaultTheme returns the built-in default theme loaded from embedded default.yaml.
// The result is cached internally, but a copy is returned to prevent callers from
// accidentally modifying the cached theme.
func DefaultTheme() *Theme {
	cachedDefaultThemeMu.Lock()
	defer cachedDefaultThemeMu.Unlock()

	if cachedDefaultTheme == nil {
		// Load default.yaml from embedded files
		data, err := builtinThemes.ReadFile("themes/default.yaml")
		if err != nil {
			// This should never happen - default.yaml is embedded at compile time
			panic(fmt.Sprintf("failed to read embedded default.yaml: %v", err))
		}

		var theme Theme
		if err := yaml.Unmarshal(data, &theme); err != nil {
			panic(fmt.Sprintf("failed to parse embedded default.yaml: %v", err))
		}

		theme.Ref = DefaultThemeRef
		if theme.Colors.EditorBg == "" {
			theme.Colors.EditorBg = RGBToHex(ColorToRGB(raisedEditorColor(theme.Colors)))
		}
		cachedDefaultTheme = &theme
	}

	// Return a copy to prevent callers from modifying the cached theme
	return new(*cachedDefaultTheme)
}

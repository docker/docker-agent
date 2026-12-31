package markdown

import (
	"strings"
	"sync"

	"charm.land/glamour/v2/ansi"
	"charm.land/lipgloss/v2"
	"github.com/alecthomas/chroma/v2"

	"github.com/docker/docker-agent/pkg/tui/styles"
)

// ansiStyle holds pre-computed ANSI escape sequences for fast rendering.
// This avoids the overhead of lipgloss.Style.Render() which copies large structs.
// Flags track formatting attributes to avoid string scanning in hot paths.
type ansiStyle struct {
	prefix    string // ANSI codes to start the style
	suffix    string // ANSI codes to end the style (reset)
	hasBold   bool   // Whether this style includes bold
	hasStrike bool   // Whether this style includes strikethrough
}

func (s ansiStyle) render(text string) string {
	if s.prefix == "" {
		return text
	}
	return s.prefix + text + s.suffix
}

// renderTo writes styled text directly to a builder, avoiding intermediate allocations
func (s ansiStyle) renderTo(b *strings.Builder, text string) {
	if s.prefix == "" {
		b.WriteString(text)
		return
	}
	b.WriteString(s.prefix)
	b.WriteString(text)
	b.WriteString(s.suffix)
}

// withAttribute returns a new style with the given ANSI attribute layered on
// top of s while preserving s's color/background. on is the SGR sequence that
// turns the attribute on (e.g. "\x1b[1m" for bold); off is the matching off
// sequence (e.g. "\x1b[22m"). When s has no styling the off sequence is
// replaced with a full reset, matching the behaviour of a fresh style.
//
// Format attributes are written before the parent's color/background so that
// terminals which auto-brighten bold colors do not override our color choice.
func (s ansiStyle) withAttribute(on, off string) ansiStyle {
	r := s
	if s.prefix == "" {
		r.prefix = on
		r.suffix = "\x1b[m"
	} else {
		r.prefix = on + s.prefix
		r.suffix = off + s.prefix
	}
	return r
}

func (s ansiStyle) withBold() ansiStyle {
	r := s.withAttribute("\x1b[1m", "\x1b[22m")
	r.hasBold = true
	return r
}

func (s ansiStyle) withItalic() ansiStyle {
	return s.withAttribute("\x1b[3m", "\x1b[23m")
}

func (s ansiStyle) withBoldItalic() ansiStyle {
	r := s.withAttribute("\x1b[1;3m", "\x1b[22;23m")
	r.hasBold = true
	return r
}

func (s ansiStyle) withStrikethrough() ansiStyle {
	r := s.withAttribute("\x1b[9m", "\x1b[29m")
	r.hasStrike = true
	return r
}

// buildAnsiStyle extracts ANSI codes from a lipgloss style by rendering an empty marker.
func buildAnsiStyle(style lipgloss.Style) ansiStyle {
	// Render a marker to extract the ANSI prefix/suffix
	const marker = "\x00"
	rendered := style.Render(marker)
	before, after, ok := strings.Cut(rendered, marker)
	if !ok {
		return ansiStyle{}
	}

	return ansiStyle{
		prefix: before,
		suffix: after,
	}
}

// cachedStyles holds pre-computed styles to avoid repeated MarkdownStyle() calls.
// Everything that can be styled once is pre-rendered to ANSI strings, so the
// hot path never touches lipgloss.
type cachedStyles struct {
	styleCodeBg lipgloss.Style // kept only because chroma styles inherit its bg color

	// ANSI styles (for fast inline rendering)
	ansiBold              ansiStyle
	ansiCode              ansiStyle
	ansiLink              ansiStyle
	ansiLinkText          ansiStyle
	ansiText              ansiStyle    // base document text style
	ansiHeadings          [6]ansiStyle // heading styles for inline restoration
	ansiBlockquote        ansiStyle    // blockquote style for inline restoration
	ansiFootnote          ansiStyle    // footnote reference style
	ansiCodeBg            ansiStyle    // code block background (cached to avoid repeated buildAnsiStyle)
	ansiCodeBlockCopyIcon ansiStyle    // muted foreground on code block background, used for the per-block copy icon

	// Pre-rendered chrome (computed once, reused across renders)
	headingPrefixes         [6]string // raw prefix strings (e.g. "## ") for width math
	styledHeadingPrefixes   [6]string // ANSI-styled prefix used at start of heading
	styledHeadingContIndent [6]string // ANSI-styled spaces for heading continuation lines
	styledHR                string    // pre-rendered horizontal rule (with trailing blank line)

	styleTaskTicked  string
	styleTaskUntick  string
	listIndent       int
	blockquoteIndent int
	chromaStyle      *chroma.Style
}

var (
	globalStyles     *cachedStyles
	globalStylesOnce sync.Once
	globalStylesMu   sync.Mutex
)

// The cached styles bake in theme colors; invalidate them whenever a new
// theme is applied so no ApplyTheme caller has to remember ResetStyles.
//
//nolint:gochecknoinits // Intentional: the hook must be registered before any theme change
func init() {
	styles.OnThemeChange(ResetStyles)
}

// ResetStyles resets the cached markdown styles so they will be rebuilt on next use.
// Call this when the theme changes to pick up new colors.
func ResetStyles() {
	globalStylesMu.Lock()
	globalStyles = nil
	globalStylesOnce = sync.Once{}
	globalStylesMu.Unlock()

	// Also clear chroma syntax highlighting caches
	chromaStyleCache.Clear()

	syntaxHighlightCacheMu.Lock()
	defer syntaxHighlightCacheMu.Unlock()
	syntaxHighlightCache.Clear()
}

func getGlobalStyles() *cachedStyles {
	globalStylesMu.Lock()
	defer globalStylesMu.Unlock()

	globalStylesOnce.Do(func() {
		mdStyle := styles.MarkdownStyle()

		styleBold := buildStylePrimitive(mdStyle.Strong)

		textStyle := buildStylePrimitive(mdStyle.Document.StylePrimitive)

		// Build heading lipgloss styles - always include bold for consistency
		headingLipStyles := [6]lipgloss.Style{
			buildStylePrimitive(mdStyle.H1.StylePrimitive).Bold(true),
			buildStylePrimitive(mdStyle.H2.StylePrimitive).Bold(true),
			buildStylePrimitive(mdStyle.H3.StylePrimitive).Bold(true),
			buildStylePrimitive(mdStyle.H4.StylePrimitive).Bold(true),
			buildStylePrimitive(mdStyle.H5.StylePrimitive).Bold(true),
			buildStylePrimitive(mdStyle.H6.StylePrimitive).Bold(true),
		}

		// Build blockquote lipgloss style
		blockquoteLipStyle := buildStylePrimitive(mdStyle.BlockQuote.StylePrimitive)

		// Heading prefixes used both for display and width math. H1 deliberately
		// uses the same "## " prefix as H2 so a single hash in the source does not
		// dominate the TUI with an oversized banner heading.
		// Note: H1 uses "# " (single hash) for proper visual hierarchy and correct
		// continuation-indent width (2 spaces instead of 3).
		headingPrefixes := [6]string{"# ", "## ", "### ", "#### ", "##### ", "###### "}
		ansiHeadings := [6]ansiStyle{
			buildAnsiStyle(headingLipStyles[0]),
			buildAnsiStyle(headingLipStyles[1]),
			buildAnsiStyle(headingLipStyles[2]),
			buildAnsiStyle(headingLipStyles[3]),
			buildAnsiStyle(headingLipStyles[4]),
			buildAnsiStyle(headingLipStyles[5]),
		}
		for i := range ansiHeadings {
			ansiHeadings[i].hasBold = true
		}

		var styledPrefixes, styledContIndents [6]string
		for i, p := range headingPrefixes {
			styledPrefixes[i] = ansiHeadings[i].render(p)
			styledContIndents[i] = ansiHeadings[i].render(spaces(len(p)))
		}

		codeBg := lipgloss.NewStyle()
		if mdStyle.CodeBlock.BackgroundColor != nil {
			codeBg = codeBg.Background(lipgloss.Color(*mdStyle.CodeBlock.BackgroundColor))
		}
		ansiText := buildAnsiStyle(textStyle)

		blockquoteIndent := 1
		if mdStyle.BlockQuote.Indent != nil {
			blockquoteIndent = int(*mdStyle.BlockQuote.Indent)
		}

		globalStyles = &cachedStyles{
			styleCodeBg:             codeBg,
			ansiBold:                buildAnsiStyle(styleBold),
			ansiCode:                buildAnsiStyle(buildStylePrimitive(mdStyle.Code.StylePrimitive)),
			ansiLink:                buildAnsiStyle(buildStylePrimitive(mdStyle.Link)),
			ansiLinkText:            buildAnsiStyle(buildStylePrimitive(mdStyle.LinkText)),
			ansiText:                ansiText,
			ansiHeadings:            ansiHeadings,
			ansiBlockquote:          buildAnsiStyle(blockquoteLipStyle),
			ansiFootnote:            buildAnsiStyle(lipgloss.NewStyle().Foreground(styles.TextSecondary).Italic(true)),
			ansiCodeBg:              buildAnsiStyle(codeBg),
			ansiCodeBlockCopyIcon:   buildAnsiStyle(codeBg.Foreground(styles.TextMutedGray)),
			headingPrefixes:         headingPrefixes,
			styledHeadingPrefixes:   styledPrefixes,
			styledHeadingContIndent: styledContIndents,
			styledHR:                buildAnsiStyle(buildStylePrimitive(mdStyle.HorizontalRule)).render("--------") + "\n\n",
			styleTaskTicked:         mdStyle.Task.Ticked,
			styleTaskUntick:         mdStyle.Task.Unticked,
			listIndent:              int(mdStyle.List.LevelIndent),
			blockquoteIndent:        blockquoteIndent,
			chromaStyle:             styles.ChromaStyle(),
		}
	})
	return globalStyles
}

// buildStylePrimitive converts an ansi.StylePrimitive to a lipgloss.Style.
func buildStylePrimitive(sp ansi.StylePrimitive) lipgloss.Style {
	style := lipgloss.NewStyle()

	if sp.Color != nil {
		style = style.Foreground(lipgloss.Color(*sp.Color))
	}
	if sp.BackgroundColor != nil {
		style = style.Background(lipgloss.Color(*sp.BackgroundColor))
	}
	if sp.Bold != nil && *sp.Bold {
		style = style.Bold(true)
	}
	if sp.Italic != nil && *sp.Italic {
		style = style.Italic(true)
	}
	if sp.Underline != nil && *sp.Underline {
		style = style.Underline(true)
	}
	if sp.CrossedOut != nil && *sp.CrossedOut {
		style = style.Strikethrough(true)
	}

	return style
}

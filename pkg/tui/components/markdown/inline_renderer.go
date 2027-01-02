package markdown

import (
	"strings"
	"unicode/utf8"

	runewidth "github.com/mattn/go-runewidth"
)

type inlineRenderer struct {
	styles       *cachedStyles
	workingDir   string
	showLinkURLs bool

	// sgr is the input's own styling while rendering inline text.
	sgr sgrState
}

func (r *inlineRenderer) Reset(styles *cachedStyles, workingDir string, showLinkURLs bool) {
	r.styles = styles
	r.workingDir = workingDir
	r.showLinkURLs = showLinkURLs
	r.sgr = sgrState{}
}

// Render processes inline markdown elements using the document's base text style.
func (r *inlineRenderer) Render(text string) string {
	return r.RenderWithStyle(text, r.styles.ansiText)
}

// RenderWithWidth renders inline markdown and returns both the rendered string and visual width.
func (r *inlineRenderer) RenderWithWidth(text string) (string, int) {
	var out strings.Builder
	out.Grow(len(text) + 64)
	r.sgr = sgrState{}
	width := r.RenderWithStyleTo(&out, text, r.styles.ansiText)
	return out.String(), width
}

// RenderWithStyle processes inline markdown with a custom restore style.
// The restoreStyle is applied to plain text after styled elements (code, bold, etc.)
// to maintain proper styling context (e.g., within headings or blockquotes).
func (r *inlineRenderer) RenderWithStyle(text string, restoreStyle ansiStyle) string {
	if text == "" {
		return ""
	}
	var out strings.Builder
	out.Grow(len(text) + 64)
	r.sgr = sgrState{}
	r.RenderWithStyleTo(&out, text, restoreStyle)
	return out.String()
}

// RenderWithStyleTo writes inline markdown to out and returns the visual width.
func (r *inlineRenderer) RenderWithStyleTo(out *strings.Builder, text string, restoreStyle ansiStyle) int {
	if text == "" {
		return 0
	}

	// Fast path: check if text contains any markdown characters or URLs
	firstMarker := indexOutsideEscapes(text, inlineMarkdownChars)
	firstURL := findFirstURL(text)
	if firstMarker == -1 && firstURL == -1 {
		r.sgr.renderStyled(out, restoreStyle, text)
		return textWidth(text)
	}

	firstTrigger := firstMarker
	if firstTrigger == -1 || (firstURL != -1 && firstURL < firstTrigger) {
		firstTrigger = firstURL
	}

	width := 0

	// Write leading plain text in one batch.
	if firstTrigger > 0 {
		plain := text[:firstTrigger]
		r.sgr.renderStyled(out, restoreStyle, plain)
		width += textWidth(plain)
		text = text[firstTrigger:]
	}

	i := 0
	n := len(text)

	for i < n {
		// LaTeX must be recognized before backslash escape processing so \(...\)
		// remains a math delimiter while escaped dollar signs remain literal.
		if rendered, consumed, recognized := renderInlineLatex(text[i:]); recognized {
			r.sgr.renderStyled(out, restoreStyle, rendered)
			width += textWidth(rendered)
			i += consumed
			continue
		}

		// Escaped characters; an escape sequence is never escaped.
		if text[i] == '\\' && i+1 < n && text[i+1] != '\x1b' {
			rn, size := utf8.DecodeRuneInString(text[i+1:])
			r.sgr.renderStyled(out, restoreStyle, text[i+1:i+1+size])
			width += runewidth.RuneWidth(rn)
			i += 1 + size
			continue
		}

		// Inline code
		if text[i] == '`' {
			end := strings.Index(text[i+1:], "`")
			if end != -1 {
				code := text[i+1 : i+1+end]
				// Carry the parent's bold and strikethrough into the code span.
				codeStyle := r.styles.ansiCode
				if restoreStyle.hasBold {
					codeStyle.prefix += "\x1b[1m"
				}
				if restoreStyle.hasStrike {
					codeStyle.prefix += "\x1b[9m"
				}
				r.sgr.renderStyled(out, codeStyle, code)
				// Restore parent style after code (since ansiCode.suffix resets everything)
				out.WriteString(restoreStyle.prefix)
				width += textWidth(code)
				i = i + 1 + end + 1
				continue
			}
		}

		// Bold (**text** or __text__)
		if i+1 < n && ((text[i] == '*' && text[i+1] == '*') || (text[i] == '_' && text[i+1] == '_')) {
			delim := text[i : i+2]
			end := strings.Index(text[i+2:], delim)
			if end != -1 {
				inner := text[i+2 : i+2+end]
				// Bold+italic (***text***)
				if strings.HasPrefix(inner, "*") && strings.HasSuffix(inner, "*") && len(inner) >= 2 {
					innerText := inner[1 : len(inner)-1]
					if restoreStyle.hasBold {
						combinedStyle := restoreStyle.withItalic()
						width += r.RenderWithStyleTo(out, innerText, combinedStyle)
					} else {
						combinedStyle := restoreStyle.withBoldItalic()
						width += r.RenderWithStyleTo(out, innerText, combinedStyle)
					}
				} else {
					if restoreStyle.hasBold {
						width += r.RenderWithStyleTo(out, inner, restoreStyle)
					} else {
						combinedStyle := restoreStyle.withBold()
						width += r.RenderWithStyleTo(out, inner, combinedStyle)
					}
				}
				i = i + 2 + end + 2
				continue
			}
		}

		// Italic (*text* or _text_) - not in the middle of words for _
		if text[i] == '*' || (text[i] == '_' && !endsWithWord(text[:i])) {
			delim := text[i]
			end := -1
			for j := i + 1; j < n; j++ {
				if text[j] == delim {
					if delim == '_' && startsWithWord(text[j+1:]) {
						continue
					}
					end = j
					break
				}
			}
			if end != -1 && end > i+1 {
				inner := text[i+1 : end]
				combinedStyle := restoreStyle.withItalic()
				width += r.RenderWithStyleTo(out, inner, combinedStyle)
				i = end + 1
				continue
			}
		}

		// Strikethrough (~~text~~)
		if i+1 < n && text[i] == '~' && text[i+1] == '~' {
			end := strings.Index(text[i+2:], "~~")
			if end != -1 {
				inner := text[i+2 : i+2+end]
				combinedStyle := restoreStyle.withStrikethrough()
				width += r.RenderWithStyleTo(out, inner, combinedStyle)
				i = i + 2 + end + 2
				continue
			}
		}

		// Footnote references [^1] or [^name]
		if text[i] == '[' && i+2 < n && text[i+1] == '^' {
			closeBracket := strings.Index(text[i:], "]")
			if closeBracket != -1 {
				footnoteRef := text[i : i+closeBracket+1]
				if closeBracket > 2 {
					r.sgr.renderStyled(out, r.styles.ansiFootnote, footnoteRef)
					width += textWidth(footnoteRef)
					i = i + closeBracket + 1
					continue
				}
			}
		}

		// Check for links [text](url)
		switch c := text[i]; c {
		case '[':
			closeBracket := findClosingBracket(text[i:])
			if closeBracket != -1 && i+closeBracket+1 < n && text[i+closeBracket+1] == '(' {
				linkText := text[i+1 : i+closeBracket]
				rest := text[i+closeBracket+2:]
				closeParen := findClosingParen(rest)
				if closeParen != -1 {
					url := rest[:closeParen]
					cleanTarget := stripEscapes(url, false)
					cleanText := stripEscapes(linkText, false)
					resolved := resolveLinkTarget(cleanTarget, r.workingDir)
					if resolved.clickable {
						writeHyperlinkStart(out, resolved.uri)
						if cleanText != cleanTarget {
							r.sgr.renderStyled(out, r.styles.ansiLinkText, linkText)
						} else {
							r.sgr.renderStyled(out, r.styles.ansiLink, linkText)
						}
						writeHyperlinkEnd(out)
						width += textWidth(linkText)
						if r.showLinkURLs && cleanText != cleanTarget {
							r.sgr.renderStyled(out, restoreStyle, " (")
							writeHyperlinkStart(out, resolved.uri)
							r.sgr.renderStyled(out, r.styles.ansiLink, cleanTarget)
							writeHyperlinkEnd(out)
							r.sgr.renderStyled(out, restoreStyle, ")")
							width += textWidth(" (" + cleanTarget + ")")
						}
					} else {
						r.sgr.renderStyled(out, restoreStyle, linkText)
						width += textWidth(linkText)
						if cleanTarget != "" && cleanText != cleanTarget {
							suffix := " (" + cleanTarget + ")"
							r.sgr.renderStyled(out, restoreStyle, suffix)
							width += textWidth(suffix)
						}
					}
					i = i + closeBracket + 2 + closeParen + 1
					continue
				}
			}
			fallthrough
		default:
			start := i
			origStart := i
			for i < n && !isInlineMarker(text[i]) {
				// Transformer styling stays inside the run it decorates.
				if text[i] == '\x1b' {
					i, _ = scanAnsiSequence(text, i)
					continue
				}
				// Auto-link URL detection gated on 'h' to keep the hot loop tight on prose.
				if text[i] == 'h' && ((i+8 <= n && text[i:i+8] == "https://") || (i+7 <= n && text[i:i+7] == "http://")) {
					if i > start {
						plainText := text[start:i]
						r.sgr.renderStyled(out, restoreStyle, plainText)
						width += textWidth(plainText)
					}
					// Use urlStopMarkdownChars (excludes _ and \ which are valid in URLs)
					// to avoid splitting URLs like https://example.com/Thing_(foo).
					remaining := text[i:]
					if nextMarker := indexOutsideEscapes(remaining, urlStopMarkdownChars); nextMarker >= 0 {
						remaining = remaining[:nextMarker]
					}
					urlLen := findURLEnd(remaining)
					autoURL := text[i : i+urlLen]
					writeHyperlinkStart(out, autoURL)
					r.sgr.renderStyled(out, r.styles.ansiLink, autoURL)
					writeHyperlinkEnd(out)
					width += textWidth(autoURL)
					i += urlLen
					start = i
					continue
				}
				i++
			}
			// Unmatched marker: consume one byte as literal to guarantee progress.
			if i == origStart {
				i++
			}
			if i > start && start < n {
				plainText := text[start:i]
				r.sgr.renderStyled(out, restoreStyle, plainText)
				width += textWidth(plainText)
			}
		}
	}

	return width
}

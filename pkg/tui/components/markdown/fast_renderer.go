// Package markdown provides a high-performance markdown renderer for terminal output.
// This is a custom implementation optimized for speed, replacing glamour for TUI rendering.
package markdown

import (
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

// FastRenderer is a high-performance markdown renderer optimized for terminal output.
// It directly parses and renders markdown without building an intermediate AST.
type FastRenderer struct {
	width int

	// hideCopyIcon suppresses the per-code-block copy affordance. Use it for
	// contexts that render markdown but do not hit-test clicks on the icon
	// (reasoning blocks, dialogs), so no dead copy button is ever shown.
	hideCopyIcon bool

	// allowSGR keeps embedded SGR styling; untrusted text never carries it.
	allowSGR bool

	// workingDir is the base directory used to resolve relative local file links.
	workingDir string

	// showLinkURLs prints link targets next to clickable Markdown links.
	showLinkURLs bool
}

// NewFastRenderer creates a new fast markdown renderer with the given width.
func NewFastRenderer(width int) *FastRenderer {
	return &FastRenderer{width: width}
}

// HideCopyIcon disables the per-code-block copy affordance and returns the
// renderer for chaining.
func (r *FastRenderer) HideCopyIcon() *FastRenderer {
	r.hideCopyIcon = true
	return r
}

// AllowSGR keeps SGR styling embedded in the input, for trusted display
// transformer output. Other escape sequences are always removed.
func (r *FastRenderer) AllowSGR() *FastRenderer {
	r.allowSGR = true
	return r
}

// WithWorkingDir sets the base directory used to resolve relative file links
// into file:// OSC 8 hyperlinks and returns the renderer for chaining.
func (r *FastRenderer) WithWorkingDir(dir string) *FastRenderer {
	r.workingDir = dir
	return r
}

// WithShowLinkURLs controls whether link targets are printed next to clickable
// Markdown links and returns the renderer for chaining.
func (r *FastRenderer) WithShowLinkURLs(show bool) *FastRenderer {
	r.showLinkURLs = show
	return r
}

var parserPool = sync.Pool{
	New: func() any {
		return &parser{
			out: strings.Builder{},
		}
	},
}

// Render parses and renders markdown content to styled terminal output.
func (r *FastRenderer) Render(input string) (string, error) {
	out, _, err := r.RenderWithCodeBlocks(input)
	return out, err
}

// RenderCodeBlock renders literal code without interpreting Markdown fences.
func (r *FastRenderer) RenderCodeBlock(code, language string) string {
	p := parserPool.Get().(*parser)
	p.reset("", r.width, parserOptions{hideCopyIcon: true})
	p.codeBlocks.Render(&p.out, sanitizeForTerminal(code, false), language, p.width)
	result := finalizeOutput(p.out.String(), r.width)
	parserPool.Put(p)
	return result
}

// RenderWithCodeBlocks renders markdown content and returns both the styled
// terminal output and the list of fenced code blocks emitted, in document
// order. Each entry's Line points at the rendered line that carries the
// clickable copy label for that block.
func (r *FastRenderer) RenderWithCodeBlocks(input string) (string, []CodeBlock, error) {
	if input == "" {
		return "", nil, nil
	}

	input = sanitizeForTerminal(input, r.allowSGR)

	p := parserPool.Get().(*parser)
	p.reset(input, r.width, parserOptions{
		hideCopyIcon: r.hideCopyIcon,
		workingDir:   r.workingDir,
		showLinkURLs: r.showLinkURLs,
	})
	result := p.parse()
	var blocks []CodeBlock
	if parsedBlocks := p.codeBlocks.Blocks(); len(parsedBlocks) > 0 {
		blocks = make([]CodeBlock, len(parsedBlocks))
		copy(blocks, parsedBlocks)
	}
	parserPool.Put(p)
	return finalizeOutput(result, r.width), blocks, nil
}

// RenderWithSourceCodeBlocks preserves source bytes when the raw and safe
// parses agree. If controls change the parse, hide copy labels rather than
// associate a visible block with the wrong source.
func (r *FastRenderer) RenderWithSourceCodeBlocks(input string) (string, []CodeBlock, error) {
	if containsHiddenControl(input) {
		// Styling may be trusted for display, but controls are never safe to copy.
		safe := *r
		safe.HideCopyIcon()
		return safe.RenderWithCodeBlocks(input)
	}
	out, blocks, err := r.RenderWithCodeBlocks(input)
	if err != nil || len(blocks) == 0 || sanitizeForTerminal(input, false) == input {
		return out, blocks, err
	}
	opts := parserOptions{
		hideCopyIcon: r.hideCopyIcon,
		workingDir:   r.workingDir,
		showLinkURLs: r.showLinkURLs,
	}
	p := parserPool.Get().(*parser)
	p.reset(input, r.width, opts)
	rawOutput := finalizeOutput(p.parse(), r.width)
	rawBlocks := slices.Clone(p.codeBlocks.Blocks())
	parserPool.Put(p)

	// CRLF must be normalized before rendering, not after it affects padding.
	normalizedBlocks := rawBlocks
	if strings.Contains(input, "\r\n") {
		p = parserPool.Get().(*parser)
		p.reset(strings.ReplaceAll(input, "\r\n", "\n"), r.width, opts)
		rawOutput = finalizeOutput(p.parse(), r.width)
		normalizedBlocks = slices.Clone(p.codeBlocks.Blocks())
		parserPool.Put(p)
	}
	compatible := len(rawBlocks) == len(blocks) && len(normalizedBlocks) == len(blocks) && sanitizeForTerminal(rawOutput, false) == sanitizeForTerminal(out, false)
	if compatible {
		for i := range blocks {
			// Remove CR only when the normalized parse identifies it as a line separator.
			trimmed := strings.TrimSuffix(rawBlocks[i].Content, "\r")
			if strings.ReplaceAll(trimmed, "\r\n", "\n") == normalizedBlocks[i].Content {
				rawBlocks[i].Content = trimmed
			}
			if strings.ReplaceAll(rawBlocks[i].Content, "\r\n", "\n") != normalizedBlocks[i].Content || blocks[i].Line != normalizedBlocks[i].Line || blocks[i].Content != sanitizeForTerminal(rawBlocks[i].Content, false) || containsHiddenControl(rawBlocks[i].Content) {
				compatible = false
				break
			}
		}
	}
	if !compatible {
		safe := *r
		safe.HideCopyIcon()
		return safe.RenderWithCodeBlocks(input)
	}
	for i := range blocks {
		blocks[i].Content = rawBlocks[i].Content
	}
	return out, blocks, nil
}

// Invisible controls can make pasted code differ from what was displayed.
func containsHiddenControl(s string) bool {
	if !utf8.ValidString(s) || hasEncodedC1(s) {
		return true
	}
	for i := range len(s) {
		switch s[i] {
		case '\r':
			if i+1 >= len(s) || s[i+1] != '\n' {
				return true
			}
		case '\x1b':
			return true
		default:
			if isControlByte(s[i]) {
				return true
			}
		}
	}
	return false
}

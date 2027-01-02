package message

import (
	"strings"

	"charm.land/lipgloss/v2"

	"github.com/docker/docker-agent/pkg/tui/components/markdown"
)

type assistantStreamLines struct {
	width       int
	stable      string
	stableLines []string
	headerKey   string
	headerLines []string
}

type assistantStreamCache struct {
	// renderer is reused across renders of an assistant message so that
	// streamed-in chunks only re-render the trailing block instead of the whole
	// accumulated markdown each time.
	renderer          *markdown.IncrementalRenderer
	lines             assistantStreamLines
	segmentCodeBlocks []markdown.CodeBlock
	workingDir        string
	showLinkURLs      bool
	transformed       bool
}

func (c *assistantStreamCache) SetWorkingDir(dir string) {
	c.workingDir = dir
}

func (c *assistantStreamCache) WorkingDir() string {
	return c.workingDir
}

func (c *assistantStreamCache) SetShowLinkURLs(show bool) bool {
	if c.showLinkURLs == show {
		return false
	}
	c.showLinkURLs = show
	c.lines = assistantStreamLines{}
	if c.renderer != nil {
		c.renderer.WithShowLinkURLs(show)
	}
	return true
}

func (c *assistantStreamCache) ShowLinkURLs() bool {
	return c.showLinkURLs
}

func (c *assistantStreamCache) SetTransformed(transformed bool) {
	c.transformed = transformed
}

func (c *assistantStreamCache) Reset() {
	c.lines = assistantStreamLines{}
	if c.renderer != nil {
		c.renderer.Reset()
	}
}

func (c *assistantStreamCache) Finalize() {
	if c.renderer != nil {
		c.renderer.Reset()
		c.renderer = nil
	}
	c.lines = assistantStreamLines{}
	c.segmentCodeBlocks = nil
}

func (c *assistantStreamCache) HasLiveState() bool {
	return c.renderer != nil || len(c.lines.stableLines) > 0 || len(c.lines.headerLines) > 0
}

// RenderMarkdown renders streamed assistant content using a per-message
// IncrementalRenderer. For finalized messages it uses a transient renderer that
// is discarded after each call so historical messages do not retain prefix
// caches across a long session.
func (c *assistantStreamCache) RenderMarkdown(content string, width int, finalized bool) (string, []markdown.CodeBlock, error) {
	r := c.renderer
	switch {
	case finalized:
		r = c.newRenderer(width)
	case r == nil:
		r = c.newRenderer(width)
		c.renderer = r
	default:
		r.SetWidth(width)
	}
	rendered, blocks, err := r.RenderWithCodeBlocks(content)
	if c.transformed {
		blocks = nil
	}
	return rendered, blocks, err
}

func (c *assistantStreamCache) RenderedSegments(content string, style lipgloss.Style, width int, header string) (AssistantSegments, []markdown.CodeBlock, bool) {
	innerWidth := width - style.GetHorizontalFrameSize()
	if c.renderer == nil {
		c.renderer = c.newRenderer(innerWidth)
	} else {
		c.renderer.SetWidth(innerWidth)
	}
	parts, err := c.renderer.RenderParts(content)
	if err != nil {
		return AssistantSegments{}, nil, false
	}
	if c.transformed {
		parts.CodeBlocks = nil
	}
	cache := &c.lines
	widthChanged := cache.width != width
	if widthChanged || !strings.HasPrefix(parts.StablePrefix, cache.stable) {
		cache.width, cache.stable = width, ""
		cache.stableLines = nil
	}
	if cache.stable != parts.StablePrefix {
		delta := parts.StablePrefix[len(cache.stable):]
		if cache.stable != "" {
			delta = strings.TrimPrefix(delta, "\n")
		}
		cache.stableLines = append(cache.stableLines, styledAssistantLines(style, width, delta)...)
		cache.stable = parts.StablePrefix
	}
	if cache.headerKey != header || widthChanged {
		cache.headerKey = header
		cache.headerLines = styledAssistantLines(style, width, header)
	}
	tailLines := styledAssistantLines(style, width, parts.MutableTail)
	if parts.MutableTail != "" && parts.StablePrefix != "" {
		separator := styledAssistantLines(style, width, strings.Repeat(" ", max(innerWidth, 0)))
		tailLines = append(separator, tailLines...)
	}

	prefixLines := len(cache.headerLines)
	c.segmentCodeBlocks = nil
	if len(parts.CodeBlocks) > 0 {
		c.segmentCodeBlocks = make([]markdown.CodeBlock, len(parts.CodeBlocks))
		for i, cb := range parts.CodeBlocks {
			c.segmentCodeBlocks[i] = markdown.CodeBlock{Content: cb.Content, Line: cb.Line + prefixLines}
		}
	}
	return AssistantSegments{Header: cache.headerLines, Stable: cache.stableLines, Tail: tailLines}, c.segmentCodeBlocks, true
}

// newRenderer renders transformed replies with the transformer's styling and
// without code-block copy targets, because rewritten fences cannot be mapped
// back to the source code.
func (c *assistantStreamCache) newRenderer(width int) *markdown.IncrementalRenderer {
	r := markdown.NewIncrementalRenderer(width).
		WithWorkingDir(c.workingDir).
		WithShowLinkURLs(c.showLinkURLs)
	if c.transformed {
		r.HideCopyIcon().AllowSGR()
	}
	return r
}

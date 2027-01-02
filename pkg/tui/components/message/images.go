package message

import (
	"context"
	"fmt"
	"maps"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/docker/docker-agent/pkg/tui/components/markdown"
	tuiimage "github.com/docker/docker-agent/pkg/tui/image"
	"github.com/docker/docker-agent/pkg/tui/styles"
)

type markdownImagesLoadedMsg struct {
	target    *messageModel
	requested []tuiimage.MarkdownReference
	images    map[string]tuiimage.Inline
}

type markdownImageRenderedMsg struct{}

// ImageLoadTarget returns the view a completed image load belongs to, so the
// owner can update only that view and drop its cached rendering.
func ImageLoadTarget(msg tea.Msg) (Model, bool) {
	loaded, ok := msg.(markdownImagesLoadedMsg)
	if !ok {
		return nil, false
	}
	return loaded.target, true
}

type markdownImagePlaceholder struct {
	token string
	lines []string
}

type markdownImageStore struct {
	images     map[string]tuiimage.Inline
	loading    map[string]bool
	version    int
	scanOffset int
}

func newMarkdownImageStore() markdownImageStore {
	return markdownImageStore{scanOffset: -1}
}

func (s *markdownImageStore) InitScan(content string) {
	refs := tuiimage.MarkdownReferences(content)
	s.scanOffset = nextUnresolvedImageOpener(content, 0, refs)
}

func (s *markdownImageStore) ClearScan() {
	s.scanOffset = -1
}

func (s *markdownImageStore) SetContent(target *messageModel, content string) tea.Cmd {
	refs := tuiimage.MarkdownReferences(content)
	s.scanOffset = nextUnresolvedImageOpener(content, 0, refs)
	return s.loadReferences(target, refs)
}

func (s *markdownImageStore) ScanAppended(target *messageModel, content string, oldLen int) tea.Cmd {
	// Keep only an offset into canonical content. The one-byte lookback finds an
	// opener split as "!" then "[" without retaining or duplicating streamed text.
	if s.scanOffset < 0 {
		scanStart := max(oldLen-1, 0)
		if relative := strings.Index(content[scanStart:], "!["); relative >= 0 {
			s.scanOffset = scanStart + relative
		}
	}
	if s.scanOffset < 0 {
		return nil
	}
	// Parse the complete document so Markdown context (notably inline and
	// fenced code) decides whether a raw opener is actually an image.
	refs := tuiimage.MarkdownReferences(content)
	s.scanOffset = nextUnresolvedImageOpener(content, s.scanOffset, refs)
	return s.loadReferences(target, refs)
}

func (s *markdownImageStore) LoadContent(target *messageModel, content string) tea.Cmd {
	return s.loadReferences(target, tuiimage.MarkdownReferences(content))
}

func (s *markdownImageStore) loadReferences(target *messageModel, refs []tuiimage.MarkdownReference) tea.Cmd {
	pending := make([]tuiimage.MarkdownReference, 0, len(refs))
	if s.loading == nil {
		s.loading = make(map[string]bool)
	}
	for _, ref := range refs {
		if _, loaded := s.images[ref.Source]; loaded || s.loading[ref.Source] {
			continue
		}
		s.loading[ref.Source] = true
		pending = append(pending, ref)
	}
	if len(pending) == 0 {
		return nil
	}

	return func() tea.Msg {
		loaded := make(map[string]tuiimage.Inline)
		for _, ref := range pending {
			if image, ok := tuiimage.LoadMarkdownReference(context.Background(), ref); ok {
				loaded[ref.Source] = image
			}
		}
		return markdownImagesLoadedMsg{target: target, requested: pending, images: loaded}
	}
}

func (s *markdownImageStore) ApplyLoaded(msg markdownImagesLoadedMsg) bool {
	// Unmark failed URLs so a later SetMessage can retry them.
	for _, ref := range msg.requested {
		if _, success := msg.images[ref.Source]; !success {
			delete(s.loading, ref.Source)
		}
	}
	if len(msg.images) == 0 {
		return false
	}
	if s.images == nil {
		s.images = make(map[string]tuiimage.Inline)
	}
	maps.Copy(s.images, msg.images)
	s.version++
	return true
}

func (s *markdownImageStore) Version() int {
	return s.version
}

func (s *markdownImageStore) HasImages() bool {
	return len(s.images) > 0
}

func (s *markdownImageStore) Placeholders(content string, width int) (string, []markdownImagePlaceholder) {
	refs := tuiimage.MarkdownReferences(content)
	var output strings.Builder
	placeholders := make([]markdownImagePlaceholder, 0, len(refs))
	cursor := 0
	for i, ref := range refs {
		image, loaded := s.images[ref.Source]
		if !loaded || ref.Start < cursor || ref.End <= ref.Start {
			continue
		}
		markerLines := tuiimage.RenderMarkers(image, width)
		if len(markerLines) == 0 {
			continue
		}

		name := ref.Alt
		if name == "" {
			name = image.Name
		}
		// Labels are inserted after rendering, so sanitize them here.
		name = markdown.StripTerminalControls(name)
		lines := make([]string, 0, len(markerLines)+1)
		if name != "" {
			lines = append(lines, "  "+styles.MutedStyle.Render(name))
		}
		lines = append(lines, markerLines...)
		token := fmt.Sprintf("CAGENTIMAGEPLACEHOLDER%dTOKEN", i)

		output.WriteString(content[cursor:ref.Start])
		output.WriteString("\n\n" + token + "\n\n")
		cursor = ref.End
		placeholders = append(placeholders, markdownImagePlaceholder{token: token, lines: lines})
	}
	if len(placeholders) == 0 {
		return content, nil
	}
	output.WriteString(content[cursor:])
	return output.String(), placeholders
}

func nextUnresolvedImageOpener(content string, start int, refs []tuiimage.MarkdownReference) int {
	for start < len(content) {
		relative := strings.Index(content[start:], "![")
		if relative < 0 {
			return -1
		}
		opener := start + relative
		resolved := false
		for _, ref := range refs {
			if ref.Start <= opener && opener < ref.End {
				resolved = true
				break
			}
		}
		if !resolved {
			return opener
		}
		start = opener + 2
	}
	return -1
}

func replaceMarkdownImagePlaceholders(rendered string, codeBlocks []markdown.CodeBlock, placeholders []markdownImagePlaceholder) (string, []markdown.CodeBlock) {
	if len(placeholders) == 0 {
		return rendered, codeBlocks
	}
	byToken := make(map[string][]string, len(placeholders))
	for _, placeholder := range placeholders {
		byToken[placeholder.token] = placeholder.lines
	}

	lines := strings.Split(rendered, "\n")
	result := make([]string, 0, len(lines))
	type lineShift struct {
		line  int
		delta int
	}
	var shifts []lineShift
	for lineIndex, line := range lines {
		token := strings.TrimSpace(ansi.Strip(line))
		replacement, ok := byToken[token]
		if !ok {
			result = append(result, line)
			continue
		}
		result = append(result, replacement...)
		shifts = append(shifts, lineShift{line: lineIndex, delta: len(replacement) - 1})
	}
	for i := range codeBlocks {
		// Compare against the pre-replacement line so later shifts don't
		// re-match against already-adjusted positions.
		orig := codeBlocks[i].Line
		for _, shift := range shifts {
			if shift.line < orig {
				codeBlocks[i].Line += shift.delta
			}
		}
	}
	return strings.Join(result, "\n"), codeBlocks
}

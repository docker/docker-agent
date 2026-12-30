package markdown

import (
	"slices"
	"strings"
)

// IncrementalRenderer is a markdown renderer specialized for streaming use:
// it remembers the most recently rendered "stable prefix" of the input and,
// when the next call extends that prefix, re-renders only the new trailing
// region instead of the whole document.
//
// A "stable prefix" here is the portion of the input ending at the last block
// boundary that the underlying FastRenderer is guaranteed to render the same
// way regardless of what comes after it: a blank line that lies outside any
// fenced code block and is not flanked by list or blockquote lines (those
// constructs absorb blank lines into a single block, so the surrounding
// content is not yet "frozen").
//
// The optimization is correct because the FastRenderer (and CommonMark in
// general) treats such blank lines as hard breaks between top-level blocks:
// rendering the document up to a stable boundary and rendering the rest
// independently produces the same output as rendering the full document,
// modulo the blank-line separator that joinPrefixAndTail re-inserts.
//
// IncrementalRenderer is not safe for concurrent use.
type IncrementalRenderer struct {
	width     int
	blankLine string

	// inputPrefix is the longest stable prefix of the most recent input that
	// ends at a block boundary. outputPrefix is its rendered counterpart.
	// Both are empty until the first successful incremental render.
	inputPrefix       string
	outputPrefix      string
	outputPrefixBuf   strings.Builder
	outputPrefixLines int

	// prefixRawClean is true when inputPrefix equals the raw unsanitized prefix
	// and contains no ESC, C1, or control bytes. When true, inputs extending
	// inputPrefix only need their trailing suffix sanitized.
	prefixRawClean bool

	// codeBlocksPrefix is the list of code blocks emitted while rendering the
	// cached prefix, with Line indices relative to outputPrefix.
	codeBlocksPrefix []CodeBlock

	// fallback is used for the actual rendering work; it is reused across calls
	// so its parser pool (and chroma caches) stay warm.
	fallback *FastRenderer

	// Options reapplied when width changes rebuild the fallback.
	hideCopyIcon bool
	allowSGR     bool
	workingDir   string
	showLinkURLs bool
}

func blankLineForWidth(width int) string {
	if width <= 0 {
		return ""
	}
	return strings.Repeat(" ", width)
}

// NewIncrementalRenderer creates a new incremental renderer with the given
// terminal width.
func NewIncrementalRenderer(width int) *IncrementalRenderer {
	return &IncrementalRenderer{
		width:     width,
		blankLine: blankLineForWidth(width),
		fallback:  NewFastRenderer(width),
	}
}

// Render produces styled terminal output for input. When successive calls pass
// inputs that share a long common prefix (the streaming case), only the suffix
// is parsed and rendered; the rest is served from the cached output.
func (r *IncrementalRenderer) Render(input string) (string, error) {
	out, _, err := r.RenderWithCodeBlocks(input)
	return out, err
}

// RenderedParts exposes the reusable rendered block prefix separately from the
// still-mutable trailing block. Consumers that retain lines can splice only
// MutableTail while StablePrefix grows monotonically during streaming.
type RenderedParts struct {
	StablePrefix string
	MutableTail  string
	CodeBlocks   []CodeBlock
}

// RenderParts renders input without concatenating the stable rendered prefix
// to the mutable tail. This avoids rescanning/copying an ever-growing ANSI
// string in viewport-oriented consumers.
func (r *IncrementalRenderer) RenderParts(input string) (RenderedParts, error) {
	stable, tail, blocks, err := r.renderParts(input)
	return RenderedParts{StablePrefix: stable, MutableTail: tail, CodeBlocks: blocks}, err
}

// RenderWithCodeBlocks behaves like Render but additionally returns the list
// of fenced code blocks in the rendered output. Each entry's Line is the
// 0-indexed line within the returned string where the block's copy label is
// drawn.
func (r *IncrementalRenderer) RenderWithCodeBlocks(input string) (string, []CodeBlock, error) {
	stable, tail, blocks, err := r.renderParts(input)
	if err != nil {
		return "", nil, err
	}
	return r.joinPrefixAndTail(stable, tail), blocks, nil
}

func (r *IncrementalRenderer) renderParts(input string) (string, string, []CodeBlock, error) {
	if input == "" {
		r.Reset()
		return "", "", nil, nil
	}

	var tail string
	var sanitizedInput string
	tailClean := false
	usedFastSanitize := false

	if r.prefixRawClean && r.inputPrefix != "" {
		if rawTail, ok := strings.CutPrefix(input, r.inputPrefix); ok {
			// inputPrefix is valid UTF-8 ending at '\n' with no ESC/C1/control bytes,
			// so sanitizing the suffix alone is identical to sanitizing the full input.
			tail, tailClean = sanitizeForTerminalChecked(rawTail, r.allowSGR)
			usedFastSanitize = true
		}
	}
	if !usedFastSanitize {
		// Sanitize before choosing boundaries: a control string can span a blank
		// line, and fragments sanitized separately would expose its payload.
		var inputClean bool
		sanitizedInput, inputClean = sanitizeForTerminalChecked(input, r.allowSGR)
		if r.inputPrefix == "" {
			return r.fullRenderParts(sanitizedInput, inputClean)
		}
		var ok bool
		tail, ok = strings.CutPrefix(sanitizedInput, r.inputPrefix)
		if !ok {
			return r.fullRenderParts(sanitizedInput, inputClean)
		}
		tailClean = inputClean
	}

	origPrefix := r.inputPrefix
	fullFallback := func() (string, string, []CodeBlock, error) {
		if usedFastSanitize {
			return r.fullRenderParts(origPrefix+tail, tailClean)
		}
		return r.fullRenderParts(sanitizedInput, tailClean)
	}

	// Locate a fresh stable boundary anywhere up to the end of the current
	// input. We always re-render from the previous boundary onward to keep the
	// implementation simple and correctness-preserving: the previously emitted
	// tail may have been an unfinished paragraph that should now be part of a
	// completed block.
	boundary := stableBoundary(tail)
	if boundary <= 0 {
		// No new block boundary in the tail yet — render only the tail and
		// concatenate. Cached prefix is unchanged.
		renderedTail, tailBlocks, err := r.fallback.RenderWithCodeBlocks(tail)
		if err != nil {
			return fullFallback()
		}
		return r.outputPrefix, renderedTail, r.mergeCodeBlocks(r.outputPrefix != "", r.outputPrefixLines, r.codeBlocksPrefix, tailBlocks), nil
	}

	// We have a new boundary inside the tail. Render the new stable region
	// (inputPrefix + tail[:boundary]) once, append it to the cache, then render
	// the new tail.
	newStableTail := tail[:boundary]
	renderedStableTail, stableBlocks, err := r.fallback.RenderWithCodeBlocks(newStableTail)
	if err != nil {
		return fullFallback()
	}
	newBlocks := r.mergeCodeBlocks(r.outputPrefix != "", r.outputPrefixLines, r.codeBlocksPrefix, stableBlocks)

	rest := tail[boundary:]
	var renderedRest string
	var restBlocks []CodeBlock
	if rest != "" {
		renderedRest, restBlocks, err = r.fallback.RenderWithCodeBlocks(rest)
		if err != nil {
			return fullFallback()
		}
	}

	switch {
	case usedFastSanitize && tailClean:
		r.inputPrefix = input[:len(r.inputPrefix)+boundary]
	case !usedFastSanitize && tailClean:
		r.inputPrefix = sanitizedInput[:len(r.inputPrefix)+boundary]
		r.prefixRawClean = true
	default:
		r.inputPrefix += newStableTail
		r.prefixRawClean = false
	}
	r.appendOutputPrefix(renderedStableTail)
	r.codeBlocksPrefix = newBlocks

	if rest == "" {
		return r.outputPrefix, "", cloneCodeBlocks(r.codeBlocksPrefix), nil
	}
	return r.outputPrefix, renderedRest, r.mergeCodeBlocks(r.outputPrefix != "", r.outputPrefixLines, r.codeBlocksPrefix, restBlocks), nil
}

// SetWidth updates the renderer width. Width changes invalidate the cache
// because the rendered output is width-dependent.
func (r *IncrementalRenderer) SetWidth(width int) {
	if width == r.width {
		return
	}
	r.width = width
	r.blankLine = blankLineForWidth(width)
	r.fallback = NewFastRenderer(width)
	r.fallback.hideCopyIcon, r.fallback.allowSGR = r.hideCopyIcon, r.allowSGR
	r.fallback.workingDir, r.fallback.showLinkURLs = r.workingDir, r.showLinkURLs
	r.Reset()
}

// HideCopyIcon disables the per-code-block copy affordance and returns r.
func (r *IncrementalRenderer) HideCopyIcon() *IncrementalRenderer {
	r.hideCopyIcon = true
	r.fallback.HideCopyIcon()
	r.Reset()
	return r
}

// AllowSGR keeps SGR styling embedded in trusted input and returns r.
func (r *IncrementalRenderer) AllowSGR() *IncrementalRenderer {
	r.allowSGR = true
	r.fallback.AllowSGR()
	r.Reset()
	return r
}

// WithWorkingDir sets the base directory used to resolve relative file links
// into file:// OSC 8 hyperlinks and returns r.
func (r *IncrementalRenderer) WithWorkingDir(dir string) *IncrementalRenderer {
	if r.workingDir == dir {
		return r
	}
	r.workingDir = dir
	r.fallback.WithWorkingDir(dir)
	r.Reset()
	return r
}

// WithShowLinkURLs controls whether link targets are printed next to clickable
// Markdown links and returns r.
func (r *IncrementalRenderer) WithShowLinkURLs(show bool) *IncrementalRenderer {
	if r.showLinkURLs == show {
		return r
	}
	r.showLinkURLs = show
	r.fallback.WithShowLinkURLs(show)
	r.Reset()
	return r
}

// Reset drops the cached prefix without changing the width. Use when the
// underlying message is replaced by an unrelated new one.
func (r *IncrementalRenderer) Reset() {
	r.inputPrefix = ""
	r.outputPrefix = ""
	r.outputPrefixBuf.Reset()
	r.outputPrefixLines = 0
	r.prefixRawClean = false
	r.codeBlocksPrefix = nil
}

func (r *IncrementalRenderer) setOutputPrefix(rendered string) {
	r.outputPrefixBuf.Reset()
	r.outputPrefixBuf.WriteString(rendered)
	r.outputPrefix = r.outputPrefixBuf.String()
	r.outputPrefixLines = strings.Count(rendered, "\n")
}

func (r *IncrementalRenderer) appendOutputPrefix(renderedTail string) {
	if renderedTail == "" {
		return
	}
	if r.outputPrefixBuf.Len() == 0 {
		r.outputPrefixBuf.WriteString(renderedTail)
		r.outputPrefixLines = strings.Count(renderedTail, "\n")
	} else {
		r.outputPrefixBuf.WriteByte('\n')
		if r.width > 0 {
			r.outputPrefixBuf.WriteString(r.blankLine)
		}
		r.outputPrefixBuf.WriteByte('\n')
		r.outputPrefixBuf.WriteString(renderedTail)
		r.outputPrefixLines += joinSeparatorLines + strings.Count(renderedTail, "\n")
	}
	r.outputPrefix = r.outputPrefixBuf.String()
}

func (r *IncrementalRenderer) fullRenderParts(input string, inputClean bool) (string, string, []CodeBlock, error) {
	boundary := stableBoundary(input)
	if boundary <= 0 {
		out, blocks, err := r.fallback.RenderWithCodeBlocks(input)
		if err != nil {
			return "", "", nil, err
		}
		r.Reset()
		return "", out, blocks, nil
	}

	prefix := input[:boundary]
	rest := input[boundary:]
	renderedPrefix, prefixBlocks, err := r.fallback.RenderWithCodeBlocks(prefix)
	if err != nil {
		return "", "", nil, err
	}
	if rest == "" {
		r.inputPrefix = prefix
		r.setOutputPrefix(renderedPrefix)
		r.prefixRawClean = inputClean
		r.codeBlocksPrefix = prefixBlocks
		return r.outputPrefix, "", cloneCodeBlocks(prefixBlocks), nil
	}
	renderedRest, restBlocks, err := r.fallback.RenderWithCodeBlocks(rest)
	if err != nil {
		return "", "", nil, err
	}
	r.inputPrefix = prefix
	r.setOutputPrefix(renderedPrefix)
	r.prefixRawClean = inputClean
	r.codeBlocksPrefix = prefixBlocks
	return r.outputPrefix, renderedRest, r.mergeCodeBlocks(r.outputPrefix != "", r.outputPrefixLines, prefixBlocks, restBlocks), nil
}

// joinPrefixAndTail concatenates a previously rendered prefix and a freshly
// rendered tail to form the equivalent of a single-shot render of
// prefix-content + "\n\n" + tail-content.
//
// Two FastRenderer details drive the body of this function:
//
//  1. FastRenderer trims trailing newlines from its output, so each piece
//     ends mid-line and we have to reintroduce a separator newline.
//  2. FastRenderer's finalizeOutput pads every line (including blank ones) to
//     `width` with spaces. The blank line we insert between the two pieces
//     therefore needs the same padding to be byte-identical to a full render.
//
// If either of those FastRenderer behaviours changes in the future, the
// IncrementalRendererMatchesFullRender* tests will fail and pinpoint this
// function as the place to update.
func (r *IncrementalRenderer) joinPrefixAndTail(prefix, tail string) string {
	if prefix == "" {
		return tail
	}
	if tail == "" {
		return prefix
	}
	if r.width <= 0 {
		return prefix + "\n\n" + tail
	}
	var b strings.Builder
	b.Grow(len(prefix) + len(tail) + r.width + 2)
	b.WriteString(prefix)
	b.WriteByte('\n')
	b.WriteString(r.blankLine)
	b.WriteByte('\n')
	b.WriteString(tail)
	return b.String()
}

// joinSeparatorLines is the number of extra rendered lines that
// joinPrefixAndTail inserts between the prefix output and the tail output:
// one to terminate the prefix's final (untrailing-newlined) line, and one
// blank-padded separator line. Keep this in sync with joinPrefixAndTail.
const joinSeparatorLines = 2

// mergeCodeBlocks returns the union of code blocks from a cached prefix output
// and a freshly rendered tail. Tail block line indices are shifted past the
// prefix's lines and the separator that joinPrefixAndTail inserts.
func (r *IncrementalRenderer) mergeCodeBlocks(hasPrefix bool, prefixLines int, prefixBlocks, tailBlocks []CodeBlock) []CodeBlock {
	if len(prefixBlocks) == 0 && len(tailBlocks) == 0 {
		return nil
	}
	out := make([]CodeBlock, 0, len(prefixBlocks)+len(tailBlocks))
	out = append(out, prefixBlocks...)
	if len(tailBlocks) == 0 {
		return out
	}
	offset := 0
	if hasPrefix {
		offset = prefixLines + joinSeparatorLines
	}
	for _, b := range tailBlocks {
		out = append(out, CodeBlock{Content: b.Content, Line: b.Line + offset})
	}
	return out
}

func cloneCodeBlocks(in []CodeBlock) []CodeBlock {
	if len(in) == 0 {
		return nil
	}
	out := slices.Clip(slices.Clone(in))
	return out
}

// stableBoundary returns the byte index just after the last "safe" block
// boundary in input, or 0 if no safe boundary exists. A safe boundary is a
// blank line that the FastRenderer treats as a hard break between top-level
// blocks: it must lie outside any fenced code block AND the lines immediately
// surrounding it must not be "blank-line tolerant" constructs (lists,
// blockquotes) where the parser keeps absorbing lines across the blank.
//
// The returned index satisfies input[:boundary] ends with a newline and a
// blank line, and input[boundary:] starts a fresh top-level block.
func stableBoundary(input string) int {
	if input == "" {
		return 0
	}

	// classifyFenceLines and classifyListLikeLines emit one entry per logical
	// line, including a final trailing line if input does not end with '\n'.
	// They therefore have either len(lineEnds) or len(lineEnds)+1 entries; the
	// loop below only indexes positions in [0, len(lineEnds)+1), which is
	// always within bounds, but we still guard each access defensively to keep
	// the function robust against future refactors of the helpers.
	inFence, listFence := classifyFenceLines(input)
	isListLike := classifyListLikeLines(input, inFence)

	lineEnds := make([]int, 0, 64)
	for i := range len(input) {
		if input[i] == '\n' {
			lineEnds = append(lineEnds, i)
		}
	}

	// Walk newlines from the end backwards looking for a blank line (two
	// consecutive '\n' bytes) that isn't inside a fence and whose neighbours
	// are not list/blockquote lines (which would absorb the blank).
	for k := len(lineEnds) - 1; k > 0; k-- {
		i := lineEnds[k]
		if input[i-1] != '\n' {
			continue
		}
		// List-owned and empty fences need their surrounding spacing intact.
		if inFenceAt(inFence, k) || inFenceAt(listFence, k-1) {
			continue
		}
		boundary := i + 1
		if boundary >= len(input) {
			continue
		}
		if inFenceAt(inFence, k+1) {
			continue
		}
		if listLikeAt(isListLike, k-1) || listLikeAt(isListLike, k+1) {
			continue
		}
		return boundary
	}
	return 0
}

func inFenceAt(inFence []bool, k int) bool {
	return k >= 0 && k < len(inFence) && inFence[k]
}

func listLikeAt(isListLike []bool, k int) bool {
	return k >= 0 && k < len(isListLike) && isListLike[k]
}

// classifyListLikeLines marks every line that looks like the start of a list
// item, an ordered-list continuation, an indented continuation of a list
// item, or a blockquote. The FastRenderer absorbs blank lines between such
// lines into a single block, so they are not safe split points.
func classifyListLikeLines(input string, inFence []bool) []bool {
	var lines []bool
	lineStart := 0
	idx := 0
	for i := 0; i <= len(input); i++ {
		if i < len(input) && input[i] != '\n' {
			continue
		}
		line := input[lineStart:i]
		listLike := false
		if idx < len(inFence) && !inFence[idx] {
			trimmed := strings.TrimLeft(line, " \t")
			switch {
			case strings.HasPrefix(trimmed, ">"):
				listLike = true
			case isListStart(trimmed):
				listLike = true
			case line != "" && (line[0] == ' ' || line[0] == '\t'):
				// Indented non-empty line: could be a list-item continuation. We
				// can't be sure without the surrounding context, so treat it as
				// list-like to stay on the safe side.
				listLike = trimmed != ""
			}
		}
		lines = append(lines, listLike)
		lineStart = i + 1
		idx++
	}
	return lines
}

// classifyFenceLines marks fenced lines and those unsafe to split after.
func classifyFenceLines(input string) ([]bool, []bool) {
	var lines, listLines []bool
	openFence := ""
	listWidth, fenceListWidth, fenceIndent := 0, 0, 0
	fenceInList, blankInList, fenceHasContent := false, false, false
	lineStart := 0
	for i := 0; i <= len(input); i++ {
		if i < len(input) && input[i] != '\n' {
			continue
		}
		line := input[lineStart:i]
		trimmed := strings.TrimLeft(line, " \t")
		if openFence != "" {
			lines = append(lines, true)
			listLines = append(listLines, fenceInList || !fenceHasContent)
			if closingFence(removeIndentation(line, fenceListWidth), openFence, fenceIndent) {
				openFence = ""
			} else if line != "" {
				fenceHasContent = true
			}
		} else {
			if blankInList && len(line) == len(trimmed) && !isListStart(trimmed) {
				listWidth = 0
			}
			fence, _ := openingFence(trimmed)
			lines = append(lines, fence != "")
			fenceInList = fence != "" && listWidth > 0
			listLines = append(listLines, fenceInList)
			openFence = fence
			fenceHasContent = false
			switch {
			case fence != "":
				indent := indentationWidth(line[:len(line)-len(trimmed)])
				fenceListWidth = min(listWidth, indent)
				fenceIndent = indent - fenceListWidth
			case isListStart(trimmed):
				listWidth = listSourceWidth(line)
			case strings.TrimSpace(line) != "" && !strings.HasPrefix(trimmed, ">"):
				listWidth = 0
			}
			blankInList = strings.TrimSpace(line) == "" && listWidth > 0
		}
		lineStart = i + 1
	}
	return lines, listLines
}

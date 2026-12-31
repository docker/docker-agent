package markdown

import (
	"strings"
	"sync"

	"charm.land/lipgloss/v2"
	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/lexers"

	"github.com/docker/docker-agent/pkg/concurrent"
	"github.com/docker/docker-agent/pkg/lrucache"
)

// openingFence returns the complete run of fence characters and its info string.
func openingFence(line string) (string, string) {
	line = strings.TrimSpace(line)
	if len(line) < 3 || (line[0] != '`' && line[0] != '~') {
		return "", ""
	}
	i := 0
	for i < len(line) && line[i] == line[0] {
		i++
	}
	if i < 3 {
		return "", ""
	}
	return line[:i], strings.TrimSpace(line[i:])
}

func closingFence(line, fence string, openerIndent int) bool {
	trimmed := strings.TrimLeft(line, " \t")
	// Keep permissive deeply-indented openers usable without closing on deeper code.
	if indentationWidth(line[:len(line)-len(trimmed)]) >= max(4, openerIndent+1) {
		return false
	}
	line = strings.TrimSpace(trimmed)
	rest, ok := strings.CutPrefix(line, fence)
	if !ok {
		return false
	}
	return strings.TrimSpace(strings.TrimLeft(rest, string(fence[0]))) == ""
}

// writeCodeSegmentsWithAutoLinks detects URLs in a code segment and wraps them
// in OSC 8 hyperlink sequences so they become clickable in the TUI.
// OSC 8 open/close are written directly to lineBuilder (not measured by writeSegment),
// and finalizeOutput in Render() ensures sequences survive line wrapping.
func writeCodeSegmentsWithAutoLinks(segment string, style ansiStyle, lineBuilder *strings.Builder, writeSegment func(string, ansiStyle)) {
	for segment != "" {
		idx := findFirstURL(segment)
		if idx < 0 {
			writeSegment(segment, style)
			return
		}
		if idx > 0 {
			writeSegment(segment[:idx], style)
		}
		urlLen := findURLEnd(segment[idx:])
		url := segment[idx : idx+urlLen]
		writeHyperlinkStart(lineBuilder, url)
		writeSegment(url, style)
		writeHyperlinkEnd(lineBuilder)
		segment = segment[idx+urlLen:]
	}
}

type token struct {
	text  string
	style ansiStyle
}

// syntaxCacheKey builds a cache key for syntax highlighting results.
type syntaxCacheKey struct {
	lang string
	code string
}

var (
	lexerCache concurrent.Map[string, chroma.Lexer]

	// Cache for chroma token type to ansiStyle conversion (with code bg)
	chromaStyleCache concurrent.Map[chroma.TokenType, ansiStyle]

	// Cache for syntax highlighting results to avoid re-tokenizing unchanged code blocks.
	// Uses an LRU cache bounded to 128 entries to prevent unbounded memory growth
	// in long-running TUI sessions with many unique code blocks. The mutex is a
	// regular Mutex (not RWMutex) because LRU.Get mutates the recency list.
	syntaxHighlightCache   = lrucache.New[syntaxCacheKey, []token](syntaxHighlightCacheSize)
	syntaxHighlightCacheMu sync.Mutex
)

const (
	// syntaxHighlightCacheSize is the maximum number of syntax-highlighted code blocks
	// to keep in cache. This bounds memory usage while retaining recently viewed blocks.
	syntaxHighlightCacheSize = 128
)

func syntaxHighlight(code, lang string, st *cachedStyles) []token {
	cacheKey := syntaxCacheKey{lang: lang, code: code}

	syntaxHighlightCacheMu.Lock()
	if cached, ok := syntaxHighlightCache.Get(cacheKey); ok {
		syntaxHighlightCacheMu.Unlock()
		return cached
	}
	syntaxHighlightCacheMu.Unlock()

	tokens := doSyntaxHighlight(code, lang, st)

	syntaxHighlightCacheMu.Lock()
	defer syntaxHighlightCacheMu.Unlock()
	syntaxHighlightCache.Put(cacheKey, tokens)

	return tokens
}

// doSyntaxHighlight performs the actual syntax highlighting without caching.
func doSyntaxHighlight(code, lang string, st *cachedStyles) []token {
	lexer := getLexer(lang)
	// Lexers would split trusted SGR across tokens; its styling replaces highlighting.
	if lexer == nil || strings.IndexByte(code, '\x1b') >= 0 {
		return []token{{text: code, style: getCodeStyle(chroma.None, st)}}
	}

	iterator, err := lexer.Tokenise(nil, code)
	if err != nil {
		return []token{{text: code, style: getCodeStyle(chroma.None, st)}}
	}

	chromaTokens := iterator.Tokens()
	tokens := make([]token, 0, len(chromaTokens))
	for _, tok := range chromaTokens {
		if tok.Value == "" {
			continue
		}
		tokens = append(tokens, token{
			text:  tok.Value,
			style: getCodeStyle(tok.Type, st),
		})
	}
	return tokens
}

// getLexer returns a cached chroma lexer for the given language, or nil if unknown.
func getLexer(lang string) chroma.Lexer {
	if lang == "" {
		return nil
	}

	if lexer, ok := lexerCache.Load(lang); ok {
		return lexer
	}

	lexer := lexers.Get(lang)
	if lexer == nil {
		lexer = lexers.Match("file." + lang)
	}
	if lexer == nil {
		return nil
	}

	lexer = chroma.Coalesce(lexer)
	lexerCache.Store(lang, lexer)
	return lexer
}

func getCodeStyle(tokenType chroma.TokenType, st *cachedStyles) ansiStyle {
	if style, ok := chromaStyleCache.Load(tokenType); ok {
		return style
	}

	// Build lipgloss style with code background inherited
	lipStyle := chromaToLipgloss(tokenType, st.chromaStyle).Inherit(st.styleCodeBg)
	style := buildAnsiStyle(lipStyle)

	chromaStyleCache.Store(tokenType, style)
	return style
}

func chromaToLipgloss(tokenType chroma.TokenType, style *chroma.Style) lipgloss.Style {
	entry := style.Get(tokenType)
	lipStyle := lipgloss.NewStyle()

	if entry.Colour.IsSet() {
		lipStyle = lipStyle.Foreground(lipgloss.Color(entry.Colour.String()))
	}
	if entry.Bold == chroma.Yes {
		lipStyle = lipStyle.Bold(true)
	}
	if entry.Italic == chroma.Yes {
		lipStyle = lipStyle.Italic(true)
	}
	if entry.Underline == chroma.Yes {
		lipStyle = lipStyle.Underline(true)
	}

	return lipStyle
}

package treesitter

import (
	"bytes"
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/docker/docker-agent/pkg/rag/chunk"
)

// DocumentProcessor uses Go's AST parser to extract top-level functions and
// methods as semantically aligned chunks while respecting the chunk size budget.
type DocumentProcessor struct {
	chunkSize    int
	chunkOverlap int
	textFallback *chunk.TextDocumentProcessor
}

// NewDocumentProcessor creates a new AST-aware document processor for Go files,
// falling back to text chunking for unsupported file types.
func NewDocumentProcessor(chunkSize, chunkOverlap int, respectWordBoundaries bool) *DocumentProcessor {
	return &DocumentProcessor{
		chunkSize:    chunkSize,
		chunkOverlap: chunkOverlap,
		textFallback: chunk.NewTextDocumentProcessor(chunkSize, chunkOverlap, respectWordBoundaries),
	}
}

type parsedFunction struct {
	decl      *ast.FuncDecl
	startByte int
	funcStart int
	funcEnd   int
	startLine int
	endLine   int
}

// Process implements chunk.DocumentProcessor.
func (p *DocumentProcessor) Process(ctx context.Context, path string, content []byte) ([]chunk.Chunk, error) {
	slog.DebugContext(ctx, "[TreeSitter] Starting to process file",
		"path", path,
		"content_size", len(content),
		"chunk_size", p.chunkSize,
		"chunk_overlap", p.chunkOverlap)

	ext := strings.ToLower(filepath.Ext(path))
	if ext != ".go" {
		slog.DebugContext(ctx, "[TreeSitter] Unsupported file extension, falling back to text chunking",
			"path", path,
			"extension", ext)
		return p.textFallback.Process(ctx, path, content)
	}

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, content, parser.ParseComments)
	if err != nil || file == nil {
		slog.DebugContext(ctx, "[TreeSitter] Parsing failed, falling back to text chunking",
			"path", path,
			"error", err)
		return p.textFallback.Process(ctx, path, content)
	}

	funcDecls := extractGoFunctions(fset, file, content)
	slog.DebugContext(ctx, "[TreeSitter] Extracted function nodes from syntax tree",
		"path", path,
		"function_count", len(funcDecls))

	if len(funcDecls) == 0 {
		slog.DebugContext(ctx, "[TreeSitter] No function nodes found, falling back to text chunking",
			"path", path)
		return p.textFallback.Process(ctx, path, content)
	}

	packageName := ""
	if file.Name != nil {
		packageName = file.Name.Name
	}
	if packageName == "" {
		packageName = scanPackageName(content)
	}

	text := string(content)
	var chunksOut []chunk.Chunk
	index := 0

	var buf strings.Builder
	currentLen := 0
	var chunkFunctions []functionMetadata

	flush := func() {
		if buf.Len() == 0 {
			return
		}
		c := strings.TrimSpace(buf.String())
		if c == "" {
			buf.Reset()
			currentLen = 0
			return
		}
		chunksOut = append(chunksOut, chunk.Chunk{
			Index:    index,
			Content:  c,
			Metadata: buildChunkMetadata(chunkFunctions),
		})
		index++
		buf.Reset()
		currentLen = 0
		chunkFunctions = nil
	}

	for _, fn := range funcDecls {
		if fn.startByte < 0 || fn.funcEnd <= fn.startByte || fn.funcEnd > len(text) {
			continue
		}

		fnText := strings.TrimSpace(text[fn.startByte:fn.funcEnd])
		if fnText == "" {
			continue
		}

		fnLen := utf8.RuneCountInString(fnText)
		docText := ""
		if fn.startByte < fn.funcStart && fn.funcStart <= len(content) {
			docText = string(content[fn.startByte:fn.funcStart])
		}

		// Keep oversized functions intact in a dedicated chunk.
		if p.chunkSize > 0 && fnLen > p.chunkSize {
			flush()
			meta := buildFunctionMetadata(fset, fn, content, packageName, docText)
			chunksOut = append(chunksOut, chunk.Chunk{
				Index:    index,
				Content:  fnText,
				Metadata: buildChunkMetadata([]functionMetadata{meta}),
			})
			index++
			continue
		}

		if p.chunkSize > 0 && currentLen > 0 && currentLen+fnLen > p.chunkSize {
			flush()
		}

		if buf.Len() > 0 {
			buf.WriteString("\n\n")
		}
		buf.WriteString(fnText)
		currentLen += fnLen
		chunkFunctions = append(chunkFunctions, buildFunctionMetadata(fset, fn, content, packageName, docText))
	}

	flush()

	if len(chunksOut) == 0 {
		slog.DebugContext(ctx, "[TreeSitter] No chunks produced after processing, falling back to text chunking",
			"path", path)
		return p.textFallback.Process(ctx, path, content)
	}

	return chunksOut, nil
}

func extractGoFunctions(fset *token.FileSet, file *ast.File, content []byte) []parsedFunction {
	var allComments []*ast.Comment
	for _, group := range file.Comments {
		allComments = append(allComments, group.List...)
	}

	prevDeclEnd := 0
	if file.Name != nil {
		prevDeclEnd = fset.PositionFor(file.Name.End(), false).Offset
	}

	var result []parsedFunction
	commentIdx := 0
	for _, decl := range file.Decls {
		declStart := fset.PositionFor(decl.Pos(), false).Offset
		declEnd := fset.PositionFor(decl.End(), false).Offset

		if fn, ok := decl.(*ast.FuncDecl); ok {
			for commentIdx < len(allComments) && commentEndOffset(fset, allComments[commentIdx], content) <= prevDeclEnd {
				commentIdx++
			}
			var preceding []*ast.Comment
			scan := commentIdx
			for scan < len(allComments) {
				cEnd := commentEndOffset(fset, allComments[scan], content)
				if cEnd > declStart {
					break
				}
				if fset.PositionFor(allComments[scan].Pos(), false).Offset >= prevDeclEnd {
					preceding = append(preceding, allComments[scan])
				}
				scan++
			}
			commentIdx = scan

			startByte := findPrecedingCommentStart(fset, preceding, declStart, content)
			endLine := fset.PositionFor(fn.End(), false).Line
			if fn.End() > fn.Pos() {
				endLine = fset.PositionFor(fn.End()-1, false).Line
			}
			result = append(result, parsedFunction{
				decl:      fn,
				startByte: startByte,
				funcStart: declStart,
				funcEnd:   declEnd,
				startLine: fset.PositionFor(fn.Pos(), false).Line,
				endLine:   endLine,
			})
		}

		if declEnd > prevDeclEnd {
			prevDeclEnd = declEnd
		}
	}

	return result
}

func findPrecedingCommentStart(fset *token.FileSet, comments []*ast.Comment, funcStart int, content []byte) int {
	startByte := funcStart
	nextStart := funcStart
	for _, c := range slices.Backward(comments) {
		cStart := fset.PositionFor(c.Pos(), false).Offset
		cEnd := commentEndOffset(fset, c, content)
		if cEnd > nextStart || cEnd > len(content) {
			break
		}
		// Match godoc adjacency: more than one blank line (>2 newlines) detaches the comment.
		if bytes.Count(content[cEnd:nextStart], []byte{'\n'}) > 2 {
			break
		}
		startByte = cStart
		nextStart = cStart
	}
	return startByte
}

// commentEndOffset returns the physical end byte offset of c in content.
// ast.Comment.End() uses len(c.Text) after go/scanner strips '\r', which
// undercounts CRLF multi-line block comments.
func commentEndOffset(fset *token.FileSet, c *ast.Comment, content []byte) int {
	cStart := fset.PositionFor(c.Pos(), false).Offset
	if cStart >= 0 && cStart < len(content) {
		if strings.HasPrefix(c.Text, "/*") && cStart+2 <= len(content) {
			if idx := bytes.Index(content[cStart+2:], []byte("*/")); idx >= 0 {
				return cStart + 2 + idx + 2
			}
		} else if strings.HasPrefix(c.Text, "//") {
			if idx := bytes.IndexByte(content[cStart:], '\n'); idx >= 0 {
				return cStart + idx
			}
			return len(content)
		}
	}
	return fset.PositionFor(c.End(), false).Offset
}

type functionMetadata struct {
	Name      string
	Kind      string
	Receiver  string
	Signature string
	Doc       string
	Package   string
	StartLine int
	EndLine   int
}

func buildChunkMetadata(functions []functionMetadata) map[string]string {
	if len(functions) == 0 {
		return nil
	}

	meta := make(map[string]string, 10)
	meta["symbol_count"] = strconv.Itoa(len(functions))

	primary := functions[0]
	if primary.Name != "" {
		meta["symbol_name"] = primary.Name
	}
	if primary.Kind != "" {
		meta["symbol_kind"] = primary.Kind
	}
	if primary.Receiver != "" {
		meta["receiver"] = primary.Receiver
	}
	if primary.Signature != "" {
		meta["signature"] = primary.Signature
	}
	if primary.Doc != "" {
		meta["doc"] = primary.Doc
	}
	if primary.Package != "" {
		meta["package"] = primary.Package
	}
	if primary.StartLine > 0 {
		meta["start_line"] = strconv.Itoa(primary.StartLine)
	}
	if primary.EndLine > 0 {
		meta["end_line"] = strconv.Itoa(primary.EndLine)
	}

	if len(functions) > 1 {
		names := make([]string, 0, len(functions)-1)
		for _, fn := range functions[1:] {
			if fn.Name != "" {
				names = append(names, fn.Name)
			}
		}
		if len(names) > 0 {
			meta["additional_symbols"] = strings.Join(names, ", ")
		}
	}

	return meta
}

func buildFunctionMetadata(fset *token.FileSet, fn parsedFunction, content []byte, pkgName, docText string) functionMetadata {
	kind := "function"
	receiver := ""
	if fn.decl.Recv != nil {
		kind = "method"
		rStart := fset.PositionFor(fn.decl.Recv.Pos(), false).Offset
		rEnd := fset.PositionFor(fn.decl.Recv.End(), false).Offset
		if rStart >= 0 && rEnd <= len(content) && rEnd > rStart {
			receiver = strings.TrimSpace(string(content[rStart:rEnd]))
		}
	}

	name := ""
	if fn.decl.Name != nil {
		name = fn.decl.Name.Name
	}

	return functionMetadata{
		Name:      name,
		Kind:      kind,
		Receiver:  receiver,
		Signature: buildGoSignature(content, fn.funcStart, fn.funcEnd),
		Doc:       truncateMetadataValue(strings.TrimSpace(docText), 400),
		Package:   pkgName,
		StartLine: fn.startLine,
		EndLine:   fn.endLine,
	}
}

func buildGoSignature(content []byte, startByte, endByte int) string {
	if startByte < 0 || endByte <= startByte || endByte > len(content) {
		return ""
	}

	text := strings.TrimSpace(string(content[startByte:endByte]))
	if text == "" {
		return ""
	}

	if sig, _, ok := strings.Cut(text, "{"); ok {
		text = strings.TrimSpace(sig)
	}
	if firstLine, _, ok := strings.Cut(text, "\n"); ok {
		text = strings.TrimSpace(firstLine)
	}

	return truncateMetadataValue(text, 240)
}

func truncateMetadataValue(value string, limit int) string {
	if limit <= 0 {
		return value
	}
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit]) + "…"
}

// scanPackageName returns the package name found by scanning content line by
// line, or "" when there is no package clause.
func scanPackageName(content []byte) string {
	for len(content) > 0 {
		line := content
		if i := bytes.IndexByte(content, '\n'); i >= 0 {
			line, content = content[:i], content[i+1:]
		} else {
			content = nil
		}
		if after, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("package ")); ok {
			return string(bytes.TrimSpace(after))
		}
	}
	return ""
}

package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func makeOpenAIRegistrationsLazy(dir string) error {
	packages := []string{".", "live", "realtime", "responses", "shared"}
	variants := make(map[string]map[string]bool)
	for _, pkg := range packages {
		variants[pkg] = make(map[string]bool)
	}
	for _, pkg := range packages {
		files, err := filepath.Glob(filepath.Join(dir, pkg, "*.go"))
		if err != nil {
			return err
		}
		for _, path := range files {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			if err := rewriteOpenAIRegistrations(path, pkg, variants); err != nil {
				return err
			}
		}
	}
	// Reverse markers preserve decoder state without linking a variant back to its union.
	for _, pkg := range packages {
		name := pkg
		if pkg == "." {
			name = "openai"
		}
		var src bytes.Buffer
		fmt.Fprintf(&src, "package %s\n\n", name)
		for _, typ := range slices.Sorted(maps.Keys(variants[pkg])) {
			fmt.Fprintf(&src, "func (*%s) APIJSONUnionVariant() {}\n", typ)
		}
		if err := os.WriteFile(filepath.Join(dir, pkg, "wasmsmall_variants.go"), src.Bytes(), 0o600); err != nil {
			return err
		}
	}
	return patchOpenAIDecoder(filepath.Join(dir, "internal", "apijson"))
}

func rewriteOpenAIRegistrations(path, pkg string, variants map[string]map[string]bool) error {
	src, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
	if err != nil {
		return err
	}
	unions := requestUnions(file)
	text := func(expr ast.Node) string {
		return string(src[fset.Position(expr.Pos()).Offset:fset.Position(expr.End()).Offset])
	}
	var updated bytes.Buffer
	pos := 0
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Name.Name != "init" || fn.Body == nil {
			continue
		}
		body := text(fn.Body)
		if !strings.Contains(body, "apijson.RegisterUnion[") && !strings.Contains(body, "apijson.RegisterFieldValidator[") {
			continue
		}
		updated.Write(src[pos:fset.Position(fn.Pos()).Offset])
		if typ, args, ok := registration(fn); ok && unions[typ] {
			fmt.Fprintf(&updated, "func (*%s) APIJSONUnion() (string, []apijson.UnionVariant) {\nreturn %s, []apijson.UnionVariant{\n", typ, text(args[0]))
			for _, variant := range args[1:] {
				if !recordOpenAIVariant(variant, pkg, variants) {
					return fmt.Errorf("unexpected OpenAI union variant at %s", fset.Position(variant.Pos()))
				}
				fmt.Fprintf(&updated, "%s,\n", text(variant))
			}
			updated.WriteString("}\n}")
		} else if !writeOpenAIValidators(&updated, fn.Body.List, text) {
			return fmt.Errorf("unexpected OpenAI registration at %s", fset.Position(fn.Pos()))
		}
		pos = fset.Position(fn.End()).Offset
	}
	if pos == 0 {
		return nil
	}
	updated.Write(src[pos:])
	formatted, err := format.Source(updated.Bytes())
	if err != nil {
		return fmt.Errorf("format OpenAI registrations in %s: %w", path, err)
	}
	return os.WriteFile(path, formatted, 0o600)
}

func recordOpenAIVariant(expr ast.Expr, pkg string, variants map[string]map[string]bool) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return false
	}
	inst, ok := call.Fun.(*ast.IndexExpr)
	if !ok || !isAPIJSONFunction(inst.X, "Discriminator") {
		return false
	}
	var name string
	switch x := inst.Index.(type) {
	case *ast.Ident:
		name = x.Name
	case *ast.SelectorExpr:
		qualifier, ok := x.X.(*ast.Ident)
		if !ok {
			return false
		}
		pkg, name = qualifier.Name, x.Sel.Name
	default:
		return false
	}
	if variants[pkg] == nil {
		return false
	}
	variants[pkg][name] = true
	return true
}

func writeOpenAIValidators(out *bytes.Buffer, stmts []ast.Stmt, text func(ast.Node) string) bool {
	var typ string
	for _, stmt := range stmts {
		expr, ok := stmt.(*ast.ExprStmt)
		if !ok {
			return false
		}
		call, ok := expr.X.(*ast.CallExpr)
		if !ok || len(call.Args) < 2 {
			return false
		}
		inst, ok := call.Fun.(*ast.IndexExpr)
		if !ok || !isAPIJSONFunction(inst.X, "RegisterFieldValidator") {
			return false
		}
		id, ok := inst.Index.(*ast.Ident)
		if !ok || (typ != "" && typ != id.Name) {
			return false
		}
		if typ == "" {
			typ = id.Name
			fmt.Fprintf(out, "func (*%s) APIJSONValidators() []apijson.FieldValidator {\nreturn []apijson.FieldValidator{\n", typ)
		}
		fmt.Fprintf(out, "apijson.NewFieldValidator%s,\n", strings.TrimPrefix(text(call), "apijson.RegisterFieldValidator"))
	}
	if typ == "" {
		return false
	}
	out.WriteString("}\n}")
	return true
}

func isAPIJSONFunction(expr ast.Expr, name string) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "apijson"
}

package main

import (
	"bytes"
	"fmt"
	"go/ast"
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
	if err := patchOpenAIDecoder(filepath.Join(dir, "internal", "apijson")); err != nil {
		return err
	}
	if err := patchParamEncoder(dir); err != nil {
		return err
	}
	return patchOpenAIConstants(dir)
}

const openAIMarshalString = `func marshalString[T ~string, PT constant[T]](v T) ([]byte, error) {
	var zero T
	if v == zero {
		v = PT(&v).Default()
	}
	return shimjson.Marshal(string(v))
}`

const openAIMarshalStringShared = `func marshalString[T interface {
	~string
	Constant[T]
}](v T) ([]byte, error) {
	if v == "" {
		v = v.Default()
	}
	return shimjson.Marshal(string(v))
}`

func patchOpenAIConstants(dir string) error {
	return replaceOnce(
		filepath.Join(dir, "shared", "constant", "constants.go"),
		openAIMarshalString,
		openAIMarshalStringShared,
	)
}

func rewriteOpenAIRegistrations(path, pkg string, variants map[string]map[string]bool) error {
	src, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !bytes.Contains(src, []byte("init(")) {
		return nil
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
		// Every SDK init registers metadata. One left as is would stay linked.
		updated.Write(src[pos:fset.Position(fn.Pos()).Offset])
		if typ, args, ok := registration(fn); ok && unions[typ] {
			fmt.Fprintf(&updated, "func (*%s) APIJSONUnion() (string, []apijson.UnionVariant) {\n\treturn %s, []apijson.UnionVariant{\n", typ, text(args[0]))
			for _, variant := range args[1:] {
				if !recordOpenAIVariant(variant, pkg, variants) {
					return fmt.Errorf("unexpected OpenAI union variant at %s", fset.Position(variant.Pos()))
				}
				fmt.Fprintf(&updated, "\t\t%s,\n", text(variant))
			}
			updated.WriteString("\t}\n}")
		} else if !writeOpenAIValidators(&updated, fn.Body.List, text) {
			return fmt.Errorf("unexpected OpenAI init at %s", fset.Position(fn.Pos()))
		}
		pos = fset.Position(fn.End()).Offset
	}
	if pos == 0 {
		return nil
	}
	updated.Write(src[pos:])
	return os.WriteFile(path, updated.Bytes(), 0o600)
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
			fmt.Fprintf(out, "func (*%s) APIJSONValidators() []apijson.FieldValidator {\n\treturn []apijson.FieldValidator{\n", typ)
		}
		fmt.Fprintf(out, "\t\tapijson.NewFieldValidator%s,\n", strings.TrimPrefix(text(call), "apijson.RegisterFieldValidator"))
	}
	if typ == "" {
		return false
	}
	out.WriteString("\t}\n}")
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

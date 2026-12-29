package main

import (
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/dgageot/rubocop-go/cop"
	"github.com/dgageot/rubocop-go/prog"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"
)

type inMemoryPkgSpec struct {
	pkgPath  string
	files    []*ast.File
	replaced bool
}

type inMemoryLoader struct {
	fset     *token.FileSet
	specs    map[string]*inMemoryPkgSpec
	checked  map[string]*packages.Package
	checking map[string]bool
	fallback types.Importer
}

func (l *inMemoryLoader) Import(pkgPath string) (*types.Package, error) {
	if _, ok := l.specs[pkgPath]; ok {
		pkg, err := l.check(pkgPath)
		if err != nil {
			return nil, err
		}
		return pkg.Types, nil
	}
	return l.fallback.Import(pkgPath)
}

func (l *inMemoryLoader) check(pkgPath string) (*packages.Package, error) {
	if pkg, ok := l.checked[pkgPath]; ok {
		return pkg, nil
	}
	if l.checking[pkgPath] {
		return nil, fmt.Errorf("import cycle involving %q", pkgPath)
	}
	spec := l.specs[pkgPath]
	l.checking[pkgPath] = true
	defer delete(l.checking, pkgPath)

	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
		Instances:  make(map[*ast.Ident]types.Instance),
		Implicits:  make(map[ast.Node]types.Object),
		Scopes:     make(map[ast.Node]*types.Scope),
	}
	cfg := &types.Config{Importer: l}
	tpkg, err := cfg.Check(pkgPath, l.fset, spec.files, info)
	if err != nil {
		return nil, fmt.Errorf("type-checking %s: %w", pkgPath, err)
	}
	pkg := &packages.Package{
		ID:        pkgPath,
		Name:      tpkg.Name(),
		PkgPath:   pkgPath,
		Fset:      l.fset,
		Syntax:    spec.files,
		Types:     tpkg,
		TypesInfo: info,
	}
	l.checked[pkgPath] = pkg
	return pkg, nil
}

func parseTestGoMod(content string) (string, map[string]string) {
	modulePath := "example.test"
	replaces := make(map[string]string)
	for line := range strings.SplitSeq(content, "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "module "); ok {
			if fields := strings.Fields(rest); len(fields) > 0 {
				modulePath = fields[0]
			}
			continue
		}
		if rest, ok := strings.CutPrefix(line, "replace "); ok {
			left, right, ok := strings.Cut(rest, "=>")
			if !ok {
				continue
			}
			oldFields := strings.Fields(left)
			newFields := strings.Fields(right)
			if len(oldFields) > 0 && len(newFields) > 0 {
				replaces[oldFields[0]] = path.Clean(strings.TrimPrefix(newFields[0], "./"))
			}
		}
	}
	return modulePath, replaces
}

func resolveInMemoryPkgPath(dir, pkgName, modulePath string, replaces map[string]string) (string, bool) {
	for oldPath, targetDir := range replaces {
		if dir == targetDir {
			return oldPath, true
		}
		if rest, ok := strings.CutPrefix(dir, targetDir+"/"); ok {
			return oldPath + "/" + rest, true
		}
	}
	base := modulePath
	if dir != "." {
		base = modulePath + "/" + dir
	}
	if strings.HasSuffix(pkgName, "_test") {
		return base + "_test", false
	}
	return base, false
}

// loadProgramInMemory parses and type-checks fixture files in memory without
// running `go list` on fixture packages or building SSA/callgraph. Each call
// uses its own importer.Default() (which may still invoke `go list -export`
// on a cold cache for standard-library packages) so concurrent -race tests
// never share *types.Package state.
func loadProgramInMemory(t *testing.T, files map[string]string) *prog.Program {
	t.Helper()
	modulePath, replaces := parseTestGoMod(files["go.mod"])

	fset := token.NewFileSet()
	specs := make(map[string]*inMemoryPkgSpec)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if !strings.HasSuffix(name, ".go") {
			continue
		}
		rel := path.Clean(strings.ReplaceAll(name, "\\", "/"))
		file, err := parser.ParseFile(fset, "/fixture/"+rel, files[name], parser.ParseComments)
		require.NoError(t, err, "parsing %s", name)
		dir := path.Dir(rel)
		pkgPath, replaced := resolveInMemoryPkgPath(dir, file.Name.Name, modulePath, replaces)
		spec := specs[pkgPath]
		if spec == nil {
			spec = &inMemoryPkgSpec{pkgPath: pkgPath, replaced: replaced}
			specs[pkgPath] = spec
		}
		spec.files = append(spec.files, file)
	}

	loader := &inMemoryLoader{
		fset:     fset,
		specs:    specs,
		checked:  make(map[string]*packages.Package, len(specs)),
		checking: make(map[string]bool),
		fallback: importer.Default(),
	}

	var pkgs []*packages.Package
	for _, pkgPath := range slices.Sorted(maps.Keys(specs)) {
		if specs[pkgPath].replaced {
			continue
		}
		pkg, err := loader.check(pkgPath)
		require.NoError(t, err)
		pkgs = append(pkgs, pkg)
	}
	return &prog.Program{Fset: fset, Packages: pkgs}
}

func runProgramInMemory(t *testing.T, c prog.Cop, files map[string]string) []cop.Offense {
	t.Helper()
	program := loadProgramInMemory(t, files)
	pass := &prog.Pass{Cop: c, Program: program}
	c.Check(pass)
	return pass.Offenses()
}

func runChannelDirectionInMemory(t *testing.T, files map[string]string) []cop.Offense {
	t.Helper()
	program := loadProgramInMemory(t, files)
	pass := &prog.Pass{Cop: ChannelDirection, Program: program}
	analyzeChannelDirections(pass, program.Packages)
	return pass.Offenses()
}

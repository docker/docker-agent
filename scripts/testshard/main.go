package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
)

// Relative weights for the heaviest Windows test packages so LPT scheduling
// spreads them across distinct shards instead of clustering them.
var heavyPackageWeights = map[string]int{
	"./cmd/root":                     5,
	"./e2e/tui":                      5,
	"./pkg/runtime":                  5,
	"./lint":                         4,
	"./e2e":                          4,
	"./pkg/worktree":                 4,
	"./pkg/tui":                      4,
	"./pkg/acp":                      3,
	"./pkg/server":                   3,
	"./pkg/tools/mcp":                3,
	"./pkg/tools/builtin/shell":      3,
	"./pkg/tools/builtin/filesystem": 3,
	"./pkg/config":                   2,
	"./pkg/session":                  2,
	"./pkg/sandbox":                  2,
	"./pkg/a2a":                      2,
}

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout, os.Stderr, listPackages); err != nil {
		fmt.Fprintf(os.Stderr, "testshard: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, listFn func(context.Context) ([]string, error)) error {
	fs := flag.NewFlagSet("testshard", flag.ContinueOnError)
	fs.SetOutput(stderr)

	shard := fs.Int("shard", 1, "1-based shard index")
	total := fs.Int("total", 1, "total number of shards")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if *total < 1 {
		return fmt.Errorf("-total must be >= 1, got %d", *total)
	}
	if *shard < 1 || *shard > *total {
		return fmt.Errorf("-shard must be between 1 and %d, got %d", *total, *shard)
	}

	pkgs, err := listFn(ctx)
	if err != nil {
		return err
	}

	shards := partition(pkgs, *total, heavyPackageWeights)
	for _, pkg := range shards[*shard-1] {
		if _, err := fmt.Fprintln(stdout, pkg); err != nil {
			return fmt.Errorf("write shard output: %w", err)
		}
	}
	return nil
}

func listPackages(ctx context.Context) ([]string, error) {
	modOut, err := exec.CommandContext(ctx, "go", "list", "-m").Output()
	if err != nil {
		return nil, fmt.Errorf("go list -m: %w", err)
	}
	modulePath := strings.TrimSpace(string(modOut))
	if modulePath == "" {
		return nil, errors.New("go list -m returned empty module path")
	}

	listOut, err := exec.CommandContext(ctx, "go", "list", "./...").Output()
	if err != nil {
		return nil, fmt.Errorf("go list ./...: %w", err)
	}

	lines := strings.Split(string(listOut), "\n")
	pkgs := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		pkgs = append(pkgs, relativePackage(line, modulePath))
	}
	return pkgs, nil
}

func relativePackage(importPath, modulePath string) string {
	if importPath == modulePath {
		return "."
	}
	if rel, ok := strings.CutPrefix(importPath, modulePath+"/"); ok {
		return "./" + rel
	}
	return importPath
}

func packageWeight(pkg string, weights map[string]int) int {
	if w := weights[pkg]; w > 1 {
		return w
	}
	return 1
}

// partition distributes packages across total shards using greedy LPT
// scheduling (heaviest packages first, tie-broken by package count then shard
// index) and returns each shard sorted lexicographically.
func partition(packages []string, total int, weights map[string]int) [][]string {
	if total <= 0 {
		return nil
	}

	ordered := slices.Clone(packages)
	slices.SortFunc(ordered, func(a, b string) int {
		wa, wb := packageWeight(a, weights), packageWeight(b, weights)
		if wa != wb {
			return wb - wa
		}
		return strings.Compare(a, b)
	})

	shards := make([][]string, total)
	loads := make([]int, total)

	for _, pkg := range ordered {
		best := 0
		for i := 1; i < total; i++ {
			if loads[i] < loads[best] || (loads[i] == loads[best] && len(shards[i]) < len(shards[best])) {
				best = i
			}
		}
		shards[best] = append(shards[best], pkg)
		loads[best] += packageWeight(pkg, weights)
	}

	for i := range shards {
		slices.Sort(shards[i])
	}
	return shards
}

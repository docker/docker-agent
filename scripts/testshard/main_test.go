package main

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestRelativePackage(t *testing.T) {
	t.Parallel()

	const mod = "github.com/docker/docker-agent"
	tests := []struct {
		importPath string
		want       string
	}{
		{importPath: mod, want: "."},
		{importPath: mod + "/cmd/root", want: "./cmd/root"},
		{importPath: mod + "/pkg/tools/builtin/shell", want: "./pkg/tools/builtin/shell"},
		{importPath: "example.com/other/pkg", want: "example.com/other/pkg"},
	}

	for _, tc := range tests {
		if got := relativePackage(tc.importPath, mod); got != tc.want {
			t.Errorf("relativePackage(%q, %q) = %q, want %q", tc.importPath, mod, got, tc.want)
		}
	}
}

func TestPartitionInvariantsAndBalance(t *testing.T) {
	t.Parallel()

	pkgs := []string{
		".",
		"./cmd/root",
		"./e2e/tui",
		"./pkg/runtime",
		"./lint",
		"./e2e",
		"./pkg/worktree",
		"./pkg/tui",
		"./pkg/acp",
		"./pkg/server",
		"./pkg/tools/mcp",
		"./pkg/tools/builtin/shell",
		"./pkg/tools/builtin/filesystem",
		"./pkg/config",
		"./pkg/session",
		"./pkg/sandbox",
		"./pkg/a2a",
	}
	for i := range 30 {
		pkgs = append(pkgs, fmt.Sprintf("./pkg/small%02d", i))
	}

	for _, total := range []int{1, 3} {
		shards := partition(pkgs, total, heavyPackageWeights)
		if len(shards) != total {
			t.Fatalf("partition(total=%d) returned %d shards", total, len(shards))
		}

		// Union equals all packages and shards are pairwise disjoint.
		seen := make(map[string]int, len(pkgs))
		for shardIdx, shard := range shards {
			if !slices.IsSorted(shard) {
				t.Errorf("total=%d shard %d is not sorted: %v", total, shardIdx, shard)
			}
			for _, pkg := range shard {
				if prev, dup := seen[pkg]; dup {
					t.Errorf("total=%d package %q appears in both shard %d and %d", total, pkg, prev, shardIdx)
				}
				seen[pkg] = shardIdx
			}
		}
		if len(seen) != len(pkgs) {
			t.Fatalf("total=%d covered %d packages, want %d", total, len(seen), len(pkgs))
		}
		for _, pkg := range pkgs {
			if _, ok := seen[pkg]; !ok {
				t.Errorf("total=%d missing package %q", total, pkg)
			}
		}

		// Deterministic across repeated calls and reversed input order.
		rev := slices.Clone(pkgs)
		slices.Reverse(rev)
		again := partition(rev, total, heavyPackageWeights)
		for i := range shards {
			if !slices.Equal(shards[i], again[i]) {
				t.Errorf("total=%d shard %d is not deterministic across input order", total, i)
			}
		}

		if total == 3 {
			// The three weight-5 packages must land on distinct shards.
			top3 := []string{"./cmd/root", "./e2e/tui", "./pkg/runtime"}
			topShards := make(map[int]string, len(top3))
			for _, pkg := range top3 {
				s := seen[pkg]
				if other, conflict := topShards[s]; conflict {
					t.Errorf("heaviest packages %q and %q landed on the same shard %d", other, pkg, s)
				}
				topShards[s] = pkg
			}

			// Shard package counts stay balanced.
			minCount, maxCount := len(shards[0]), len(shards[0])
			for _, s := range shards[1:] {
				minCount = min(minCount, len(s))
				maxCount = max(maxCount, len(s))
			}
			if maxCount-minCount > 2 {
				t.Errorf("shard counts imbalanced: min=%d max=%d", minCount, maxCount)
			}
		}
	}
}

func TestPartitionMoreShardsThanPackages(t *testing.T) {
	t.Parallel()

	shards := partition([]string{"./a", "./b"}, 4, nil)
	if len(shards) != 4 {
		t.Fatalf("got %d shards, want 4", len(shards))
	}
	if !slices.Equal(shards[0], []string{"./a"}) || !slices.Equal(shards[1], []string{"./b"}) {
		t.Errorf("unexpected first two shards: %v", shards[:2])
	}
	if len(shards[2]) != 0 || len(shards[3]) != 0 {
		t.Errorf("expected empty trailing shards, got %v", shards[2:])
	}
}

func TestRunFlagsAndOutput(t *testing.T) {
	t.Parallel()

	pkgs := []string{"./cmd/root", "./e2e/tui", "./pkg/runtime", "./pkg/alpha", "./pkg/beta"}
	listFn := func(context.Context) ([]string, error) { return pkgs, nil }

	// Invalid flag combinations fail cleanly.
	for _, args := range [][]string{
		{"-shard", "0", "-total", "3"},
		{"-shard", "4", "-total", "3"},
		{"-shard", "1", "-total", "0"},
		{"-shard", "1", "-total", "3", "extra"},
	} {
		var stdout, stderr bytes.Buffer
		if err := run(t.Context(), args, &stdout, &stderr, listFn); err == nil {
			t.Errorf("run(%v) succeeded, want error", args)
		}
	}

	// Running all 3 shards produces a disjoint cover of all packages.
	var combined []string
	for shard := 1; shard <= 3; shard++ {
		var stdout, stderr bytes.Buffer
		err := run(t.Context(), []string{"-shard", strconv.Itoa(shard), "-total", "3"}, &stdout, &stderr, listFn)
		if err != nil {
			t.Fatalf("run(shard=%d) unexpected error: %v", shard, err)
		}
		for line := range strings.SplitSeq(strings.TrimSpace(stdout.String()), "\n") {
			if line != "" {
				combined = append(combined, line)
			}
		}
	}
	slices.Sort(combined)
	want := slices.Clone(pkgs)
	slices.Sort(want)
	if !slices.Equal(combined, want) {
		t.Errorf("combined shards = %v, want %v", combined, want)
	}
}

func TestPartitionRepoPackages(t *testing.T) {
	t.Chdir("../..")

	pkgs, err := listPackages(t.Context())
	if err != nil {
		t.Fatalf("listPackages() error: %v", err)
	}
	if len(pkgs) < 10 {
		t.Fatalf("listPackages() returned only %d packages, expected full repo", len(pkgs))
	}

	for _, total := range []int{1, 3} {
		shards := partition(pkgs, total, heavyPackageWeights)
		seen := make(map[string]int, len(pkgs))
		for shardIdx, shard := range shards {
			for _, pkg := range shard {
				if prev, dup := seen[pkg]; dup {
					t.Errorf("total=%d package %q duplicated in shards %d and %d", total, pkg, prev, shardIdx)
				}
				seen[pkg] = shardIdx
			}
		}
		if len(seen) != len(pkgs) {
			t.Fatalf("total=%d covered %d packages, want %d", total, len(seen), len(pkgs))
		}
	}
}

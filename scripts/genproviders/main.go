package main

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/docker/docker-agent/pkg/environment"
	"github.com/docker/docker-agent/pkg/model/provider/catalog"
)

const (
	beginMarker = "<!-- BEGIN GENERATED:provider-credentials -->"
	endMarker   = "<!-- END GENERATED:provider-credentials -->"

	defaultOverviewPath     = "docs/providers/overview/index.md"
	defaultDocsProvidersDir = "docs/providers"
)

var coreProviders = []string{"openai", "anthropic", "google", "amazon-bedrock", "dmr"}

func main() {
	overviewPath := flag.String("overview", defaultOverviewPath, "path to docs/providers/overview/index.md")
	docsDir := flag.String("docs-dir", defaultDocsProvidersDir, "path to docs/providers directory")
	flag.Parse()

	if err := run(*overviewPath, *docsDir, catalog.Ordered()); err != nil {
		fmt.Fprintf(os.Stderr, "genproviders: %v\n", err)
		os.Exit(1)
	}
}

func run(overviewPath, docsProvidersDir string, providers []catalog.Provider) error {
	data, err := os.ReadFile(overviewPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", overviewPath, err)
	}

	table, err := renderTable(providers, docsProvidersDir)
	if err != nil {
		return err
	}

	updated, err := updateOverview(string(data), table)
	if err != nil {
		return fmt.Errorf("update %s: %w", overviewPath, err)
	}

	if updated == string(data) {
		return nil
	}

	if err := os.WriteFile(overviewPath, []byte(updated), 0o600); err != nil {
		return fmt.Errorf("write %s: %w", overviewPath, err)
	}
	return nil
}

func displayName(p catalog.Provider) string {
	if p.DisplayName != "" {
		return p.DisplayName
	}
	return p.Name
}

func coreRank(name string) int {
	if idx := slices.Index(coreProviders, name); idx >= 0 {
		return idx
	}
	return len(coreProviders)
}

func formatCredentials(p catalog.Provider) string {
	if p.DocsCredentials != "" {
		return p.DocsCredentials
	}
	if p.Hint != "" {
		return p.Hint
	}
	if len(p.TokenEnvVars) == 0 {
		return "None (local)"
	}

	quoted := make([]string, len(p.TokenEnvVars))
	for i, envVar := range p.TokenEnvVars {
		quoted[i] = "`" + envVar + "`"
	}
	parts := []string{strings.Join(quoted, " or ")}

	seen := make(map[string]bool, len(p.TokenEnvVars))
	for _, envVar := range p.TokenEnvVars {
		seen[envVar] = true
	}
	for _, envVar := range environment.Refs(p.BaseURL) {
		if !seen[envVar] {
			seen[envVar] = true
			parts = append(parts, "`"+envVar+"`")
		}
	}
	if p.RequiresConfiguration {
		parts = append(parts, "`base_url`")
	}

	return strings.Join(parts, " + ")
}

func renderTable(providers []catalog.Provider, docsProvidersDir string) (string, error) {
	sorted := slices.Clone(providers)
	slices.SortFunc(sorted, func(a, b catalog.Provider) int {
		return cmp.Or(
			cmp.Compare(coreRank(a.Name), coreRank(b.Name)),
			cmp.Compare(strings.ToLower(displayName(a)), strings.ToLower(displayName(b))),
			cmp.Compare(a.Name, b.Name),
		)
	})

	var b strings.Builder
	b.WriteString("| Provider | Alias | API Key / Env Variable |\n")
	b.WriteString("| --- | --- | --- |\n")

	for _, p := range sorted {
		name := displayName(p)
		slug := p.DocsSlug
		if slug == "" {
			slug = p.Name
		}

		docPath := filepath.Join(docsProvidersDir, slug, "index.md")
		providerCell := name
		if _, err := os.Stat(docPath); err == nil {
			providerCell = fmt.Sprintf("[%s](../%s/index.md)", name, slug)
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("stat %s: %w", docPath, err)
		} else if p.DocsSlug != "" {
			return "", fmt.Errorf("provider %q declares docs_slug %q but %s does not exist", p.Name, p.DocsSlug, docPath)
		}

		fmt.Fprintf(&b, "| %s | `%s` | %s |\n", providerCell, p.Name, formatCredentials(p))
	}

	return b.String(), nil
}

func updateOverview(content, table string) (string, error) {
	beginIdx := strings.Index(content, beginMarker)
	if beginIdx < 0 {
		return "", fmt.Errorf("missing marker %q", beginMarker)
	}
	afterBegin := beginIdx + len(beginMarker)
	endOffset := strings.Index(content[afterBegin:], endMarker)
	if endOffset < 0 {
		return "", fmt.Errorf("missing marker %q", endMarker)
	}
	endIdx := afterBegin + endOffset

	return content[:afterBegin] + "\n\n" + strings.TrimSpace(table) + "\n\n" + content[endIdx:], nil
}

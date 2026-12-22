package completions

import (
	"context"
	"slices"
	"sync"

	"github.com/docker/docker-agent/pkg/fsx"
	"github.com/docker/docker-agent/pkg/tui/components/completion"
)

// Initial loading limits for snappy UX
const (
	initialMaxFiles = 100
	initialMaxDepth = 2
)

type fileCompletion struct {
	ctx  func() context.Context
	root string

	mu    sync.Mutex
	items []completion.Item
}

func NewFileCompletion(ctx context.Context) Completion {
	return NewFileCompletionAt(ctx, ".")
}

func NewFileCompletionAt(ctx context.Context, root string) Completion {
	return &fileCompletion{ctx: func() context.Context { return context.WithoutCancel(ctx) }, root: root}
}

func (c *fileCompletion) AutoSubmit() bool {
	return false
}

func (c *fileCompletion) RequiresEmptyEditor() bool {
	return false
}

func (c *fileCompletion) Trigger() string {
	return "@"
}

func (c *fileCompletion) Items() []completion.Item {
	return c.load(c.ctx(), true)
}

// LoadFileItems runs in the caller's worker. Custom async loaders retain their channel API.
func LoadFileItems(ctx context.Context, loader AsyncLoader, full bool) []completion.Item {
	if c, ok := loader.(*fileCompletion); ok {
		return c.load(ctx, full)
	}
	if full {
		return <-loader.LoadItemsAsync(ctx)
	}
	return <-loader.LoadInitialItemsAsync(ctx)
}

func (c *fileCompletion) load(ctx context.Context, full bool) []completion.Item {
	if ctx.Err() != nil {
		return nil
	}
	c.mu.Lock()
	cached := c.items
	c.mu.Unlock()
	if cached != nil {
		return cached
	}

	var opts fsx.WalkFilesOptions
	if !full {
		opts.MaxFiles = initialMaxFiles
		opts.MaxDepth = initialMaxDepth
	}
	if matcher, _ := fsx.NewVCSMatcher(c.root); matcher != nil {
		opts.ShouldIgnore = matcher.ShouldIgnore
	}

	files, err := fsx.WalkFiles(ctx, c.root, opts)
	if err != nil || ctx.Err() != nil {
		return nil
	}
	slices.Sort(files)
	items := make([]completion.Item, len(files))
	for i, f := range files {
		items[i] = completion.Item{Label: f, Value: "@" + f}
	}
	if ctx.Err() != nil {
		return nil
	}
	// A shallow scan cannot satisfy a later full search.
	if full {
		c.mu.Lock()
		c.items = items
		c.mu.Unlock()
	}
	return items
}

func (c *fileCompletion) LoadInitialItemsAsync(ctx context.Context) <-chan []completion.Item {
	return c.loadAsync(ctx, false)
}

func (c *fileCompletion) LoadItemsAsync(ctx context.Context) <-chan []completion.Item {
	return c.loadAsync(ctx, true)
}

func (c *fileCompletion) loadAsync(ctx context.Context, full bool) <-chan []completion.Item {
	ch := make(chan []completion.Item, 1)
	go func() {
		defer close(ch)
		if items := c.load(ctx, full); ctx.Err() == nil {
			ch <- items
		}
	}()
	return ch
}

func (c *fileCompletion) MatchMode() completion.MatchMode {
	return completion.MatchFuzzy
}

package toolexec

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/tools"
)

// toolNameAddTool mirrors deferred.ToolNameAddTool without importing
// pkg/tools/builtin/deferred, keeping the embedder dependency surface lean.
const toolNameAddTool = "add_tool"

// deferredCatalogTimeout bounds how long hint lookup waits for an unsnapshotted
// deferred catalog source to list before falling back to the generic error.
const deferredCatalogTimeout = 250 * time.Millisecond

type catalogLookup struct {
	done     chan struct{}
	tools    []tools.Tool
	canceled bool
}

// catalogLookupsInFlight caps outstanding hint lookups to one worker per
// catalog so repeated unavailable calls cannot pile up workers on a stalled
// source; each entry stays occupied until its listing goroutine exits.
var catalogLookupsInFlight sync.Map

func (c *call) isActivatableDeferredTool(ctx context.Context, name string) bool {
	if c.addToolCatalog == nil || c.a == nil {
		return false
	}
	var mode session.SafetyPolicy
	if c.sess != nil {
		mode = c.sess.GetSafetyPolicy()
		if slices.Contains(c.sess.ExcludedTools, name) {
			return false
		}
		if len(c.sess.AllowedTools) > 0 {
			allowed := false
			for _, p := range c.sess.AllowedTools {
				if p == name {
					allowed = true
					break
				}
				if ok, err := filepath.Match(p, name); err == nil && ok {
					allowed = true
					break
				}
			}
			if !allowed {
				return false
			}
		}
	}
	if c.d.Permissions != nil {
		checkers := c.d.Permissions(c.sess)
		if d, ok := decideCheckers(mode, checkers, toolNameAddTool, map[string]any{"name": name}); ok && d.Outcome == OutcomeDeny {
			return false
		}
		if d, ok := decideCheckers(mode, checkers, name, c.permissionArgs()); ok && d.Outcome == OutcomeDeny {
			return false
		}
	}

	for _, ts := range c.a.ToolSets() {
		catalog, ok := tools.As[tools.Catalog](ts)
		if !ok || c.addToolCatalog != catalog {
			continue
		}
		lookupCtx, cancel := context.WithTimeout(ctx, deferredCatalogTimeout)
		for {
			entry := &catalogLookup{done: make(chan struct{})}
			if actual, loaded := catalogLookupsInFlight.LoadOrStore(catalog, entry); loaded {
				entry = actual.(*catalogLookup)
			} else {
				go func() {
					defer func() {
						catalogLookupsInFlight.Delete(catalog)
						close(entry.done)
					}()
					if catalogTools, err := catalog.CatalogTools(lookupCtx); err == nil {
						entry.tools = catalogTools
					}
					entry.canceled = lookupCtx.Err() != nil
				}()
			}

			select {
			case <-entry.done:
				for _, t := range entry.tools {
					if t.Name == name {
						cancel()
						return true
					}
				}
				if entry.canceled && lookupCtx.Err() == nil {
					continue
				}
				cancel()
				return false
			case <-lookupCtx.Done():
				cancel()
				return false
			}
		}
	}
	return false
}

package acp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/coder/acp-go-sdk"
)

func dedupeResumeDirs(paths []string) []string {
	type entry struct {
		clean string
		info  os.FileInfo
	}
	byKey := make(map[string][]entry, len(paths))
	result := make([]string, 0, len(paths))
	for _, path := range paths {
		if path == "" {
			continue
		}
		clean := filepath.Clean(path)
		key := normalizePathForComparison(clean)
		group := byKey[key]
		if len(group) == 0 {
			byKey[key] = []entry{{clean: clean}}
			result = append(result, clean)
			continue
		}
		duplicate := false
		var info os.FileInfo
		for i := range group {
			if clean == group[i].clean {
				duplicate = true
				break
			}
			if info == nil {
				info, _ = os.Stat(clean)
			}
			if group[i].info == nil {
				group[i].info, _ = os.Stat(group[i].clean)
			}
			if info != nil && group[i].info != nil {
				if os.SameFile(info, group[i].info) {
					duplicate = true
					break
				}
				continue
			}
			duplicate = true
			break
		}
		if duplicate {
			continue
		}
		byKey[key] = append(group, entry{clean: clean, info: info})
		result = append(result, clean)
	}
	return result
}

func resolveResumeWorkspace(saved, requested string, additionalDirs []string) ([]string, error) {
	if saved == "" {
		if requested != "" {
			return nil, errors.New("session has no saved working directory; create a new session to select a workspace")
		}
		return dedupeResumeDirs(additionalDirs), nil
	}
	savedInfo, err := os.Stat(saved)
	if err != nil {
		return nil, fmt.Errorf("session working directory is unavailable: %w", err)
	}
	if !savedInfo.IsDir() {
		return nil, errors.New("session working directory must be a directory")
	}
	if requested == "" {
		return dedupeResumeDirs(additionalDirs), nil
	}
	requestedInfo, err := os.Stat(requested)
	if err != nil {
		return nil, fmt.Errorf("requested working directory is unavailable: %w", err)
	}
	if !requestedInfo.IsDir() {
		return nil, errors.New("requested working directory must be a directory")
	}
	matched := os.SameFile(savedInfo, requestedInfo)
	others := make([]string, 0, len(additionalDirs)+1)
	if !matched {
		others = append(others, requested)
	}
	for _, dir := range additionalDirs {
		info, err := os.Stat(dir)
		if err != nil {
			return nil, fmt.Errorf("invalid additional directory %q: %w", dir, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("invalid additional directory %q: working directory must be a directory", dir)
		}
		if os.SameFile(savedInfo, info) {
			matched = true
			continue
		}
		others = append(others, dir)
	}
	if !matched {
		return nil, errors.New("resume workspace roots must match the session's working directory")
	}
	return dedupeResumeDirs(others), nil
}

func (a *Agent) reconnectRegisteredSession(ctx context.Context, s *Session, workingDir string, additionalDirs []string, servers []clientMCPServer, op *agentOperation, replay bool, configuration *sessionConfiguration) error {
	saved, _ := s.workspaceSnapshot()
	resolvedAdditionalDirs, err := resolveResumeWorkspace(saved, workingDir, additionalDirs)
	if err != nil {
		return acp.NewInvalidParams(err.Error())
	}
	if err := a.reserveReconnect(ctx, s, replay); err != nil {
		return err
	}
	defer func() {
		if replay {
			s.finishLoading()
		} else {
			s.turns <- struct{}{}
		}
	}()

	var next *clientMCPGeneration
	if s.clientMCP != nil {
		var err error
		next, err = prepareClientMCP(ctx, servers, cmp.Or(saved, a.defaultWorkingDir()))
		if err != nil {
			return errors.Join(err, a.discardClientMCP(ctx, op, s, next))
		}
	}
	a.mu.Lock()
	s.mu.Lock()
	var commitErr error
	switch {
	case a.stopped || a.sessions[s.id] != s || s.closed:
		commitErr = errSessionClosed
	case s.failed != nil:
		commitErr = s.failed
	case op.lifecycle.err != nil:
		commitErr = op.lifecycle.err
	case ctx.Err() != nil:
		commitErr = ctx.Err()
	}
	var previous *clientMCPGeneration
	if commitErr == nil {
		s.additionalDirs = slices.Clone(resolvedAdditionalDirs)
		if s.clientMCP != nil {
			previous = s.clientMCP.swap(next)
		}
	}
	s.mu.Unlock()
	a.mu.Unlock()
	if commitErr != nil {
		return errors.Join(commitErr, a.discardClientMCP(ctx, op, s, next))
	}
	if err := a.discardClientMCP(ctx, op, s, previous); err != nil {
		return err
	}
	if configuration != nil {
		*configuration = s.configuration(ctx)
		s.commandMu.Lock()
		s.lastConfig = nil
		s.commandMu.Unlock()
	}
	if replay {
		return a.replayLoadedSession(ctx, s)
	}
	a.refreshCommands(ctx, s)
	return nil
}

func (a *Agent) discardClientMCP(ctx context.Context, op *agentOperation, s *Session, generation *clientMCPGeneration) error {
	err := generation.close(ctx)
	if err != nil {
		a.mu.Lock()
		defer a.mu.Unlock()
		op.lifecycle.err = errors.Join(op.lifecycle.err, err)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.failed = fmt.Errorf("client MCP cleanup failed: %w", err)
		if s.cancel != nil {
			s.cancel()
		}
		if generation := s.clientMCP.generation(); generation != nil {
			generation.retire()
		}
	}
	return err
}

func (a *Agent) reserveReconnect(ctx context.Context, s *Session, replay bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stopped {
		return errors.New("agent stopped")
	}
	if a.sessions[s.id] != s {
		return errSessionClosed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errSessionClosed
	}
	if s.terminals != nil {
		if err := s.terminals.failure(); err != nil {
			return err
		}
	}
	if s.failed != nil {
		return s.failed
	}
	if lifecycle := a.lifecycles[s.id]; lifecycle != nil && lifecycle.err != nil {
		return lifecycle.err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	busy := acp.NewInvalidRequest("session has a running or pending prompt; retry resume after it finishes")
	if s.cancel != nil {
		return busy
	}
	s.initTurns()
	select {
	case <-s.turns:
		s.loading = replay
	default:
		// A canceled queued prompt can clear cancel while an earlier turn drains.
		return busy
	}
	return nil
}

package runtime

import (
	"context"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/model/provider/contracts"
	"github.com/docker/docker-agent/pkg/session"
	"github.com/docker/docker-agent/pkg/userconfig"
)

// cacheStablePrompts reports whether conversations with p keep their prompt
// prefix: the model's own setting, else the user's.
func cacheStablePrompts(p provider.Provider) bool {
	if p != nil {
		if stable := p.BaseConfig().ModelConfig.CacheStablePrompts; stable != nil {
			return *stable
		}
	}
	return userconfig.Get().CacheStablePromptsEnabled()
}

func promptUpdateSupport(p provider.Provider) (contracts.PromptUpdateSupport, bool) {
	if p == nil {
		return contracts.PromptUpdateSupport{}, false
	}
	renderer, ok := unwrapProvider(p).(contracts.PromptUpdateRenderer)
	if !ok {
		return contracts.PromptUpdateSupport{}, false
	}
	return renderer.PromptUpdateSupport()
}

func observedEffort(p provider.Provider) *session.EffortObservation {
	support, ok := promptUpdateSupport(p)
	if !ok {
		return nil
	}
	return &session.EffortObservation{Level: support.Effort, Appendable: support.EffortUpdates}
}

// promptUpdatesFor leaves prompt updates to a provider that renders them, and
// turns them into plain messages for the others.
func promptUpdatesFor(p provider.Provider, messages []chat.Message) []chat.Message {
	if _, ok := promptUpdateSupport(p); ok {
		return messages
	}
	return chat.LowerPromptUpdates(messages)
}

// InstructionProvider returns context the embedder gives the agent before a
// model call of the session, nil when it has none for that session.
type InstructionProvider func(ctx context.Context, sessionID string) []session.InstructionSource

// WithInstructions registers context that can change between model calls.
// Unlike a [MessageTransform], it is part of what cache_stable_prompts tracks.
func WithInstructions(fn InstructionProvider) Opt {
	return func(r *LocalRuntime) {
		if fn != nil {
			r.instructions = append(r.instructions, fn)
		}
	}
}

func (r *LocalRuntime) embedderInstructions(ctx context.Context, sess *session.Session) instructionObservation {
	var observation instructionObservation
	for _, fn := range r.instructions {
		observation.sources = append(observation.sources, fn(ctx, sess.ID)...)
	}
	return observation
}

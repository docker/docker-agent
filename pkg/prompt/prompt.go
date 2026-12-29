// Package prompt assembles provider-ready chat message lists from a session
// and an agent configuration.
package prompt

import (
	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/session"
)

// Result holds the assembled prompt messages and metadata derived from a
// single consistent snapshot of the session history.
type Result struct {
	// Messages is the provider-ready prompt.
	Messages []chat.Message
	// LastSummary is the raw text behind the synthetic "Session Summary: ..."
	// user message in Messages, or "" when the snapshot holds no summary.
	LastSummary string
	// ItemCount is the ConversationItems length at the instant the history
	// snapshot was taken.
	ItemCount int
}

type buildOptions struct {
	extraSystemMessages  []chat.Message
	instructionState     *session.InstructionContextState
	hasInstructionState  bool
	skipInstructionState bool
}

// Option configures [Build] and [Messages].
type Option func(*buildOptions)

// WithExtraSystemMessages inserts caller-supplied transient system messages
// (e.g. turn_start hook output) after the invariant cache checkpoint and
// before the conversation.
func WithExtraSystemMessages(msgs ...chat.Message) Option {
	return func(o *buildOptions) {
		o.extraSystemMessages = append(o.extraSystemMessages, msgs...)
	}
}

// WithInstructionContext assembles from an explicitly checked instruction
// snapshot instead of taking a fresh snapshot from the session.
func WithInstructionContext(state *session.InstructionContextState) Option {
	return func(o *buildOptions) {
		o.instructionState = state
		o.hasInstructionState = true
		o.skipInstructionState = false
	}
}

// WithoutInstructionContext assembles the legacy prompt where dynamic context
// is supplied directly via [WithExtraSystemMessages].
func WithoutInstructionContext() Option {
	return func(o *buildOptions) {
		o.instructionState = nil
		o.hasInstructionState = false
		o.skipInstructionState = true
	}
}

// Messages is a convenience wrapper around [Build] returning only the assembled messages.
func Messages(sess *session.Session, a *agent.Agent, opts ...Option) []chat.Message {
	return Build(sess, a, opts...).Messages
}

// Build assembles the complete provider-ready message list for a model turn
// from a single snapshot of sess's history.
func Build(sess *session.Session, a *agent.Agent, opts ...Option) Result {
	var cfg buildOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	var state *session.InstructionContextState
	switch {
	case cfg.skipInstructionState:
		state = nil
	case cfg.hasInstructionState:
		state = cfg.instructionState
	default:
		state = sess.InstructionContextSnapshot()
	}

	messages, lastSummary, itemCount := sess.PromptMessages(a, state, cfg.extraSystemMessages...)
	return Result{
		Messages:    messages,
		LastSummary: lastSummary,
		ItemCount:   itemCount,
	}
}

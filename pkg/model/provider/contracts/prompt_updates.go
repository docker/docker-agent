package contracts

// PromptUpdateSupport describes how a model takes [chat.PromptUpdate] changes.
type PromptUpdateSupport struct {
	// Effort is the level the next request asks for, empty for the model default.
	Effort string
	// EffortUpdates reports whether the level can change during a conversation.
	EffortUpdates bool
}

// PromptUpdateRenderer is implemented by providers that send prompt updates
// natively. ok is false when the configured model does not accept them.
type PromptUpdateRenderer interface {
	PromptUpdateSupport() (support PromptUpdateSupport, ok bool)
}

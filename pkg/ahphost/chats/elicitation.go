package chats

import (
	"context"
	"errors"
	"fmt"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/docker/docker-agent/pkg/ahphost/translate"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/tools"
)

// onElicitation turns an agent's question into an input request of the
// running turn. Questions no turn can show, and forms that ask for
// credentials, are declined.
func (r *chatRunner) onElicitation(e *runtime.ElicitationRequestEvent) {
	request, in, err := translate.InputRequest(e)
	r.mu.Lock()
	run := r.active
	running := run != nil && !run.cancelled && r.runs[run.id] == run
	if err == nil && running {
		r.inputs[request.Id] = in
	}
	r.mu.Unlock()
	if err != nil || !running {
		_ = r.chat.AnswerElicitation(r.ctx, e.ElicitationID, tools.ElicitationActionDecline, nil)
		return
	}
	r.publishRun(run, ahptypes.StateAction{Value: &ahptypes.ChatInputRequestedAction{
		Type: ahptypes.ActionTypeChatInputRequested, Request: request,
	}})
}

// checkAnswer validates the answers that complete a request.
func (r *chatRunner) checkAnswer(requestID string, response ahptypes.ChatInputResponseKind, answers map[string]ahptypes.ChatInputAnswer) error {
	r.mu.Lock()
	in := r.inputs[requestID]
	r.mu.Unlock()
	if in == nil {
		return errors.New("the agent no longer waits for this answer")
	}
	switch response {
	case ahptypes.ChatInputResponseKindAccept:
		_, err := in.Content(answers)
		return err
	case ahptypes.ChatInputResponseKindDecline, ahptypes.ChatInputResponseKindCancel:
		return nil
	}
	return fmt.Errorf("unknown response %q", response)
}

// answer completes a request: its answers go back to the agent.
func (r *chatRunner) answer(ctx context.Context, requestID string, response ahptypes.ChatInputResponseKind, answers map[string]ahptypes.ChatInputAnswer) error {
	r.mu.Lock()
	in := r.inputs[requestID]
	delete(r.inputs, requestID)
	r.mu.Unlock()
	if in == nil {
		return errors.New("the agent no longer waits for this answer")
	}
	action := tools.ElicitationAction(response)
	var content map[string]any
	if response == ahptypes.ChatInputResponseKindAccept {
		var err error
		if content, err = in.Content(answers); err != nil {
			action, content = tools.ElicitationActionDecline, nil
		}
	}
	return r.chat.AnswerElicitation(ctx, in.ElicitationID, action, content)
}

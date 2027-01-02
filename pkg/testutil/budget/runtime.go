// Package budget provides deterministic runtime fixtures for budget-delivery tests.
package budget

import (
	"context"
	"io"

	"github.com/docker/docker-agent/pkg/agent"
	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/model/provider/contracts"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/runtime"
	"github.com/docker/docker-agent/pkg/team"
	"github.com/docker/docker-agent/pkg/tools"
)

type retirementBudgetProvider struct {
	id     string
	tokens int64
}

func (p *retirementBudgetProvider) ID() modelsdev.ID { return modelsdev.ParseIDOrZero(p.id) }
func (p *retirementBudgetProvider) BaseConfig() contracts.Config {
	return contracts.Config{RebuildProvider: func(context.Context, *latest.ModelConfig, ...options.Opt) (provider.Provider, error) { return p, nil }}
}

func (p *retirementBudgetProvider) CreateChatCompletionStream(context.Context, []chat.Message, []tools.Tool) (chat.MessageStream, error) {
	return &retirementBudgetStream{tokens: p.tokens}, nil
}

type retirementBudgetStream struct {
	tokens int64
	step   int
}

func (s *retirementBudgetStream) Recv() (chat.MessageStreamResponse, error) {
	s.step++
	switch s.step {
	case 1:
		return chat.MessageStreamResponse{Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{Content: "offline reply"}}}}, nil
	case 2:
		return chat.MessageStreamResponse{Choices: []chat.MessageStreamChoice{{FinishReason: chat.FinishReasonStop}}, Usage: &chat.Usage{InputTokens: s.tokens}}, nil
	default:
		return chat.MessageStreamResponse{}, io.EOF
	}
}
func (*retirementBudgetStream) Close() {}

type retirementBudgetStore struct{ runtime.ModelStore }

func (retirementBudgetStore) GetModel(context.Context, modelsdev.ID) (*modelsdev.Model, error) {
	return &modelsdev.Model{Limit: modelsdev.Limit{Context: 100000}, Cost: &modelsdev.Cost{}}, nil
}

// NewRuntime returns a root that spends 80 of 100 tokens and, optionally, a child spending 20.
func NewRuntime(ctx context.Context, withChild bool) (*runtime.LocalRuntime, error) {
	root := agent.New("root", "root", agent.WithModel(&retirementBudgetProvider{id: "test/root", tokens: 80}))
	agents := []*agent.Agent{root}
	if withChild {
		worker := agent.New("worker", "worker", agent.WithModel(&retirementBudgetProvider{id: "test/worker", tokens: 20}))
		root = agent.New("root", "root", agent.WithModel(&retirementBudgetProvider{id: "test/root", tokens: 80}), agent.WithSubAgents(worker))
		agents = []*agent.Agent{root, worker}
	}
	return runtime.NewLocalRuntime(ctx, team.New(team.WithAgents(agents...)), runtime.WithSessionCompaction(false), runtime.WithBudget(&latest.BudgetConfig{MaxTokens: 100}), runtime.WithModelStore(retirementBudgetStore{}))
}

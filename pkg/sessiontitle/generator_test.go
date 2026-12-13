package sessiontitle

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/docker/docker-agent/pkg/chat"
	"github.com/docker/docker-agent/pkg/config/latest"
	"github.com/docker/docker-agent/pkg/model/provider"
	"github.com/docker/docker-agent/pkg/model/provider/base"
	"github.com/docker/docker-agent/pkg/model/provider/options"
	"github.com/docker/docker-agent/pkg/modelsdev"
	"github.com/docker/docker-agent/pkg/tools"
)

type mockProvider struct {
	id        modelsdev.ID
	calls     int
	createFn  func() (chat.MessageStream, error)
	baseCfgFn func() base.Config
}

func (p *mockProvider) ID() modelsdev.ID { return p.id }

func (p *mockProvider) CreateChatCompletionStream(
	_ context.Context,
	_ []chat.Message,
	_ []tools.Tool,
) (chat.MessageStream, error) {
	p.calls++
	return p.createFn()
}

func (p *mockProvider) BaseConfig() base.Config {
	if p.baseCfgFn != nil {
		return p.baseCfgFn()
	}
	return base.Config{RebuildProvider: func(context.Context, *latest.ModelConfig, ...options.Opt) (provider.Provider, error) { return p, nil }}
}

type mockStream struct {
	responses []chat.MessageStreamResponse
	i         int

	errAt int
	err   error
}

func (s *mockStream) Recv() (chat.MessageStreamResponse, error) {
	if s.errAt >= 0 && s.i == s.errAt {
		return chat.MessageStreamResponse{}, s.err
	}
	if s.i >= len(s.responses) {
		return chat.MessageStreamResponse{}, io.EOF
	}
	r := s.responses[s.i]
	s.i++
	return r, nil
}

func (s *mockStream) Close() {}

func streamWithContent(content string) chat.MessageStream {
	return &mockStream{
		responses: []chat.MessageStreamResponse{
			{
				Choices: []chat.MessageStreamChoice{
					{Delta: chat.MessageDelta{Content: content}},
				},
			},
		},
		errAt: -1,
	}
}

func TestGenerateOnceUsesTitleHeadroomAndClearsStructuredOutput(t *testing.T) {
	t.Parallel()

	clone := &mockProvider{id: modelsdev.NewID("google", "gemini-3-flash"), createFn: func() (chat.MessageStream, error) { return streamWithContent("Title"), nil }}
	structured := &latest.StructuredOutput{Schema: map[string]any{"type": "object"}}
	baseProvider := &mockProvider{id: clone.id, baseCfgFn: func() base.Config {
		return base.Config{ModelOptions: options.Apply(options.WithStructuredOutput(structured)), RebuildProvider: func(_ context.Context, cfg *latest.ModelConfig, opts ...options.Opt) (provider.Provider, error) {
			assert.Equal(t, int64(titleMaxTokens), *cfg.MaxTokens)
			m := options.Apply(opts...)
			assert.Nil(t, m.StructuredOutput())
			assert.True(t, m.NoThinking())
			assert.True(t, m.GeneratingTitle())
			return clone, nil
		}}
	}}
	_, _, err := generateOnce(t.Context(), baseProvider, buildPrompt([]string{"hello"}))
	require.NoError(t, err)
	assert.Zero(t, baseProvider.calls)
	assert.Equal(t, 1, clone.calls)
	assert.Equal(t, 128, titleMaxTokens)
}

func TestGenerator_Generate_FallsBackOnStreamCreateError(t *testing.T) {
	t.Parallel()

	primary := &mockProvider{
		id: modelsdev.NewID("primary", "fail"),
		createFn: func() (chat.MessageStream, error) {
			return nil, errors.New("primary boom")
		},
	}
	fallback := &mockProvider{
		id: modelsdev.NewID("fallback", "success"),
		createFn: func() (chat.MessageStream, error) {
			return streamWithContent("My Title"), nil
		},
	}

	gen := New(primary, fallback)
	title, err := gen.Generate(t.Context(), "sess-1", []string{"hello"})
	require.NoError(t, err)
	assert.Equal(t, "My Title", title)
	assert.Equal(t, 1, primary.calls)
	assert.Equal(t, 1, fallback.calls)
}

func TestGenerator_Generate_FallsBackOnRecvError(t *testing.T) {
	t.Parallel()

	primaryStream := &mockStream{
		responses: []chat.MessageStreamResponse{
			{
				Choices: []chat.MessageStreamChoice{
					{Delta: chat.MessageDelta{Content: "Partial"}},
				},
			},
		},
		errAt: 1,
		err:   errors.New("recv boom"),
	}

	primary := &mockProvider{
		id: modelsdev.NewID("primary", "recv-error"),
		createFn: func() (chat.MessageStream, error) {
			return primaryStream, nil
		},
	}
	fallback := &mockProvider{
		id: modelsdev.NewID("fallback", "success"),
		createFn: func() (chat.MessageStream, error) {
			return streamWithContent("Recovered Title"), nil
		},
	}

	gen := New(primary, fallback)
	title, err := gen.Generate(t.Context(), "sess-1", []string{"hello"})
	require.NoError(t, err)
	assert.Equal(t, "Recovered Title", title)
	assert.Equal(t, 1, primary.calls)
	assert.Equal(t, 1, fallback.calls)
}

func TestGenerator_Generate_AllModelsFail_ReportsEachModel(t *testing.T) {
	t.Parallel()

	primary := &mockProvider{
		id: modelsdev.NewID("primary", "boom"),
		createFn: func() (chat.MessageStream, error) {
			return nil, errors.New("exit status 1")
		},
	}
	fallback := &mockProvider{
		id: modelsdev.NewID("fallback", "nope"),
		createFn: func() (chat.MessageStream, error) {
			return nil, errors.New("connection refused")
		},
	}

	gen := New(primary, fallback)
	title, err := gen.Generate(t.Context(), "sess-1", []string{"hello"})
	require.Error(t, err)
	assert.Empty(t, title)

	// Every attempt is surfaced, each tagged with the model that failed,
	// so a bare leaf like "exit status 1" is no longer the whole message.
	msg := err.Error()
	assert.Contains(t, msg, "all 2 title model(s) failed")
	assert.Contains(t, msg, `model "primary/boom"`)
	assert.Contains(t, msg, "exit status 1")
	assert.Contains(t, msg, `model "fallback/nope"`)
	assert.Contains(t, msg, "connection refused")
}

func TestGenerator_Generate_FallsBackOnEmptyOutput(t *testing.T) {
	t.Parallel()

	primary := &mockProvider{
		id: modelsdev.NewID("primary", "empty"),
		createFn: func() (chat.MessageStream, error) {
			return streamWithContent("\n\n"), nil
		},
	}
	fallback := &mockProvider{
		id: modelsdev.NewID("fallback", "success"),
		createFn: func() (chat.MessageStream, error) {
			return streamWithContent("Good Title"), nil
		},
	}

	gen := New(primary, fallback)
	title, err := gen.Generate(t.Context(), "sess-1", []string{"hello"})
	require.NoError(t, err)
	assert.Equal(t, "Good Title", title)
	assert.Equal(t, 1, primary.calls)
	assert.Equal(t, 1, fallback.calls)
}

// imageOutputProvider is an image-capable title candidate.
func imageOutputProvider(id modelsdev.ID) *mockProvider {
	p := &mockProvider{
		id: id,
		createFn: func() (chat.MessageStream, error) {
			return nil, errors.New("image-output title attempt failed")
		},
	}
	p.baseCfgFn = func() base.Config {
		return base.Config{ModelConfig: latest.ModelConfig{OutputCapabilities: &latest.OutputCapabilitiesConfig{Image: new(true)}}, RebuildProvider: func(context.Context, *latest.ModelConfig, ...options.Opt) (provider.Provider, error) { return p, nil }}
	}
	return p
}

func TestNew_ImageOutputCandidateFallsThroughOnFailure(t *testing.T) {
	t.Parallel()

	img := imageOutputProvider(modelsdev.NewID("google", "image-primary"))
	safe := &mockProvider{
		id: modelsdev.NewID("safe", "fallback"),
		createFn: func() (chat.MessageStream, error) {
			return streamWithContent("Safe Title"), nil
		},
	}

	title, err := New(img, safe).Generate(t.Context(), "sess-1", []string{"hello"})
	require.NoError(t, err)
	assert.Equal(t, "Safe Title", title)
	assert.Equal(t, 1, img.calls)
	assert.Equal(t, 1, safe.calls)
}

func TestNew_AllImageOutputCandidatesRemainEligible(t *testing.T) {
	t.Parallel()

	img1 := imageOutputProvider(modelsdev.NewID("google", "image-one"))
	img2 := &mockProvider{
		id: modelsdev.NewID("google", "image-two"),
		createFn: func() (chat.MessageStream, error) {
			return streamWithContent("Image Model Title"), nil
		},
	}

	gen := New(img1, img2)
	require.NotNil(t, gen)
	title, err := gen.Generate(t.Context(), "sess-1", []string{"hello"})
	require.NoError(t, err)
	assert.Equal(t, "Image Model Title", title)
	assert.Equal(t, 1, img1.calls)
	assert.Equal(t, 1, img2.calls)
}

func TestNew_NoUsableCandidates_ReturnsNil(t *testing.T) {
	t.Parallel()

	assert.Nil(t, New())
	assert.Nil(t, New(nil, nil))
}

func TestNew_KeepsUndeclaredAndExplicitFalseCandidates(t *testing.T) {
	t.Parallel()

	undeclared := &mockProvider{
		id: modelsdev.NewID("safe", "undeclared"),
		createFn: func() (chat.MessageStream, error) {
			return streamWithContent("Ordinary Title"), nil
		},
	}
	declaredFalse := &mockProvider{
		id: modelsdev.NewID("safe", "declared-false"),
		createFn: func() (chat.MessageStream, error) {
			return streamWithContent("Fallback Title"), nil
		},
		baseCfgFn: func() base.Config {
			return base.Config{ModelConfig: latest.ModelConfig{
				OutputCapabilities: &latest.OutputCapabilitiesConfig{Image: new(false)},
			}}
		},
	}

	gen := New(undeclared, declaredFalse)
	require.NotNil(t, gen)

	title, err := gen.Generate(t.Context(), "sess-1", []string{"hello"})
	require.NoError(t, err)
	assert.Equal(t, "Ordinary Title", title)
	assert.Equal(t, 1, undeclared.calls)
	assert.Zero(t, declaredFalse.calls)
}

type mockCompleter struct {
	name   string
	answer string
	err    error
	calls  int

	systemPrompt, prompt string
}

func (c *mockCompleter) Name() string { return c.name }

func (c *mockCompleter) Complete(_ context.Context, systemPrompt, prompt string) (string, error) {
	c.calls++
	c.systemPrompt, c.prompt = systemPrompt, prompt
	return c.answer, c.err
}

func TestNewFromCompleters_NoUsableCandidates_ReturnsNil(t *testing.T) {
	t.Parallel()

	assert.Nil(t, NewFromCompleters())
	assert.Nil(t, NewFromCompleters(nil, nil))
}

func TestGenerator_Generate_Completer(t *testing.T) {
	t.Parallel()

	c := &mockCompleter{name: "claude-code", answer: "\n  Fix the login bug  \nSecond line"}

	title, err := NewFromCompleters(c).Generate(t.Context(), "sess-1", []string{"the login form rejects valid passwords"})
	require.NoError(t, err)
	assert.Equal(t, "Fix the login bug", title)
	assert.Equal(t, systemPrompt, c.systemPrompt)
	assert.Contains(t, c.prompt, "1. the login form rejects valid passwords")
}

func TestGenerator_Generate_CompleterFallsBackAndReportsEachFailure(t *testing.T) {
	t.Parallel()

	failing := &mockCompleter{name: "first", err: errors.New("exit status 1")}
	empty := &mockCompleter{name: "second", answer: "\n\n"}
	title, err := NewFromCompleters(failing, empty).Generate(t.Context(), "sess-1", []string{"hello"})
	require.Error(t, err)
	assert.Empty(t, title)
	assert.Contains(t, err.Error(), "all 2 title model(s) failed")
	assert.Contains(t, err.Error(), `completer "first": exit status 1`)
	assert.Contains(t, err.Error(), `empty title output from completer "second"`)

	working := &mockCompleter{name: "third", answer: "Greeting"}
	title, err = NewFromCompleters(failing, working).Generate(t.Context(), "sess-1", []string{"hello"})
	require.NoError(t, err)
	assert.Equal(t, "Greeting", title)
	assert.Equal(t, 2, failing.calls)
	assert.Equal(t, 1, working.calls)
}

func TestGeneratorCloneFailuresExhaustCandidates(t *testing.T) {
	t.Parallel()
	synthetic := errors.New("synthetic rebuild failure")
	missing := &mockProvider{id: modelsdev.NewID("test", "missing"), baseCfgFn: func() base.Config { return base.Config{} }}
	broken := &mockProvider{id: modelsdev.NewID("test", "broken"), baseCfgFn: func() base.Config {
		return base.Config{RebuildProvider: func(context.Context, *latest.ModelConfig, ...options.Opt) (provider.Provider, error) {
			return nil, synthetic
		}}
	}}
	title, err := New(missing, broken).Generate(t.Context(), "session", []string{"hello"})
	assert.Empty(t, title)
	require.ErrorIs(t, err, provider.ErrNoRebuilder)
	require.ErrorIs(t, err, synthetic)
	require.ErrorContains(t, err, "all 2 title model(s) failed")
	assert.Zero(t, missing.calls)
	assert.Zero(t, broken.calls)
}

func TestGenerator_Generate_BoundsPromptSizeAndMessageCount(t *testing.T) {
	t.Parallel()

	var captured []chat.Message
	p := &mockProvider{
		id: modelsdev.NewID("test", "bounded"),
		createFn: func() (chat.MessageStream, error) {
			return streamWithContent("Bounded Title"), nil
		},
	}
	captureProvider := &capturingProvider{
		mockProvider: p,
		onCall: func(msgs []chat.Message) {
			captured = msgs
		},
	}

	// 10 very long messages with multi-byte UTF-8 runes.
	longMsgs := make([]string, 10)
	longMsgs[0] = "ORIGINAL_ANCHOR_" + strings.Repeat("界", 2000)
	for i := 1; i < len(longMsgs); i++ {
		longMsgs[i] = fmt.Sprintf("MSG_%d_%s", i, strings.Repeat("x", 2000))
	}

	gen := New(captureProvider)
	title, err := gen.Generate(t.Context(), "sess-bound", longMsgs)
	require.NoError(t, err)
	assert.Equal(t, "Bounded Title", title)
	require.Len(t, captured, 2)

	prompt := captured[1].Content
	assert.Contains(t, prompt, "ORIGINAL_ANCHOR_")
	assert.Contains(t, prompt, "MSG_9_")
	assert.NotContains(t, prompt, "MSG_3_")
	// Total prompt should stay well bounded despite 20,000+ input runes.
	assert.Less(t, len([]rune(prompt)), maxInitialTotalRunes+500)
	assert.True(t, utf8.ValidString(prompt))
}

func TestBuildRefineRequest_IncludesAnchorAndRecentUserAssistantExcludesTools(t *testing.T) {
	t.Parallel()

	history := []chat.Message{
		{Role: chat.MessageRoleSystem, Content: "SECRET SYSTEM PROMPT"},
		{Role: chat.MessageRoleUser, Content: "Initial request: migrate database " + strings.Repeat("a", 800)},
		{
			Role:             chat.MessageRoleAssistant,
			Content:          "I will inspect the schema first.",
			ReasoningContent: "HIDDEN REASONING",
			ToolCalls:        []tools.ToolCall{{ID: "tc1", Function: tools.FunctionCall{Name: "shell", Arguments: `{"cmd":"ls"}`}}},
			ToolDefinitions:  []tools.Tool{{Name: "shell", Description: "TOOL_SCHEMA_SHOULD_NOT_APPEAR"}},
		},
		{Role: chat.MessageRoleTool, Content: "HUGE_TOOL_OUTPUT_SHOULD_NOT_APPEAR " + strings.Repeat("t", 5000)},
		{Role: chat.MessageRoleAssistant, Content: "", ToolCalls: []tools.ToolCall{{ID: "tc2"}}}, // tool-only turn
		{Role: chat.MessageRoleUser, Content: "Actually focus on SQLite migration 033."},
		{Role: chat.MessageRoleAssistant, Content: "Updated migration 033 for title provenance."},
		{Role: chat.MessageRoleUser, Content: "Add out-of-order persistence tests too."},
	}

	req := BuildRefineRequest("Migrate database", history)
	assert.Equal(t, "Migrate database", req.CurrentTitle)
	assert.True(t, strings.HasPrefix(req.OriginalPrompt, "Initial request: migrate database"))
	assert.LessOrEqual(t, utf8.RuneCountInString(req.OriginalPrompt), maxRefineAnchorRunes)

	// Recent messages should include user & assistant visible text, exclude
	// system/tool/tool-only turns, and not duplicate the original anchor.
	require.Len(t, req.RecentMessages, 4)
	assert.Equal(t, chat.MessageRoleAssistant, req.RecentMessages[0].Role)
	assert.Equal(t, "I will inspect the schema first.", req.RecentMessages[0].Text)
	assert.Equal(t, chat.MessageRoleUser, req.RecentMessages[1].Role)
	assert.Equal(t, "Actually focus on SQLite migration 033.", req.RecentMessages[1].Text)
	assert.Equal(t, chat.MessageRoleAssistant, req.RecentMessages[2].Role)
	assert.Equal(t, "Updated migration 033 for title provenance.", req.RecentMessages[2].Text)
	assert.Equal(t, chat.MessageRoleUser, req.RecentMessages[3].Role)
	assert.Equal(t, "Add out-of-order persistence tests too.", req.RecentMessages[3].Text)

	prompt := buildRefineUserPrompt(req.CurrentTitle, req.OriginalPrompt, req.RecentMessages)
	assert.NotContains(t, prompt, "SECRET SYSTEM PROMPT")
	assert.NotContains(t, prompt, "HIDDEN REASONING")
	assert.NotContains(t, prompt, "TOOL_SCHEMA_SHOULD_NOT_APPEAR")
	assert.NotContains(t, prompt, "HUGE_TOOL_OUTPUT_SHOULD_NOT_APPEAR")
	assert.Contains(t, prompt, "Current title: Migrate database")
	assert.Contains(t, prompt, "Original request:")
	assert.Contains(t, prompt, "Assistant: Updated migration 033 for title provenance.")
	assert.Contains(t, prompt, "KEEP")
}

func TestGenerator_Refine_KeepVsChangeAndFallback(t *testing.T) {
	t.Parallel()

	req := RefineRequest{
		CurrentTitle:   "Database migration",
		OriginalPrompt: "Help with database migration",
		RecentMessages: []ConversationMessage{
			{Role: chat.MessageRoleAssistant, Text: "Which database?"},
			{Role: chat.MessageRoleUser, Text: "SQLite session title provenance."},
		},
	}

	for _, keepAnswer := range []string{"KEEP", "keep", "  \"KEEP.\" \nignored", "Database migration"} {
		t.Run("keep_"+keepAnswer, func(t *testing.T) {
			t.Parallel()
			p := &mockProvider{
				id:       modelsdev.NewID("test", "keep"),
				createFn: func() (chat.MessageStream, error) { return streamWithContent(keepAnswer), nil },
			}
			res, err := New(p).Refine(t.Context(), "sess-1", req)
			require.NoError(t, err)
			assert.False(t, res.Changed)
			assert.Equal(t, "Database migration", res.Title)
			assert.Equal(t, 1, p.calls)
		})
	}

	t.Run("change_with_fallback", func(t *testing.T) {
		t.Parallel()
		primary := &mockProvider{
			id:       modelsdev.NewID("primary", "fail"),
			createFn: func() (chat.MessageStream, error) { return nil, errors.New("rate limited") },
		}
		fallback := &mockProvider{
			id:       modelsdev.NewID("fallback", "ok"),
			createFn: func() (chat.MessageStream, error) { return streamWithContent("SQLite Title Provenance Migration"), nil },
		}
		gen := New(primary, fallback)
		assert.True(t, gen.SupportsRefinement())
		assert.Equal(t, 2, gen.ModelCount())
		assert.Equal(t, 2, gen.CandidateCount())

		res, err := gen.Refine(t.Context(), "sess-1", req)
		require.NoError(t, err)
		assert.True(t, res.Changed)
		assert.Equal(t, "SQLite Title Provenance Migration", res.Title)
		assert.Equal(t, 2, res.ModelCalls)
		assert.Equal(t, 1, primary.calls)
		assert.Equal(t, 1, fallback.calls)
	})
}

func TestGenerator_Refine_SkipsExternalHarnessCompleters(t *testing.T) {
	t.Parallel()

	c := &mockCompleter{name: "claude-code", answer: "Should not be called"}
	gen := NewFromCompleters(c)
	require.NotNil(t, gen)
	assert.False(t, gen.SupportsRefinement())
	assert.Zero(t, gen.ModelCount())
	assert.Equal(t, 1, gen.CandidateCount())

	res, err := gen.Refine(t.Context(), "sess-1", RefineRequest{
		CurrentTitle:   "Initial",
		OriginalPrompt: "Do X",
		RecentMessages: []ConversationMessage{{Role: chat.MessageRoleUser, Text: "Now do Y"}},
	})
	require.NoError(t, err)
	assert.False(t, res.Changed)
	assert.Empty(t, res.Title)
	assert.Zero(t, res.ModelCalls)
	assert.Zero(t, c.calls, "external harness completers must never be called for refinement")
}

func TestGenerator_BoundsAndReportsActualModelCallsIncludingFallbacks(t *testing.T) {
	t.Parallel()

	t.Run("GenerateWithBudget stops at budget and reports actual calls on error", func(t *testing.T) {
		t.Parallel()
		m1 := &mockProvider{id: modelsdev.NewID("p", "m1"), createFn: func() (chat.MessageStream, error) { return nil, errors.New("boom 1") }}
		m2 := &mockProvider{id: modelsdev.NewID("p", "m2"), createFn: func() (chat.MessageStream, error) { return nil, errors.New("boom 2") }}
		m3 := &mockProvider{id: modelsdev.NewID("p", "m3"), createFn: func() (chat.MessageStream, error) { return streamWithContent("Unreached"), nil }}

		res, err := New(m1, m2, m3).GenerateWithBudget(t.Context(), "sess-budget", []string{"hello"}, 2)
		require.Error(t, err)
		assert.Empty(t, res.Title)
		assert.Equal(t, 2, res.ModelCalls)
		assert.Contains(t, err.Error(), "budget (2) exhausted")
		assert.Equal(t, 1, m1.calls)
		assert.Equal(t, 1, m2.calls)
		assert.Zero(t, m3.calls, "third fallback must not be called once budget is exhausted")
	})

	t.Run("GenerateWithBudget reports fallback calls on success and skips clone failures in model call count", func(t *testing.T) {
		t.Parallel()
		brokenClone := &mockProvider{
			id:        modelsdev.NewID("p", "clone-fail"),
			baseCfgFn: func() base.Config { return base.Config{} }, // ErrNoRebuilder before provider call
		}
		failingCall := &mockProvider{
			id:       modelsdev.NewID("p", "call-fail"),
			createFn: func() (chat.MessageStream, error) { return nil, errors.New("rate limit") },
		}
		working := &mockProvider{
			id:       modelsdev.NewID("p", "working"),
			createFn: func() (chat.MessageStream, error) { return streamWithContent("Recovered"), nil },
		}

		res, err := New(brokenClone, failingCall, working).GenerateWithBudget(t.Context(), "sess-fallback", []string{"hello"}, 2)
		require.NoError(t, err)
		assert.Equal(t, "Recovered", res.Title)
		assert.Equal(t, 2, res.ModelCalls, "only actual provider invocations count toward model calls")
		assert.Zero(t, brokenClone.calls)
		assert.Equal(t, 1, failingCall.calls)
		assert.Equal(t, 1, working.calls)
	})

	t.Run("Refine bounds fallback calls and reports actual count on error", func(t *testing.T) {
		t.Parallel()
		m1 := &mockProvider{id: modelsdev.NewID("p", "r1"), createFn: func() (chat.MessageStream, error) { return nil, errors.New("fail 1") }}
		m2 := &mockProvider{id: modelsdev.NewID("p", "r2"), createFn: func() (chat.MessageStream, error) { return streamWithContent("Too Late"), nil }}

		res, err := New(m1, m2).Refine(t.Context(), "sess-refine-budget", RefineRequest{
			CurrentTitle:   "Old",
			OriginalPrompt: "Start",
			RecentMessages: []ConversationMessage{{Role: chat.MessageRoleUser, Text: "Update"}},
			MaxModelCalls:  1,
		})
		require.Error(t, err)
		assert.Equal(t, 1, res.ModelCalls)
		assert.Contains(t, err.Error(), "budget (1) exhausted")
		assert.Equal(t, 1, m1.calls)
		assert.Zero(t, m2.calls)
	})

	t.Run("UsageAttempts from server-side fallback hops count toward reported calls and budget", func(t *testing.T) {
		t.Parallel()
		serverFallbackStream := &mockStream{
			responses: []chat.MessageStreamResponse{
				{
					Choices: []chat.MessageStreamChoice{{Delta: chat.MessageDelta{Content: "\n"}}},
					UsageAttempts: []chat.UsageAttempt{
						{Model: "claude-opus"},
						{Model: "claude-sonnet"},
					},
				},
			},
			errAt: -1,
		}
		m1 := &mockProvider{
			id:       modelsdev.NewID("anthropic", "opus"),
			createFn: func() (chat.MessageStream, error) { return serverFallbackStream, nil },
		}
		m2 := &mockProvider{
			id:       modelsdev.NewID("anthropic", "backup"),
			createFn: func() (chat.MessageStream, error) { return streamWithContent("Should Not Reach"), nil },
		}

		res, err := New(m1, m2).GenerateWithBudget(t.Context(), "sess-hops", []string{"hello"}, 2)
		require.Error(t, err)
		assert.Equal(t, 2, res.ModelCalls)
		assert.Contains(t, err.Error(), "budget (2) exhausted")
		assert.Equal(t, 1, m1.calls)
		assert.Zero(t, m2.calls, "server-side hops exhausting budget must prevent falling back to next candidate")
	})
}

func TestGenerator_SpanReportsActualModelCalls(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.WithoutCancel(t.Context()))
	})

	pFail := &mockProvider{id: modelsdev.NewID("p", "fail"), createFn: func() (chat.MessageStream, error) { return nil, errors.New("err") }}
	pOk := &mockProvider{id: modelsdev.NewID("p", "ok"), createFn: func() (chat.MessageStream, error) { return streamWithContent("Span Title"), nil }}

	res, err := New(pFail, pOk).GenerateWithBudget(t.Context(), "sess-span", []string{"hello"}, 4)
	require.NoError(t, err)
	assert.Equal(t, 2, res.ModelCalls)

	refRes, err := New(pFail, pOk).Refine(t.Context(), "sess-span", RefineRequest{
		CurrentTitle:   "Span Title",
		OriginalPrompt: "hello",
		RecentMessages: []ConversationMessage{{Role: chat.MessageRoleUser, Text: "follow up"}},
		MaxModelCalls:  3,
	})
	require.NoError(t, err)
	assert.Equal(t, 2, refRes.ModelCalls)

	spans := recorder.Ended()
	require.Len(t, spans, 2)
	assert.Equal(t, "sessiontitle.generate", spans[0].Name())
	assert.Contains(t, spans[0].Attributes(), attribute.Int("cagent.sessiontitle.model_calls", 2))
	assert.Contains(t, spans[0].Attributes(), attribute.Int("cagent.sessiontitle.max_model_calls", 4))
	assert.Equal(t, "sessiontitle.refine", spans[1].Name())
	assert.Contains(t, spans[1].Attributes(), attribute.Int("cagent.sessiontitle.model_calls", 2))
	assert.Contains(t, spans[1].Attributes(), attribute.Int("cagent.sessiontitle.max_model_calls", 3))
}

type capturingProvider struct {
	*mockProvider

	onCall func([]chat.Message)
}

func (p *capturingProvider) CreateChatCompletionStream(ctx context.Context, msgs []chat.Message, ts []tools.Tool) (chat.MessageStream, error) {
	if p.onCall != nil {
		p.onCall(msgs)
	}
	return p.mockProvider.CreateChatCompletionStream(ctx, msgs, ts)
}

func (p *capturingProvider) BaseConfig() base.Config {
	return base.Config{RebuildProvider: func(context.Context, *latest.ModelConfig, ...options.Opt) (provider.Provider, error) { return p, nil }}
}

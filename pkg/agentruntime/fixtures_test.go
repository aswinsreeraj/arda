package agentruntime

import (
	"context"
	"testing"

	"github.com/aswinsreeraj/arda/services/registry/domain"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Reusable test schemas for structured output validation
var (
	testSimpleSchema = map[string]any{
		"$schema":  "http://json-schema.org/draft-07/schema#",
		"type":     "object",
		"required": []any{"status"},
		"properties": map[string]any{
			"status": map[string]any{"type": "string"},
		},
		"additionalProperties": false,
	}

	testSentimentSchema = map[string]any{
		"$schema":  "http://json-schema.org/draft-07/schema#",
		"type":     "object",
		"required": []any{"sentiment", "confidence", "reasoning"},
		"properties": map[string]any{
			"sentiment": map[string]any{
				"type": "string",
				"enum": []any{"positive", "negative", "neutral"},
			},
			"confidence": map[string]any{
				"type":    "number",
				"minimum": 0.0,
				"maximum": 1.0,
			},
			"reasoning": map[string]any{
				"type": "string",
			},
		},
		"additionalProperties": false,
	}

	testComplexNestedSchema = map[string]any{
		"$schema":  "http://json-schema.org/draft-07/schema#",
		"type":     "object",
		"required": []any{"ticket_id", "priority", "tags", "resolution"},
		"properties": map[string]any{
			"ticket_id": map[string]any{"type": "string"},
			"priority":  map[string]any{"type": "string", "enum": []any{"low", "medium", "high", "critical"}},
			"tags": map[string]any{
				"type":  "array",
				"items": map[string]any{"type": "string"},
			},
			"resolution": map[string]any{
				"type":     "object",
				"required": []any{"action", "notes"},
				"properties": map[string]any{
					"action": map[string]any{"type": "string"},
					"notes":  map[string]any{"type": "string"},
				},
				"additionalProperties": false,
			},
		},
		"additionalProperties": false,
	}
)

// runtimeTestEnv encapsulates hermetic mock dependencies for runtime execution testing.
type runtimeTestEnv struct {
	TenantID       uuid.UUID
	AgentID        uuid.UUID
	VersionID      uuid.UUID
	Config         domain.Configuration
	LLMClient      *MockLLMClient
	ConfigProvider *MockConfigProvider
	ToolGateway    *MockToolGateway
	RelService     *MockReliabilityService
	Executor       *LLMExecutor
	Runtime        *Runtime
}

type runtimeTestOption func(*runtimeTestEnv)

func withTestTools(tools ...string) runtimeTestOption {
	return func(e *runtimeTestEnv) {
		e.Config.Tools = tools
	}
}

func withTestOutputSchema(schema map[string]any) runtimeTestOption {
	return func(e *runtimeTestEnv) {
		if schema != nil {
			e.Config.OutputSchema = &domain.OutputSchema{
				Name:   "TestOutputSchema",
				Schema: schema,
				Strict: true,
			}
		}
	}
}

func withTestExecutionMode(mode domain.ExecutionMode) runtimeTestOption {
	return func(e *runtimeTestEnv) {
		e.Config.ExecutionMode = mode
	}
}

func withTestReliabilityThreshold(threshold float64) runtimeTestOption {
	return func(e *runtimeTestEnv) {
		e.Config.ReliabilityThreshold = threshold
	}
}

func withTestBudgets(budgets map[string]any) runtimeTestOption {
	return func(e *runtimeTestEnv) {
		e.Config.Budgets = budgets
	}
}

func withTestLLMResponse(content string, usage *TokenUsage) runtimeTestOption {
	return func(e *runtimeTestEnv) {
		if usage == nil {
			usage = &TokenUsage{PromptTokens: 10, CompletionTokens: 10, TotalTokens: 20}
		}
		e.LLMClient.Response = LLMResponse{
			Content: content,
			Model:   "mock-model",
			Usage:   usage,
		}
	}
}

func withTestGenerateFunc(fn func(ctx context.Context, request LLMRequest) (LLMResponse, error)) runtimeTestOption {
	return func(e *runtimeTestEnv) {
		e.LLMClient.GenerateFunc = fn
	}
}

func withTestToolGateway(fn func(ctx context.Context, req ToolExecutionRequest) (ToolExecutionResponse, error)) runtimeTestOption {
	return func(e *runtimeTestEnv) {
		e.ToolGateway = &MockToolGateway{ExecuteFunc: fn}
	}
}

func withTestReliabilityFunc(fn func(ctx context.Context, req ReliabilityRequest) (ReliabilityEvaluation, error)) runtimeTestOption {
	return func(e *runtimeTestEnv) {
		e.RelService = &MockReliabilityService{EvaluateFunc: fn}
	}
}

// newRuntimeTestEnv constructs a fully isolated test environment with no network or production dependencies.
func newRuntimeTestEnv(t *testing.T, opts ...runtimeTestOption) *runtimeTestEnv {
	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()

	env := &runtimeTestEnv{
		TenantID:  tenantID,
		AgentID:   agentID,
		VersionID: versionID,
		Config: domain.Configuration{
			PromptTemplate:       "Process request: {{input.query}}",
			Tools:                []string{},
			ReliabilityThreshold: 0.85,
			ExecutionMode:        domain.ExecutionModeAutonomous,
		},
		LLMClient:      NewMockLLMClient(),
		ConfigProvider: NewMockConfigProvider(),
		ToolGateway:    &MockToolGateway{},
		RelService: &MockReliabilityService{
			EvaluateFunc: func(ctx context.Context, req ReliabilityRequest) (ReliabilityEvaluation, error) {
				return ReliabilityEvaluation{
					Decision:   ReliabilityAllow,
					Confidence: 0.95,
					ReasonCode: "ALLOW",
					Reason:     "high confidence consensus",
				}, nil
			},
		},
	}

	for _, opt := range opts {
		opt(env)
	}

	env.ConfigProvider.SetConfig(tenantID, agentID, versionID, env.Config)

	executor, err := NewLLMExecutor(
		env.LLMClient,
		env.ConfigProvider,
		WithToolGateway(env.ToolGateway),
		WithReliabilityService(env.RelService),
	)
	require.NoError(t, err, "failed to initialize LLMExecutor for test")
	env.Executor = executor

	rt, err := New(executor)
	require.NoError(t, err, "failed to initialize Runtime for test")
	env.Runtime = rt

	return env
}

// makeExecutionInput creates an ExecutionInput pinned to the test environment IDs.
func (e *runtimeTestEnv) makeExecutionInput(payload map[string]any) ExecutionInput {
	return ExecutionInput{
		TenantID:       e.TenantID,
		AgentID:        e.AgentID,
		AgentVersionID: e.VersionID,
		ExecutionID:    "exec-" + uuid.New().String(),
		Mode:           "sync",
		ModeType:       "realtime",
		ExecutionMode:  string(e.Config.ExecutionMode),
		Payload:        payload,
	}
}

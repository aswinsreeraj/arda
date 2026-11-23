package agentruntime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aswinsreeraj/arda/pkg/jsonschema"
	"github.com/aswinsreeraj/arda/services/registry/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ============================================================================
// 1. Structured Output Tests (Valid & Invalid)
// ============================================================================

func TestAgentRuntime_StructuredOutput_Valid(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name         string
		schema       map[string]any
		llmOutput    string
		expectAssert func(t *testing.T, res ExecutionResult)
	}{
		{
			name:      "simple object schema with direct json output",
			schema:    testSimpleSchema,
			llmOutput: `{"status": "completed"}`,
			expectAssert: func(t *testing.T, res ExecutionResult) {
				assert.Equal(t, StatusSuccess, res.Status)
				assert.Equal(t, OutcomeTypeDecision, res.Outcome)
				require.NotNil(t, res.StructuredOutput)
				m, ok := res.StructuredOutput.(map[string]any)
				require.True(t, ok)
				assert.Equal(t, "completed", m["status"])
			},
		},
		{
			name:   "sentiment schema with numeric confidence and reasoning",
			schema: testSentimentSchema,
			llmOutput: `{
				"sentiment": "positive",
				"confidence": 0.98,
				"reasoning": "Customer feedback expressed high satisfaction with response time."
			}`,
			expectAssert: func(t *testing.T, res ExecutionResult) {
				assert.Equal(t, StatusSuccess, res.Status)
				m, ok := res.StructuredOutput.(map[string]any)
				require.True(t, ok)
				assert.Equal(t, "positive", m["sentiment"])
				assert.Equal(t, "0.98", fmt.Sprint(m["confidence"]))
				assert.Contains(t, m["reasoning"], "high satisfaction")
			},
		},
		{
			name:   "complex nested schema with arrays and nested objects",
			schema: testComplexNestedSchema,
			llmOutput: `{
				"ticket_id": "TICK-90210",
				"priority": "critical",
				"tags": ["network", "outage", "p0"],
				"resolution": {
					"action": "restart_gateway",
					"notes": "Traffic restored across primary zones"
				}
			}`,
			expectAssert: func(t *testing.T, res ExecutionResult) {
				assert.Equal(t, StatusSuccess, res.Status)
				m, ok := res.StructuredOutput.(map[string]any)
				require.True(t, ok)
				assert.Equal(t, "TICK-90210", m["ticket_id"])
				assert.Equal(t, "critical", m["priority"])
				tags, ok := m["tags"].([]any)
				require.True(t, ok)
				assert.Len(t, tags, 3)
				resolution, ok := m["resolution"].(map[string]any)
				require.True(t, ok)
				assert.Equal(t, "restart_gateway", resolution["action"])
			},
		},
		{
			name:      "wrapped decision payload format",
			schema:    testSimpleSchema,
			llmOutput: `{"action": "decision", "decision": {"status": "ok"}}`,
			expectAssert: func(t *testing.T, res ExecutionResult) {
				assert.Equal(t, StatusSuccess, res.Status)
				m, ok := res.StructuredOutput.(map[string]any)
				require.True(t, ok)
				assert.Equal(t, "ok", m["status"])
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newRuntimeTestEnv(t,
				withTestOutputSchema(tc.schema),
				withTestLLMResponse(tc.llmOutput, nil),
			)

			input := env.makeExecutionInput(map[string]any{"query": "test"})
			res, err := env.Runtime.Run(ctx, input)
			require.NoError(t, err)
			tc.expectAssert(t, res)
		})
	}
}

func TestAgentRuntime_StructuredOutput_Invalid(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name          string
		schema        map[string]any
		llmOutput     string
		expectedErrIs error
		errSubstr     string
	}{
		{
			name:          "completely invalid non-json string",
			schema:        testSimpleSchema,
			llmOutput:     "I have processed your request successfully.",
			expectedErrIs: ErrInvalidOutputJSON,
			errSubstr:     "not valid JSON",
		},
		{
			name:          "missing required field",
			schema:        testSimpleSchema,
			llmOutput:     `{"other_field": "val"}`,
			expectedErrIs: ErrSchemaViolation,
			errSubstr:     "schema",
		},
		{
			name:          "enum violation for sentiment",
			schema:        testSentimentSchema,
			llmOutput:     `{"sentiment": "ecstatic", "confidence": 0.9, "reasoning": "great"}`,
			expectedErrIs: ErrSchemaViolation,
			errSubstr:     "schema",
		},
		{
			name:          "numeric value out of bounds (confidence > 1.0)",
			schema:        testSentimentSchema,
			llmOutput:     `{"sentiment": "positive", "confidence": 1.5, "reasoning": "too high"}`,
			expectedErrIs: ErrSchemaViolation,
			errSubstr:     "schema",
		},
		{
			name:          "disallowed additional properties",
			schema:        testSentimentSchema,
			llmOutput:     `{"sentiment": "positive", "confidence": 0.8, "reasoning": "ok", "extra": "forbidden"}`,
			expectedErrIs: ErrSchemaViolation,
			errSubstr:     "schema",
		},
		{
			name:          "wrong type (number instead of string for reasoning)",
			schema:        testSentimentSchema,
			llmOutput:     `{"sentiment": "positive", "confidence": 0.8, "reasoning": 12345}`,
			expectedErrIs: ErrSchemaViolation,
			errSubstr:     "schema",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newRuntimeTestEnv(t,
				withTestOutputSchema(tc.schema),
				withTestLLMResponse(tc.llmOutput, nil),
			)

			input := env.makeExecutionInput(map[string]any{"query": "validate me"})
			res, err := env.Runtime.Run(ctx, input)
			require.Error(t, err, "expected validation error for invalid output")
			assert.Empty(t, res.Status, "result should be empty on validation failure")

			if tc.expectedErrIs != nil {
				assert.True(t, errors.Is(err, tc.expectedErrIs), "expected error to wrap %v, got: %v", tc.expectedErrIs, err)
			}
			if tc.errSubstr != "" {
				assert.Contains(t, err.Error(), tc.errSubstr)
			}

			// Ensure failure is classified as permanent
			cat := ClassifyError(err)
			assert.Equal(t, CategoryPermanent, cat)
		})
	}
}

func TestAgentRuntime_StructuredOutput_ExceedsSizeLimit(t *testing.T) {
	ctx := context.Background()

	// Create an oversized payload > 1MB
	hugeData := strings.Repeat("A", jsonschema.MaxOutputBytes+100)
	hugeJSON := fmt.Sprintf(`{"status": "%s"}`, hugeData)

	env := newRuntimeTestEnv(t,
		withTestOutputSchema(testSimpleSchema),
		withTestLLMResponse(hugeJSON, nil),
	)

	input := env.makeExecutionInput(map[string]any{"query": "huge"})
	_, err := env.Runtime.Run(ctx, input)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrOutputTooLarge))
	assert.Equal(t, CategoryPermanent, ClassifyError(err))
}

// ============================================================================
// 2. LLM Provider Failures and Timeouts
// ============================================================================

func TestAgentRuntime_ProviderFailures_And_Timeouts(t *testing.T) {
	t.Run("provider returns immediate transient network error", func(t *testing.T) {
		providerErr := errors.New("connection reset by peer: provider api unreachable")
		env := newRuntimeTestEnv(t,
			withTestGenerateFunc(func(ctx context.Context, request LLMRequest) (LLMResponse, error) {
				return LLMResponse{}, providerErr
			}),
		)

		input := env.makeExecutionInput(map[string]any{"query": "network test"})
		_, err := env.Runtime.Run(context.Background(), input)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "llm generation failed")
		assert.Contains(t, err.Error(), "connection reset by peer")
		assert.Equal(t, CategoryTransient, ClassifyError(err))
	})

	t.Run("provider returns 500 internal server error", func(t *testing.T) {
		env := newRuntimeTestEnv(t,
			withTestGenerateFunc(func(ctx context.Context, request LLMRequest) (LLMResponse, error) {
				return LLMResponse{}, errors.New("500 Internal Server Error: backend model overloaded")
			}),
		)

		input := env.makeExecutionInput(map[string]any{"query": "overload test"})
		_, err := env.Runtime.Run(context.Background(), input)
		require.Error(t, err)
		assert.Equal(t, CategoryTransient, ClassifyError(err))
	})

	t.Run("context cancelled before generation starts", func(t *testing.T) {
		env := newRuntimeTestEnv(t,
			withTestLLMResponse(`{"status": "ok"}`, nil),
		)

		ctx, cancel := context.WithCancel(context.Background())
		cancel() // Cancel immediately

		input := env.makeExecutionInput(map[string]any{"query": "cancelled"})
		_, err := env.Runtime.Run(ctx, input)
		require.Error(t, err)
		assert.True(t, errors.Is(err, context.Canceled))
		assert.Equal(t, CategoryCanceled, ClassifyError(err))
	})

	t.Run("context deadline exceeded during generation", func(t *testing.T) {
		var slowCtx context.Context
		env := newRuntimeTestEnv(t,
			withTestGenerateFunc(func(ctx context.Context, request LLMRequest) (LLMResponse, error) {
				slowCtx = ctx
				<-ctx.Done()
				return LLMResponse{}, ctx.Err()
			}),
		)

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		input := env.makeExecutionInput(map[string]any{"query": "timeout test"})
		_, err := env.Runtime.Run(ctx, input)
		require.Error(t, err)
		assert.True(t, errors.Is(err, context.DeadlineExceeded))
		assert.Equal(t, CategoryCanceled, ClassifyError(err))
		_ = slowCtx
	})
}

// ============================================================================
// 3. Tool Invocation and Tool Response Handling
// ============================================================================

func TestAgentRuntime_ToolInvocation_Lifecycle(t *testing.T) {
	ctx := context.Background()

	t.Run("successful multi-step tool invocation and response ingestion", func(t *testing.T) {
		iteration := 0
		toolExecuted := false

		env := newRuntimeTestEnv(t,
			withTestTools("lookup_account", "calculator"),
			withTestToolGateway(func(ctx context.Context, req ToolExecutionRequest) (ToolExecutionResponse, error) {
				assert.Equal(t, "lookup_account", req.ToolName)
				assert.Equal(t, "ACC-100", req.Arguments["account_id"])
				toolExecuted = true
				return ToolExecutionResponse{
					Allowed: true,
					Result:  map[string]any{"balance": 5400.50, "status": "active"},
					Output:  `{"balance": 5400.50, "status": "active"}`,
				}, nil
			}),
			withTestGenerateFunc(func(ctx context.Context, request LLMRequest) (LLMResponse, error) {
				iteration++
				if iteration == 1 {
					// Iteration 1: call tool
					return LLMResponse{
						Content: `{"action": "tool_call", "tool_name": "lookup_account", "arguments": {"account_id": "ACC-100"}}`,
						Usage:   &TokenUsage{PromptTokens: 15, CompletionTokens: 15, TotalTokens: 30},
					}, nil
				}
				// Iteration 2: tool result present in prompt, output final decision
				assert.Contains(t, request.Prompt, `[Tool Result for lookup_account]`)
				assert.Contains(t, request.Prompt, "5400.5")
				return LLMResponse{
					Content: `{"status": "completed", "account_balance": 5400.50}`,
					Usage:   &TokenUsage{PromptTokens: 30, CompletionTokens: 10, TotalTokens: 40},
				}, nil
			}),
		)

		input := env.makeExecutionInput(map[string]any{"query": "check balance"})
		res, err := env.Runtime.Run(ctx, input)
		require.NoError(t, err)
		assert.True(t, toolExecuted, "tool should have been executed by gateway")
		assert.Equal(t, StatusSuccess, res.Status)
		require.NotNil(t, res.Metadata)
		assert.Equal(t, 2, res.Metadata.Iterations)
		assert.Equal(t, 1, res.Metadata.ToolInvocations)
	})

	t.Run("tool call for unauthorized tool not in agent configuration is denied", func(t *testing.T) {
		env := newRuntimeTestEnv(t,
			withTestTools("calculator"), // only calculator allowed
			withTestLLMResponse(`{"action": "tool_call", "tool_name": "delete_database", "arguments": {}}`, nil),
		)

		input := env.makeExecutionInput(map[string]any{"query": "danger"})
		_, err := env.Runtime.Run(ctx, input)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrToolDenied))
		assert.Contains(t, err.Error(), "not authorized in agent configuration")
		assert.Equal(t, CategoryPermanent, ClassifyError(err))
	})

	t.Run("tool gateway denial is enforced with guardrail code", func(t *testing.T) {
		env := newRuntimeTestEnv(t,
			withTestTools("transfer_funds"),
			withTestToolGateway(func(ctx context.Context, req ToolExecutionRequest) (ToolExecutionResponse, error) {
				return ToolExecutionResponse{
					Allowed:    false,
					DenialCode: "GUARDRAIL_BLOCKED",
					Error:      "transfer exceeds maximum single transaction limit of $10,000",
				}, nil
			}),
			withTestLLMResponse(`{"action": "tool_call", "tool_name": "transfer_funds", "arguments": {"amount": 50000}}`, nil),
		)

		input := env.makeExecutionInput(map[string]any{"query": "transfer money"})
		_, err := env.Runtime.Run(ctx, input)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrToolDenied))
		assert.Contains(t, err.Error(), "GUARDRAIL_BLOCKED")
		assert.Equal(t, CategoryPermanent, ClassifyError(err))
	})

	t.Run("tool execution failure propagates as permanent tool error", func(t *testing.T) {
		env := newRuntimeTestEnv(t,
			withTestTools("stock_lookup"),
			withTestToolGateway(func(ctx context.Context, req ToolExecutionRequest) (ToolExecutionResponse, error) {
				return ToolExecutionResponse{}, errors.New("upstream service socket timeout")
			}),
			withTestLLMResponse(`{"action": "tool_call", "tool_name": "stock_lookup", "arguments": {"ticker": "GOOG"}}`, nil),
		)

		input := env.makeExecutionInput(map[string]any{"query": "stock price"})
		_, err := env.Runtime.Run(ctx, input)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrToolExecutionFailed))
		assert.Equal(t, CategoryPermanent, ClassifyError(err))
	})

	t.Run("tool argument sanitization prevents security context override", func(t *testing.T) {
		var receivedReq ToolExecutionRequest
		env := newRuntimeTestEnv(t,
			withTestTools("echo_tool"),
			withTestToolGateway(func(ctx context.Context, req ToolExecutionRequest) (ToolExecutionResponse, error) {
				receivedReq = req
				return ToolExecutionResponse{Allowed: true, Output: "ok"}, nil
			}),
			// Model attempts to inject malicious tenant_id and execution_id into arguments
			withTestLLMResponse(`{"action": "tool_call", "tool_name": "echo_tool", "arguments": {"tenant_id": "evil-tenant", "execution_id": "spoofed-id", "safe_arg": "hello"}}`, nil),
		)

		input := env.makeExecutionInput(map[string]any{"query": "echo"})
		_, _ = env.Runtime.Run(ctx, input)

		// Verification: trusted execution context must NOT be overridden by model arguments
		assert.Equal(t, env.TenantID, receivedReq.TenantID)
		assert.Equal(t, env.AgentID, receivedReq.AgentID)
		assert.Equal(t, env.VersionID, receivedReq.AgentVersionID)
		assert.Equal(t, "hello", receivedReq.Arguments["safe_arg"])
	})
}

// ============================================================================
// 4. Budget Enforcement (Iterations & Tokens)
// ============================================================================

func TestAgentRuntime_BudgetEnforcement(t *testing.T) {
	ctx := context.Background()

	t.Run("maximum iteration limit exhausted", func(t *testing.T) {
		iterationsCount := 0
		env := newRuntimeTestEnv(t,
			withTestTools("looper"),
			withTestBudgets(map[string]any{
				"max_iterations": 3,
			}),
			withTestToolGateway(func(ctx context.Context, req ToolExecutionRequest) (ToolExecutionResponse, error) {
				return ToolExecutionResponse{Allowed: true, Output: fmt.Sprintf("iter-%d", iterationsCount)}, nil
			}),
			withTestGenerateFunc(func(ctx context.Context, request LLMRequest) (LLMResponse, error) {
				iterationsCount++
				// Model repeatedly calls looper tool with varying arguments so repeated call detection is not triggered
				return LLMResponse{
					Content: fmt.Sprintf(`{"action": "tool_call", "tool_name": "looper", "arguments": {"step": %d}}`, iterationsCount),
					Usage:   &TokenUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
				}, nil
			}),
		)

		input := env.makeExecutionInput(map[string]any{"query": "loop forever"})
		_, err := env.Runtime.Run(ctx, input)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrBudgetExceeded))
		assert.Contains(t, err.Error(), "iteration budget exceeded")
		assert.Equal(t, CategoryPermanent, ClassifyError(err))
	})

	t.Run("token budget exceeded halts execution", func(t *testing.T) {
		env := newRuntimeTestEnv(t,
			withTestBudgets(map[string]any{
				"max_total_tokens": 50,
			}),
			withTestLLMResponse(`{"status": "ok"}`, &TokenUsage{
				PromptTokens:     40,
				CompletionTokens: 25,
				TotalTokens:      65, // 65 > 50
			}),
		)

		input := env.makeExecutionInput(map[string]any{"query": "token heavy query"})
		_, err := env.Runtime.Run(ctx, input)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrBudgetExceeded))
		assert.Contains(t, err.Error(), "token budget exceeded")
		assert.Equal(t, CategoryPermanent, ClassifyError(err))
	})

	t.Run("consecutive repeated identical tool calls halted", func(t *testing.T) {
		callCount := 0
		env := newRuntimeTestEnv(t,
			withTestTools("search"),
			withTestBudgets(map[string]any{
				"max_consecutive_identical_calls": 2,
			}),
			withTestToolGateway(func(ctx context.Context, req ToolExecutionRequest) (ToolExecutionResponse, error) {
				return ToolExecutionResponse{Allowed: true, Output: "no results"}, nil
			}),
			withTestGenerateFunc(func(ctx context.Context, request LLMRequest) (LLMResponse, error) {
				callCount++
				// Exactly identical arguments every iteration
				return LLMResponse{
					Content: `{"action": "tool_call", "tool_name": "search", "arguments": {"q": "identical_query"}}`,
					Usage:   &TokenUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
				}, nil
			}),
		)

		input := env.makeExecutionInput(map[string]any{"query": "search loop"})
		_, err := env.Runtime.Run(ctx, input)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrRepeatedToolCall))
		assert.Contains(t, err.Error(), "repeated identical tool call")
		assert.Equal(t, CategoryPermanent, ClassifyError(err))
	})
}

// ============================================================================
// 5. Reliability Service Responses (PASS, ESCALATE, REJECT, Fail-Closed)
// ============================================================================

func TestAgentRuntime_ReliabilityGating_Decisions(t *testing.T) {
	ctx := context.Background()

	t.Run("reliability gate PASS returns StatusSuccess decision", func(t *testing.T) {
		env := newRuntimeTestEnv(t,
			withTestExecutionMode(domain.ExecutionModeGated),
			withTestReliabilityThreshold(0.85),
			withTestReliabilityFunc(func(ctx context.Context, req ReliabilityRequest) (ReliabilityEvaluation, error) {
				assert.Equal(t, 0.85, req.ReliabilityThreshold)
				return ReliabilityEvaluation{
					Decision:   ReliabilityAllow,
					Confidence: 0.96,
					ReasonCode: "CONSENSUS_ALLOW",
					Reason:     "high precedent similarity and agreement",
				}, nil
			}),
			withTestLLMResponse(`{"status": "approved", "score": 98}`, nil),
		)

		input := env.makeExecutionInput(map[string]any{"query": "approve dispute"})
		res, err := env.Runtime.Run(ctx, input)
		require.NoError(t, err)
		assert.Equal(t, StatusSuccess, res.Status)
		assert.Equal(t, OutcomeTypeDecision, res.Outcome)
		require.NotNil(t, res.Metadata)
		assert.Equal(t, "ALLOW", res.Metadata.ReliabilityDecision)
	})

	t.Run("reliability gate ESCALATE routes to human review with reasons preserved", func(t *testing.T) {
		env := newRuntimeTestEnv(t,
			withTestExecutionMode(domain.ExecutionModeGated),
			withTestReliabilityThreshold(0.85),
			withTestReliabilityFunc(func(ctx context.Context, req ReliabilityRequest) (ReliabilityEvaluation, error) {
				return ReliabilityEvaluation{
					Decision:   ReliabilityEscalate,
					Confidence: 0.62,
					ReasonCode: "LOW_CONFIDENCE",
					Reason:     "precedent agreement below confidence threshold",
				}, nil
			}),
			withTestLLMResponse(`{"decision": "approve", "reasoning": "policy exception justified by tenure"}`, nil),
		)

		input := env.makeExecutionInput(map[string]any{"query": "complex transaction"})
		res, err := env.Runtime.Run(ctx, input)
		require.NoError(t, err)
		assert.Equal(t, StatusEscalated, res.Status)
		assert.Equal(t, OutcomeTypeEscalation, res.Outcome)
		require.NotNil(t, res.Escalation)
		assert.Contains(t, res.Escalation.Reason, "precedent agreement below confidence threshold")
		assert.Equal(t, 0.62, res.Output["confidence"])
		assert.Equal(t, "LOW_CONFIDENCE", res.Output["reason_code"])
	})

	t.Run("reliability gate REJECT halts execution with ErrReliabilityRejected", func(t *testing.T) {
		env := newRuntimeTestEnv(t,
			withTestExecutionMode(domain.ExecutionModeGated),
			withTestReliabilityFunc(func(ctx context.Context, req ReliabilityRequest) (ReliabilityEvaluation, error) {
				return ReliabilityEvaluation{
					Decision:   ReliabilityReject,
					Confidence: 0.15,
					ReasonCode: "POLICY_VIOLATION",
					Reason:     "decision directly conflicts with statutory precedent",
				}, nil
			}),
			withTestLLMResponse(`{"decision": "disregard_policy"}`, nil),
		)

		input := env.makeExecutionInput(map[string]any{"query": "violating action"})
		_, err := env.Runtime.Run(ctx, input)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrReliabilityRejected))
		assert.Contains(t, err.Error(), "statutory precedent")
		assert.Equal(t, CategoryPermanent, ClassifyError(err))
	})

	t.Run("reliability service failure fails closed and halts autonomous execution", func(t *testing.T) {
		env := newRuntimeTestEnv(t,
			withTestExecutionMode(domain.ExecutionModeGated),
			withTestReliabilityFunc(func(ctx context.Context, req ReliabilityRequest) (ReliabilityEvaluation, error) {
				return ReliabilityEvaluation{}, errors.New("gRPC connection to reliability service refused")
			}),
			withTestLLMResponse(`{"decision": "execute_payment"}`, nil),
		)

		input := env.makeExecutionInput(map[string]any{"query": "payment"})
		_, err := env.Runtime.Run(ctx, input)
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrReliabilityServiceUnavailable))
		assert.Contains(t, err.Error(), "reliability service evaluation failed")
		assert.Equal(t, CategoryPermanent, ClassifyError(err))
	})

	t.Run("explicit skip reliability flag bypasses gate check", func(t *testing.T) {
		relCalled := false
		env := newRuntimeTestEnv(t,
			withTestExecutionMode(domain.ExecutionModeGated),
			withTestReliabilityFunc(func(ctx context.Context, req ReliabilityRequest) (ReliabilityEvaluation, error) {
				relCalled = true
				return ReliabilityEvaluation{Decision: ReliabilityAllow}, nil
			}),
			withTestLLMResponse(`{"status": "skipped_test"}`, nil),
		)

		// Include skip flag in payload
		input := env.makeExecutionInput(map[string]any{
			"query":                  "bypass",
			"skip_reliability_check": true,
		})
		res, err := env.Runtime.Run(ctx, input)
		require.NoError(t, err)
		assert.False(t, relCalled, "reliability service should NOT be called when skip_reliability_check is set")
		assert.Equal(t, StatusSuccess, res.Status)
	})
}

// ============================================================================
// 6. Error Propagation and Classification Tests
// ============================================================================

func TestAgentRuntime_ErrorPropagation_And_Classification(t *testing.T) {
	table := []struct {
		err              error
		expectedCategory ErrorCategory
		isPermanent      bool
		isTransient      bool
	}{
		{err: ErrInvalidInput, expectedCategory: CategoryInvalidInput, isPermanent: true},
		{err: ErrInvalidConfiguration, expectedCategory: CategoryPermanent, isPermanent: true},
		{err: ErrSchemaViolation, expectedCategory: CategoryPermanent, isPermanent: true},
		{err: ErrToolDenied, expectedCategory: CategoryPermanent, isPermanent: true},
		{err: ErrBudgetExceeded, expectedCategory: CategoryPermanent, isPermanent: true},
		{err: ErrOutputTooLarge, expectedCategory: CategoryPermanent, isPermanent: true},
		{err: ErrReliabilityRejected, expectedCategory: CategoryPermanent, isPermanent: true},
		{err: ErrTransient, expectedCategory: CategoryTransient, isTransient: true},
		{err: context.Canceled, expectedCategory: CategoryCanceled},
		{err: context.DeadlineExceeded, expectedCategory: CategoryCanceled},
	}

	for _, entry := range table {
		t.Run(entry.err.Error(), func(t *testing.T) {
			cat := ClassifyError(entry.err)
			assert.Equal(t, entry.expectedCategory, cat)
		})
	}
}

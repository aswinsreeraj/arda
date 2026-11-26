package temporal_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aswinsreeraj/arda/pkg/agentruntime"
	"github.com/aswinsreeraj/arda/pkg/temporal"
	"github.com/aswinsreeraj/arda/pkg/toolgateway"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// TestWorkerRecovery_GovernedExecution_WorkerTerminationAndRestart verifies that a workflow
// interrupted by a worker crash resumes cleanly on a replacement worker without duplicating
// governed external actions.
func TestWorkerRecovery_GovernedExecution_WorkerTerminationAndRestart(t *testing.T) {
	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()

	env := setupGovernedTestEnv(t, tenantID, agentID, versionID, 1000.0)

	// Mock LLM: tool execution followed by escalation on subsequent turn
	env.MockLLM.GenerateFunc = func(ctx context.Context, req agentruntime.LLMRequest) (agentruntime.LLMResponse, error) {
		if strings.Contains(req.Prompt, "[Tool Result for reverse_transaction]:") {
			return agentruntime.LLMResponse{
				Content: `{"action": "escalate", "reason": "High-value transaction reversal requires supervisor approval", "target": "supervisor_alice"}`,
				Model:   "mock-supervisor-model",
			}, nil
		}

		return agentruntime.LLMResponse{
			Content: `{"action": "tool_call", "name": "reverse_transaction", "arguments": {"transaction_id": "tx_1001", "amount": 150.0, "reason": "unauthorized billing"}}`,
			Model:   "mock-tool-caller",
		}, nil
	}

	taskQueue := fmt.Sprintf("queue-recovery-%s", uuid.New().String()[:8])
	cfg := temporal.ConfigFromEnv()
	cfg.TaskQueue = taskQueue

	c, err := temporal.NewClient(cfg)
	if err != nil {
		t.Skipf("skipping live temporal worker recovery test: connection failed: %v", err)
	}
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	_, err = c.RawClient().CheckHealth(ctx, &client.CheckHealthRequest{})
	if err != nil {
		t.Skipf("skipping live temporal worker recovery test: server not healthy: %v", err)
	}

	// Start initial worker
	worker1, err := temporal.NewWorker(cfg, c.RawClient(), temporal.WithAgentRuntime(env.Runtime))
	require.NoError(t, err)

	err = worker1.Start()
	require.NoError(t, err, "worker 1 must start successfully")

	// Start durable execution
	workflowID := fmt.Sprintf("wf-gov-recovery-%s", uuid.New().String()[:8])
	input := temporal.AgentExecutionInput{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    workflowID,
		Mode:           "async",
		ModeType:       "durable",
		ExecutionMode:  "autonomous",
		ExecutionInput: map[string]any{
			"transaction_id": "tx_1001",
		},
	}

	run, err := c.StartAgentExecutionWorkflow(ctx, workflowID, input)
	require.NoError(t, err)

	// Await tool execution by Worker 1
	require.Eventually(t, func() bool {
		return env.Simulator.CallCount("reverse_transaction") == 1
	}, 10*time.Second, 100*time.Millisecond, "Worker 1 should execute reverse_transaction on simulator")

	assert.Equal(t, 1, env.Simulator.CallCount("reverse_transaction"))

	// Verify invocation record is marked complete in idempotency store
	invID, err := toolgateway.DeriveInvocationID(workflowID, "reverse_transaction", map[string]any{
		"transaction_id": "tx_1001",
		"amount":         150.0,
		"reason":         "unauthorized billing",
	})
	require.NoError(t, err)

	inv, err := env.ToolStore.GetInvocation(ctx, tenantID, invID)
	require.NoError(t, err)
	require.NotNil(t, inv)
	assert.Equal(t, toolgateway.StatusCompleted, inv.Status)

	// Simulate worker crash while workflow waits for human review
	t.Logf("Simulating worker crash: terminating Worker 1...")
	worker1.Stop()
	time.Sleep(300 * time.Millisecond)

	// Restart: launch Worker 2 on the same task queue
	t.Logf("Restarting worker: launching Worker 2 on task queue %s...", taskQueue)
	worker2, err := temporal.NewWorker(cfg, c.RawClient(), temporal.WithAgentRuntime(env.Runtime))
	require.NoError(t, err)

	err = worker2.Start()
	require.NoError(t, err, "worker 2 must start successfully")
	defer worker2.Stop()

	// Signal human approval to the waiting workflow
	resolution := temporal.HumanResolutionSignalPayload{
		CaseID:           "case-recov-01",
		Decision:         "approve",
		FinalDecision:    "APPROVE",
		ResolutionReason: "Approved following verified supervisor audit",
		ReviewerID:       "supervisor_alice",
	}

	err = c.RawClient().SignalWorkflow(ctx, workflowID, "", temporal.HumanReviewSignalName, resolution)
	require.NoError(t, err, "signaling workflow after worker restart must succeed")

	// Wait for workflow completion on Worker 2
	var result temporal.AgentExecutionResult
	err = run.Get(ctx, &result)
	require.NoError(t, err, "workflow must resume and complete on Worker 2")

	assert.Equal(t, "RESOLVED", result.Status)
	assert.Equal(t, "APPROVE", result.Output["final_decision"])
	assert.Equal(t, "supervisor_alice", result.Output["reviewer_id"])

	// Assert idempotency: tool must not have executed twice
	assert.Equal(t, 1, env.Simulator.CallCount("reverse_transaction"),
		"Tool action must not be executed twice across worker crash and restart")

	// Replay history to confirm deterministic workflow execution
	replayer := worker.NewWorkflowReplayer()
	replayer.RegisterWorkflow(temporal.AgentExecutionWorkflow)
	err = replayer.ReplayWorkflowExecution(ctx, c.RawClient().WorkflowService(), nil, cfg.Namespace, workflow.Execution{
		ID:    workflowID,
		RunID: run.GetRunID(),
	})
	require.NoError(t, err, "Workflow history must replay cleanly without non-determinism errors")
}

// -----------------------------------------------------------------------------
// TestWorkerRecovery_ActivityRetry_IdempotentToolExecution
// Tests that if an activity crashes or retries after external tool execution,
// the Tool Gateway recognizes the completed invocation and returns the cached result,
// preventing duplicate execution on the simulated MCP server.
// -----------------------------------------------------------------------------
func TestWorkerRecovery_ActivityRetry_IdempotentToolExecution(t *testing.T) {
	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()

	env := setupGovernedTestEnv(t, tenantID, agentID, versionID, 1000.0)

	execID := "exec-retry-idempotency-test"
	toolReq := agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    execID,
		ToolName:       "reverse_transaction",
		Arguments: map[string]any{
			"transaction_id": "tx_1002",
			"amount":         42.50,
			"reason":         "item returned",
		},
	}

	ctx := context.Background()

	// Initial execution by Worker 1
	resp1, err := env.ToolGateway.ExecuteTool(ctx, toolReq)
	require.NoError(t, err)
	require.True(t, resp1.Allowed)
	assert.Equal(t, 1, env.Simulator.CallCount("reverse_transaction"))

	// Retried execution by Worker 2 (identical execution ID, tool name, and arguments)
	resp2, err := env.ToolGateway.ExecuteTool(ctx, toolReq)
	require.NoError(t, err)
	require.True(t, resp2.Allowed)

	// Outputs must match exactly
	assert.Equal(t, resp1.Output, resp2.Output)

	// External MCP server call count MUST remain 1
	assert.Equal(t, 1, env.Simulator.CallCount("reverse_transaction"),
		"Retried tool invocation must be deduplicated by Tool Gateway idempotency store")
}

// -----------------------------------------------------------------------------
// TestWorkerRecovery_StableActionIdentity
// Verifies that:
// 1. Every governed write action generates a deterministic, stable action identity.
// 2. Argument alterations under the same invocation key are detected as conflicts.
// -----------------------------------------------------------------------------
func TestWorkerRecovery_StableActionIdentity(t *testing.T) {
	execID := "exec-stable-action-01"
	toolName := "reverse_transaction"
	args := map[string]any{
		"transaction_id": "tx_1001",
		"amount":         200.0,
		"reason":         "fraudulent activity",
	}

	// 1. Invocation ID must be stable and deterministic
	id1, err := toolgateway.DeriveInvocationID(execID, toolName, args)
	require.NoError(t, err)
	id2, err := toolgateway.DeriveInvocationID(execID, toolName, args)
	require.NoError(t, err)
	assert.Equal(t, id1, id2, "invocation IDs must match across invocations")

	// 2. Hash of arguments must match across different map key insertion orders
	args1 := map[string]any{"a": "1", "b": 2.0}
	args2 := map[string]any{"b": 2.0, "a": "1"}
	hash1, err := toolgateway.HashArguments(args1)
	require.NoError(t, err)
	hash2, err := toolgateway.HashArguments(args2)
	require.NoError(t, err)
	assert.Equal(t, hash1, hash2, "argument hashes must be order-invariant")

	// 3. Different arguments under the same invocation key trigger conflict
	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()
	env := setupGovernedTestEnv(t, tenantID, agentID, versionID, 1000.0)

	ctx := context.Background()
	req1 := agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    execID,
		ToolName:       toolName,
		Arguments: map[string]any{
			"_idempotency_key": "custom-key-1",
			"transaction_id":   "tx_1001",
			"amount":           100.0,
			"reason":           "original reason",
		},
	}
	resp1, err := env.ToolGateway.ExecuteTool(ctx, req1)
	require.NoError(t, err)
	assert.True(t, resp1.Allowed)

	// Modified arguments with the same idempotency key
	req2 := agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    execID,
		ToolName:       toolName,
		Arguments: map[string]any{
			"_idempotency_key": "custom-key-1",
			"transaction_id":   "tx_1001",
			"amount":           999.0, // Modified!
			"reason":           "tampered reason",
		},
	}
	resp2, err := env.ToolGateway.ExecuteTool(ctx, req2)
	require.NoError(t, err)
	assert.False(t, resp2.Allowed, "tampered arguments under same idempotency key must be rejected")
	assert.Equal(t, toolgateway.DenialCodeIdempotencyConflict, resp2.DenialCode)
}

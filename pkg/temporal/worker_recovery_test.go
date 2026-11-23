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

// -----------------------------------------------------------------------------
// TestWorkerRecovery_GovernedExecution_WorkerTerminationAndRestart
// Exercises:
// 1. Starts durable agent execution.
// 2. Allows workflow to execute governed tool action (reverse_transaction).
// 3. Worker 1 terminates (worker.Stop()) while workflow is in progress.
// 4. Worker 2 starts on the exact same task queue (restart).
// 5. Workflow resumes on Worker 2.
// 6. Verifies previously completed action was NOT executed twice (call count == 1).
// -----------------------------------------------------------------------------
func TestWorkerRecovery_GovernedExecution_WorkerTerminationAndRestart(t *testing.T) {
	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()

	// 1. Setup governed environment with simulated MCP transaction server
	env := setupGovernedTestEnv(t, tenantID, agentID, versionID, 1000.0)

	// Configure mock LLM behavior:
	// Turn 1: Invokes reverse_transaction on MCP simulator
	// Turn 2: Once tool output is in prompt, returns Escalated (requires human review)
	env.MockLLM.GenerateFunc = func(ctx context.Context, req agentruntime.LLMRequest) (agentruntime.LLMResponse, error) {
		if strings.Contains(req.Prompt, "[Tool Result for reverse_transaction]:") {
			return agentruntime.LLMResponse{
				Content: `{"action": "escalate", "reason": "High-value transaction reversal requires supervisor approval", "target": "supervisor_alice"}`,
				Model:   "mock-supervisor-model",
			}, nil
		}

		// Initial turn: call reverse_transaction
		return agentruntime.LLMResponse{
			Content: `{"action": "tool_call", "name": "reverse_transaction", "arguments": {"transaction_id": "tx_1001", "amount": 150.0, "reason": "unauthorized billing"}}`,
			Model:   "mock-tool-caller",
		}, nil
	}

	taskQueue := fmt.Sprintf("queue-recovery-%s", uuid.New().String()[:8])
	cfg := temporal.ConfigFromEnv()
	cfg.TaskQueue = taskQueue

	// Connect to local Temporal server or skip cleanly if offline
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

	// 2. Initialize and start Worker 1
	worker1, err := temporal.NewWorker(cfg, c.RawClient(), temporal.WithAgentRuntime(env.Runtime))
	require.NoError(t, err)

	err = worker1.Start()
	require.NoError(t, err, "worker 1 must start successfully")

	// 3. Start durable execution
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

	// 4. Wait until Worker 1 processes the governed tool call
	require.Eventually(t, func() bool {
		return env.Simulator.CallCount("reverse_transaction") == 1
	}, 10*time.Second, 100*time.Millisecond, "Worker 1 should execute reverse_transaction on simulator")

	assert.Equal(t, 1, env.Simulator.CallCount("reverse_transaction"),
		"Worker 1 must have executed reverse_transaction exactly once")

	// Verify invocation record in tool store is completed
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

	// 5. TERMINATE WORKER 1 while execution is paused awaiting human review
	t.Logf("Simulating worker crash: terminating Worker 1...")
	worker1.Stop()

	// Verify Worker 1 is stopped by giving time for shutdown
	time.Sleep(300 * time.Millisecond)

	// 6. RESTART WORKER (Start Worker 2 on the exact same task queue)
	t.Logf("Restarting worker: launching Worker 2 on task queue %s...", taskQueue)
	worker2, err := temporal.NewWorker(cfg, c.RawClient(), temporal.WithAgentRuntime(env.Runtime))
	require.NoError(t, err)

	err = worker2.Start()
	require.NoError(t, err, "worker 2 must start successfully")
	defer worker2.Stop()

	// 7. Deliver human review resolution signal to the waiting workflow
	resolution := temporal.HumanResolutionSignalPayload{
		CaseID:           "case-recov-01",
		Decision:         "approve",
		FinalDecision:    "APPROVE",
		ResolutionReason: "Approved following verified supervisor audit",
		ReviewerID:       "supervisor_alice",
	}

	err = c.RawClient().SignalWorkflow(ctx, workflowID, "", temporal.HumanReviewSignalName, resolution)
	require.NoError(t, err, "signaling workflow after worker restart must succeed")

	// 8. Wait for workflow to finish execution on Worker 2
	var result temporal.AgentExecutionResult
	err = run.Get(ctx, &result)
	require.NoError(t, err, "workflow must resume and complete on Worker 2")

	assert.Equal(t, "RESOLVED", result.Status)
	assert.Equal(t, "APPROVE", result.Output["final_decision"])
	assert.Equal(t, "supervisor_alice", result.Output["reviewer_id"])

	// 9. CRITICAL VERIFICATION: Ensure previously completed action was NOT executed twice
	assert.Equal(t, 1, env.Simulator.CallCount("reverse_transaction"),
		"CRITICAL IDEMPOTENCY GUARANTEE: Tool action must NOT be executed twice across worker crash and restart")

	// 10. REPLAY DETERMINISM VERIFICATION:
	// Use Temporal's WorkflowReplayer to replay the entire completed workflow history from the Temporal cluster.
	// This formally proves workflow determinism and verifies replay safety.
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

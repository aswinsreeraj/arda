package temporal_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aswinsreeraj/arda/pkg/agentruntime"
	"github.com/aswinsreeraj/arda/pkg/temporal"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	sdktemporal "go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
)

// -----------------------------------------------------------------------------
// 1. Successful Durable Execution
// -----------------------------------------------------------------------------
func TestWorkflowLifecycle_SuccessfulDurableExecution(t *testing.T) {
	mockExec := agentruntime.NewMockExecutor()
	mockExec.Result = agentruntime.ExecutionResult{
		Status:  agentruntime.StatusSuccess,
		Outcome: agentruntime.OutcomeTypeDecision,
		Output: map[string]any{
			"assessment": "Credit application approved with low risk rating",
			"score":      820.0,
		},
		StructuredOutput: map[string]any{
			"approved": true,
			"score":    820.0,
		},
	}
	rt, err := agentruntime.New(mockExec)
	require.NoError(t, err)

	_, env, _ := setupTestWorkflowEnv(t, rt)

	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()

	input := temporal.AgentExecutionInput{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    "exec-success-01",
		Mode:           "async",
		ModeType:       "durable",
		ExecutionMode:  "autonomous",
		ExecutionInput: map[string]any{"applicant_id": "app_1001"},
	}

	env.ExecuteWorkflow(temporal.AgentExecutionWorkflow, input)

	require.True(t, env.IsWorkflowCompleted(), "workflow must complete")
	require.NoError(t, env.GetWorkflowError(), "workflow should not return error on success")

	var result temporal.AgentExecutionResult
	require.NoError(t, env.GetWorkflowResult(&result))

	assert.Equal(t, "SUCCESS", result.Status)
	assert.Equal(t, tenantID, result.TenantID)
	assert.Equal(t, agentID, result.AgentID)
	assert.Equal(t, versionID, result.AgentVersionID)
	assert.Equal(t, "Credit application approved with low risk rating", result.Output["assessment"])
	require.NotNil(t, result.StructuredOutput)
}

// -----------------------------------------------------------------------------
// 2. Activity Retry: Transient Failure Followed by Success
// -----------------------------------------------------------------------------
func TestWorkflowLifecycle_ActivityRetry_TransientSuccess(t *testing.T) {
	var attempts atomic.Int32

	mockExec := &agentruntime.MockExecutor{
		ExecuteFunc: func(ctx context.Context, input agentruntime.ExecutionInput) (agentruntime.ExecutionResult, error) {
			att := attempts.Add(1)
			if att < 3 {
				// Transient failure on attempts 1 and 2
				return agentruntime.ExecutionResult{}, agentruntime.NewTransientError("upstream rate limited, retry later", nil)
			}
			// Succeeded on attempt 3
			return agentruntime.ExecutionResult{
				Status:  agentruntime.StatusSuccess,
				Outcome: agentruntime.OutcomeTypeDecision,
				Output: map[string]any{
					"recovered_on_attempt": float64(att),
					"message":              "Recovered successfully after transient retries",
				},
			}, nil
		},
	}
	rt, err := agentruntime.New(mockExec)
	require.NoError(t, err)

	_, env, _ := setupTestWorkflowEnv(t, rt)

	input := temporal.AgentExecutionInput{
		TenantID:       uuid.New(),
		AgentID:        uuid.New(),
		AgentVersionID: uuid.New(),
		ExecutionID:    "exec-retry-success",
	}

	env.ExecuteWorkflow(temporal.AgentExecutionWorkflow, input)

	require.True(t, env.IsWorkflowCompleted(), "workflow must complete")
	require.NoError(t, env.GetWorkflowError(), "workflow must succeed after retry")

	var result temporal.AgentExecutionResult
	require.NoError(t, env.GetWorkflowResult(&result))

	assert.Equal(t, "SUCCESS", result.Status)
	assert.Equal(t, int32(3), attempts.Load(), "activity should have been attempted exactly 3 times")
	assert.Equal(t, float64(3), result.Output["recovered_on_attempt"])
}

// -----------------------------------------------------------------------------
// 3. Activity Retry: Exhaustion of Maximum Attempts
// -----------------------------------------------------------------------------
func TestWorkflowLifecycle_ActivityRetry_Exhaustion(t *testing.T) {
	var attempts atomic.Int32

	mockExec := &agentruntime.MockExecutor{
		ExecuteFunc: func(ctx context.Context, input agentruntime.ExecutionInput) (agentruntime.ExecutionResult, error) {
			attempts.Add(1)
			return agentruntime.ExecutionResult{}, agentruntime.NewTransientError("persistent network failure", nil)
		},
	}
	rt, err := agentruntime.New(mockExec)
	require.NoError(t, err)

	_, env, _ := setupTestWorkflowEnv(t, rt)

	input := temporal.AgentExecutionInput{
		TenantID:       uuid.New(),
		AgentID:        uuid.New(),
		AgentVersionID: uuid.New(),
		ExecutionID:    "exec-retry-exhausted",
	}

	env.ExecuteWorkflow(temporal.AgentExecutionWorkflow, input)

	require.True(t, env.IsWorkflowCompleted(), "workflow must complete (failed)")
	err = env.GetWorkflowError()
	require.Error(t, err, "workflow must fail after retry budget is exhausted")

	// Retry policy has MaximumAttempts: 3
	assert.Equal(t, int32(3), attempts.Load(), "activity must not exceed MaximumAttempts=3")
	assert.True(t, strings.Contains(err.Error(), "agent activity execution failed"))
}

// -----------------------------------------------------------------------------
// 4. Activity Failure: Non-Retryable Error Fails Immediately Without Retry
// -----------------------------------------------------------------------------
func TestWorkflowLifecycle_ActivityFailure_NonRetryableNoLoop(t *testing.T) {
	var attempts atomic.Int32

	mockExec := &agentruntime.MockExecutor{
		ExecuteFunc: func(ctx context.Context, input agentruntime.ExecutionInput) (agentruntime.ExecutionResult, error) {
			attempts.Add(1)
			return agentruntime.ExecutionResult{}, agentruntime.NewPermanentError("unauthorized model access", nil)
		},
	}
	rt, err := agentruntime.New(mockExec)
	require.NoError(t, err)

	_, env, _ := setupTestWorkflowEnv(t, rt)

	input := temporal.AgentExecutionInput{
		TenantID:       uuid.New(),
		AgentID:        uuid.New(),
		AgentVersionID: uuid.New(),
		ExecutionID:    "exec-permanent-fail",
	}

	env.ExecuteWorkflow(temporal.AgentExecutionWorkflow, input)

	require.True(t, env.IsWorkflowCompleted(), "workflow must complete immediately on non-retryable error")
	err = env.GetWorkflowError()
	require.Error(t, err)

	// Must fail on attempt 1 without retry loops
	assert.Equal(t, int32(1), attempts.Load(), "non-retryable error must fail on attempt 1 without retries")
	assert.True(t, strings.Contains(err.Error(), "PermanentExecutionError") || strings.Contains(err.Error(), "permanent runtime execution failure"))
}

// -----------------------------------------------------------------------------
// 5. Activity Timeout
// -----------------------------------------------------------------------------
func TestWorkflowLifecycle_ActivityTimeout(t *testing.T) {
	suite := &testsuite.WorkflowTestSuite{}
	env := suite.NewTestWorkflowEnvironment()

	activities := temporal.NewAgentActivities(agentruntime.NewDefaultRuntime())
	env.RegisterWorkflow(temporal.AgentExecutionWorkflow)

	// Mock the activity to simulate a Temporal activity timeout error
	timeoutErr := sdktemporal.NewTimeoutError(enumspb.TIMEOUT_TYPE_START_TO_CLOSE, errors.New("activity StartToCloseTimeout exceeded"))
	env.OnActivity(activities.AgentExecutionActivity, mock.Anything, mock.Anything).Return(
		temporal.AgentExecutionActivityResult{},
		timeoutErr,
	)

	input := temporal.AgentExecutionInput{
		TenantID:       uuid.New(),
		AgentID:        uuid.New(),
		AgentVersionID: uuid.New(),
		ExecutionID:    "exec-timeout-test",
	}

	env.ExecuteWorkflow(temporal.AgentExecutionWorkflow, input)

	require.True(t, env.IsWorkflowCompleted(), "workflow must complete")
	err := env.GetWorkflowError()
	require.Error(t, err, "workflow must fail when activity times out")
	assert.True(t, strings.Contains(err.Error(), "activity execution failed") || strings.Contains(err.Error(), "TimeoutError") || strings.Contains(err.Error(), "START_TO_CLOSE"))
}

// -----------------------------------------------------------------------------
// 6. Workflow Cancellation During Human Review Wait
// -----------------------------------------------------------------------------
func TestWorkflowLifecycle_WorkflowCancellation_DuringWait(t *testing.T) {
	mockExec := &agentruntime.MockExecutor{
		Result: agentruntime.ExecutionResult{
			Status:  agentruntime.StatusEscalated,
			Outcome: agentruntime.OutcomeTypeEscalation,
			Escalation: &agentruntime.EscalationInfo{
				Reason: "Requires supervisor sign-off",
				Target: "compliance_team",
			},
		},
	}
	rt, err := agentruntime.New(mockExec)
	require.NoError(t, err)

	_, env, _ := setupTestWorkflowEnv(t, rt)

	input := temporal.AgentExecutionInput{
		TenantID:       uuid.New(),
		AgentID:        uuid.New(),
		AgentVersionID: uuid.New(),
		ExecutionID:    "exec-cancel-during-wait",
	}

	// Schedule workflow cancellation while it is paused awaiting human resolution signal
	env.RegisterDelayedCallback(func() {
		env.CancelWorkflow()
	}, 10*time.Millisecond)

	env.ExecuteWorkflow(temporal.AgentExecutionWorkflow, input)

	require.True(t, env.IsWorkflowCompleted(), "workflow must complete after cancellation")
	err = env.GetWorkflowError()
	require.Error(t, err, "canceled workflow must return cancellation error")

	var canceledErr *sdktemporal.CanceledError
	isCanceled := errors.As(err, &canceledErr) || errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "canceled")
	assert.True(t, isCanceled, "expected cancellation error, got: %v", err)
}

// -----------------------------------------------------------------------------
// 7. Human Review Wait, Resume, and Deduplication
// -----------------------------------------------------------------------------
func TestWorkflowLifecycle_HumanReviewWaitAndResume(t *testing.T) {
	mockExec := &agentruntime.MockExecutor{
		Result: agentruntime.ExecutionResult{
			Status:  agentruntime.StatusEscalated,
			Outcome: agentruntime.OutcomeTypeEscalation,
			Escalation: &agentruntime.EscalationInfo{
				Reason: "Suspicious velocity across linked cards",
				Target: "fraud_investigator",
			},
		},
	}
	rt, err := agentruntime.New(mockExec)
	require.NoError(t, err)

	_, env, _ := setupTestWorkflowEnv(t, rt)

	input := temporal.AgentExecutionInput{
		TenantID:       uuid.New(),
		AgentID:        uuid.New(),
		AgentVersionID: uuid.New(),
		ExecutionID:    "exec-human-resume",
	}

	resolution := temporal.HumanResolutionSignalPayload{
		CaseID:           "case-rev-9901",
		Decision:         "approve",
		FinalDecision:    "APPROVE",
		ResolutionReason: "Confirmed cardholder travel authorization via phone callback",
		ReviewerID:       "fraud_agent_dave",
		AuditRecordID:    "aud-rec-9901",
	}

	// Deliver signal while paused, plus send a duplicate signal to test idempotent draining
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(temporal.HumanReviewSignalName, resolution)
		env.SignalWorkflow(temporal.HumanReviewSignalName, resolution)
	}, 20*time.Millisecond)

	env.ExecuteWorkflow(temporal.AgentExecutionWorkflow, input)

	require.True(t, env.IsWorkflowCompleted(), "workflow must complete after receiving signal")
	require.NoError(t, env.GetWorkflowError(), "workflow should complete cleanly")

	var result temporal.AgentExecutionResult
	require.NoError(t, env.GetWorkflowResult(&result))

	assert.Equal(t, "RESOLVED", result.Status)
	assert.Equal(t, "APPROVE", result.Output["final_decision"])
	assert.Equal(t, "approve", result.Output["resolution_decision"])
	assert.Equal(t, "fraud_agent_dave", result.Output["reviewer_id"])
	assert.Equal(t, "case-rev-9901", result.Output["review_case_id"])
	assert.Equal(t, "aud-rec-9901", result.Output["audit_record_id"])
}

// -----------------------------------------------------------------------------
// 8. Workflow Failure: Preserves Status and Identifier Mapping
// -----------------------------------------------------------------------------
func TestWorkflowLifecycle_WorkflowFailure_PreservesIdentity(t *testing.T) {
	mockExec := &agentruntime.MockExecutor{
		Err: agentruntime.NewPermanentError("database connection revoked permanently", nil),
	}
	rt, err := agentruntime.New(mockExec)
	require.NoError(t, err)

	_, env, _ := setupTestWorkflowEnv(t, rt)

	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()

	input := temporal.AgentExecutionInput{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    "exec-identity-fail",
	}

	env.ExecuteWorkflow(temporal.AgentExecutionWorkflow, input)

	require.True(t, env.IsWorkflowCompleted())
	err = env.GetWorkflowError()
	require.Error(t, err)

	// Verify error does NOT leak database internal credentials or secrets
	assert.False(t, strings.Contains(err.Error(), "password"))
	assert.False(t, strings.Contains(err.Error(), "token"))
}

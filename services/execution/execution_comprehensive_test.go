package execution_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aswinsreeraj/arda/pkg/agentruntime"
	"github.com/aswinsreeraj/arda/pkg/temporal"
	"github.com/aswinsreeraj/arda/services/execution"
	"github.com/aswinsreeraj/arda/services/registry/domain"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/client"
)

// ============================================================================
// 1. Realtime (Synchronous) Execution Dispatch Tests
// ============================================================================

func TestExecutionService_RealtimeDispatch_Comprehensive(t *testing.T) {
	ctx := context.Background()
	identity, agentID, versionID := defaultTestContext()

	t.Run("successful realtime execution returns SUCCESS status and outputs", func(t *testing.T) {
		registryMock := &mockRegistryClient{}
		runtimeMock := &mockExecutionRuntime{
			result: agentruntime.ExecutionResult{
				Status:  agentruntime.StatusSuccess,
				Outcome: agentruntime.OutcomeTypeDecision,
				Output: map[string]any{
					"status":  "completed",
					"verdict": "APPROVE",
				},
				StructuredOutput: map[string]any{
					"verdict": "APPROVE",
				},
			},
		}

		svc, err := execution.NewService(
			&mockWorkflowDispatcher{},
			registryMock,
			execution.WithAgentRuntime(runtimeMock),
		)
		require.NoError(t, err)

		req := execution.SubmitExecutionRequest{
			AgentID:        agentID,
			AgentVersionID: versionID,
			Mode:           "sync",
			Input:          map[string]any{"account_id": "ACC-42"},
		}

		resp, err := svc.SubmitExecution(ctx, identity, req)
		require.NoError(t, err)
		assert.Equal(t, "SUCCESS", resp.Status)
		assert.Equal(t, "sync", resp.Mode)
		assert.Equal(t, agentID, resp.AgentID)
		assert.Equal(t, versionID, resp.AgentVersionID)
		assert.Equal(t, "APPROVE", resp.Output["verdict"])
		require.NotNil(t, resp.StructuredOutput)
		assert.GreaterOrEqual(t, resp.DurationMs, int64(0))
	})

	t.Run("realtime execution requested but runtime not configured returns 503", func(t *testing.T) {
		registryMock := &mockRegistryClient{}
		// svc without WithAgentRuntime
		svc, err := execution.NewService(&mockWorkflowDispatcher{}, registryMock)
		require.NoError(t, err)

		req := execution.SubmitExecutionRequest{
			AgentID:        agentID,
			AgentVersionID: versionID,
			Mode:           "sync",
		}

		_, err = svc.SubmitExecution(ctx, identity, req)
		require.Error(t, err)
		var execErr *execution.ExecutionError
		require.True(t, errors.As(err, &execErr))
		assert.Equal(t, execution.CodeUpstreamUnavailable, execErr.Code)
		assert.Equal(t, 503, execErr.HTTPStatus)
		assert.Contains(t, execErr.Message, "realtime execution runtime is not configured")
	})

	t.Run("realtime runtime permanent error maps to 400 validation error", func(t *testing.T) {
		registryMock := &mockRegistryClient{}
		runtimeMock := &mockExecutionRuntime{
			err: agentruntime.NewPermanentError("schema violation in decision", agentruntime.ErrSchemaViolation),
		}

		svc, err := execution.NewService(
			&mockWorkflowDispatcher{},
			registryMock,
			execution.WithAgentRuntime(runtimeMock),
		)
		require.NoError(t, err)

		req := execution.SubmitExecutionRequest{
			AgentID:        agentID,
			AgentVersionID: versionID,
			Mode:           "sync",
		}

		_, err = svc.SubmitExecution(ctx, identity, req)
		require.Error(t, err)
		var execErr *execution.ExecutionError
		require.True(t, errors.As(err, &execErr))
		assert.Equal(t, execution.CodeValidationFailed, execErr.Code)
		assert.Equal(t, 400, execErr.HTTPStatus)
	})

	t.Run("realtime runtime transient error maps to 502 upstream error", func(t *testing.T) {
		registryMock := &mockRegistryClient{}
		runtimeMock := &mockExecutionRuntime{
			err: errors.New("upstream LLM gateway 504 gateway timeout"),
		}

		svc, err := execution.NewService(
			&mockWorkflowDispatcher{},
			registryMock,
			execution.WithAgentRuntime(runtimeMock),
		)
		require.NoError(t, err)

		req := execution.SubmitExecutionRequest{
			AgentID:        agentID,
			AgentVersionID: versionID,
			Mode:           "sync",
		}

		_, err = svc.SubmitExecution(ctx, identity, req)
		require.Error(t, err)
		var execErr *execution.ExecutionError
		require.True(t, errors.As(err, &execErr))
		assert.Equal(t, execution.CodeUpstreamError, execErr.Code)
		assert.Equal(t, 502, execErr.HTTPStatus)
	})

	t.Run("version configuration execution_mode realtime automatically triggers sync execution", func(t *testing.T) {
		registryMock := &mockRegistryClient{
			getVersionFn: func(ctx context.Context, tenantID, aID, vID uuid.UUID) (*domain.AgentVersion, error) {
				return &domain.AgentVersion{
					ID:            versionID,
					AgentID:       agentID,
					VersionNumber: 1,
					Published:     true,
					Configuration: domain.Configuration{
						ExecutionMode: domain.ExecutionModeRealtime,
					},
				}, nil
			},
		}
		runtimeMock := &mockExecutionRuntime{
			result: agentruntime.ExecutionResult{
				Status: agentruntime.StatusSuccess,
				Output: map[string]any{"result": "auto-realtime"},
			},
		}

		svc, err := execution.NewService(
			&mockWorkflowDispatcher{},
			registryMock,
			execution.WithAgentRuntime(runtimeMock),
		)
		require.NoError(t, err)

		// Note: Mode is not explicitly set to "sync"
		req := execution.SubmitExecutionRequest{
			AgentID:        agentID,
			AgentVersionID: versionID,
		}

		resp, err := svc.SubmitExecution(ctx, identity, req)
		require.NoError(t, err)
		assert.Equal(t, "SUCCESS", resp.Status)
		assert.Equal(t, "sync", resp.Mode)
		assert.Equal(t, domain.ExecutionModeRealtime, resp.ExecutionMode)
	})
}

// ============================================================================
// 2. Durable (Asynchronous) Execution Dispatch Tests
// ============================================================================

func TestExecutionService_DurableDispatch_Comprehensive(t *testing.T) {
	ctx := context.Background()
	identity, agentID, versionID := defaultTestContext()

	t.Run("durable async dispatch succeeds and returns ACCEPTED status", func(t *testing.T) {
		dispatcherMock := &mockWorkflowDispatcher{
			startFn: func(ctx context.Context, workflowID string, input temporal.AgentExecutionInput) (client.WorkflowRun, error) {
				assert.Equal(t, identity.TenantID, input.TenantID)
				assert.Equal(t, agentID, input.AgentID)
				assert.Equal(t, versionID, input.AgentVersionID)
				assert.Equal(t, "async", input.Mode)
				assert.Equal(t, "durable", input.ModeType)
				return &mockWorkflowRun{workflowID: workflowID, runID: "run-durable-999"}, nil
			},
		}
		registryMock := &mockRegistryClient{}

		svc, err := execution.NewService(dispatcherMock, registryMock)
		require.NoError(t, err)

		req := execution.SubmitExecutionRequest{
			AgentID:        agentID,
			AgentVersionID: versionID,
			Mode:           "async",
			ExecutionMode:  domain.ExecutionModeAutonomous,
			Input:          map[string]any{"task": "process_batch"},
		}

		resp, err := svc.SubmitExecution(ctx, identity, req)
		require.NoError(t, err)
		assert.Equal(t, "ACCEPTED", resp.Status)
		assert.Equal(t, "async", resp.Mode)
		assert.Equal(t, "run-durable-999", resp.RunID)
		assert.NotEmpty(t, resp.WorkflowID)
		assert.Equal(t, 1, dispatcherMock.calls)
	})

	t.Run("durable dispatch when dispatcher not configured returns 503", func(t *testing.T) {
		registryMock := &mockRegistryClient{}
		runtimeMock := &mockExecutionRuntime{}

		// Service configured with runtime only, no dispatcher
		svc, err := execution.NewService(nil, registryMock, execution.WithAgentRuntime(runtimeMock))
		require.NoError(t, err)

		req := execution.SubmitExecutionRequest{
			AgentID:        agentID,
			AgentVersionID: versionID,
			Mode:           "async",
		}

		_, err = svc.SubmitExecution(ctx, identity, req)
		require.Error(t, err)
		var execErr *execution.ExecutionError
		require.True(t, errors.As(err, &execErr))
		assert.Equal(t, execution.CodeUpstreamUnavailable, execErr.Code)
		assert.Equal(t, 503, execErr.HTTPStatus)
		assert.Contains(t, execErr.Message, "temporal workflow dispatcher is not configured")
	})

	t.Run("dispatcher failure maps to 502 upstream error", func(t *testing.T) {
		dispatcherMock := &mockWorkflowDispatcher{
			startFn: func(ctx context.Context, workflowID string, input temporal.AgentExecutionInput) (client.WorkflowRun, error) {
				return nil, errors.New("temporal frontend connection dropped")
			},
		}
		registryMock := &mockRegistryClient{}

		svc, err := execution.NewService(dispatcherMock, registryMock)
		require.NoError(t, err)

		req := execution.SubmitExecutionRequest{
			AgentID:        agentID,
			AgentVersionID: versionID,
			Mode:           "async",
		}

		_, err = svc.SubmitExecution(ctx, identity, req)
		require.Error(t, err)
		var execErr *execution.ExecutionError
		require.True(t, errors.As(err, &execErr))
		assert.Equal(t, execution.CodeUpstreamError, execErr.Code)
		assert.Equal(t, 502, execErr.HTTPStatus)
	})
}

// ============================================================================
// 3. Agent Version Pinning and Validation Tests
// ============================================================================

func TestExecutionService_VersionPinning_And_Validation(t *testing.T) {
	ctx := context.Background()
	identity, agentID, versionID := defaultTestContext()

	t.Run("version ID alias fallback (version_id accepted when agent_version_id is nil)", func(t *testing.T) {
		dispatcherMock := &mockWorkflowDispatcher{}
		registryMock := &mockRegistryClient{}
		svc, err := execution.NewService(dispatcherMock, registryMock)
		require.NoError(t, err)

		req := execution.SubmitExecutionRequest{
			AgentID:   agentID,
			VersionID: versionID, // alias field
		}

		resp, err := svc.SubmitExecution(ctx, identity, req)
		require.NoError(t, err)
		assert.Equal(t, versionID, resp.AgentVersionID)
		assert.Equal(t, versionID, dispatcherMock.lastInput.AgentVersionID)
	})

	t.Run("missing agent ID is rejected with validation error", func(t *testing.T) {
		svc, err := execution.NewService(&mockWorkflowDispatcher{}, &mockRegistryClient{})
		require.NoError(t, err)

		req := execution.SubmitExecutionRequest{
			AgentID:        uuid.Nil,
			AgentVersionID: versionID,
		}

		_, err = svc.SubmitExecution(ctx, identity, req)
		require.Error(t, err)
		var execErr *execution.ExecutionError
		require.True(t, errors.As(err, &execErr))
		assert.Equal(t, execution.CodeValidationFailed, execErr.Code)
		assert.Contains(t, execErr.Message, "agent_id is required")
	})

	t.Run("missing version ID is rejected with validation error", func(t *testing.T) {
		svc, err := execution.NewService(&mockWorkflowDispatcher{}, &mockRegistryClient{})
		require.NoError(t, err)

		req := execution.SubmitExecutionRequest{
			AgentID:        agentID,
			AgentVersionID: uuid.Nil,
		}

		_, err = svc.SubmitExecution(ctx, identity, req)
		require.Error(t, err)
		var execErr *execution.ExecutionError
		require.True(t, errors.As(err, &execErr))
		assert.Equal(t, execution.CodeValidationFailed, execErr.Code)
		assert.Contains(t, execErr.Message, "agent_version_id is required")
	})

	t.Run("non-existent agent version in registry returns 404 NOT_FOUND", func(t *testing.T) {
		registryMock := &mockRegistryClient{
			getVersionFn: func(ctx context.Context, tenantID, aID, vID uuid.UUID) (*domain.AgentVersion, error) {
				return nil, domain.NewNotFoundError("version not found")
			},
		}

		svc, err := execution.NewService(&mockWorkflowDispatcher{}, registryMock)
		require.NoError(t, err)

		req := execution.SubmitExecutionRequest{
			AgentID:        agentID,
			AgentVersionID: uuid.New(),
		}

		_, err = svc.SubmitExecution(ctx, identity, req)
		require.Error(t, err)
		var execErr *execution.ExecutionError
		require.True(t, errors.As(err, &execErr))
		assert.Equal(t, execution.CodeNotFound, execErr.Code)
		assert.Equal(t, 404, execErr.HTTPStatus)
	})

	t.Run("agent version belonging to different agent returns 404 NOT_FOUND", func(t *testing.T) {
		otherAgentID := uuid.New()
		registryMock := &mockRegistryClient{
			getVersionFn: func(ctx context.Context, tenantID, aID, vID uuid.UUID) (*domain.AgentVersion, error) {
				return &domain.AgentVersion{
					ID:      vID,
					AgentID: otherAgentID, // Mismatched!
				}, nil
			},
		}

		svc, err := execution.NewService(&mockWorkflowDispatcher{}, registryMock)
		require.NoError(t, err)

		req := execution.SubmitExecutionRequest{
			AgentID:        agentID,
			AgentVersionID: versionID,
		}

		_, err = svc.SubmitExecution(ctx, identity, req)
		require.Error(t, err)
		var execErr *execution.ExecutionError
		require.True(t, errors.As(err, &execErr))
		assert.Equal(t, execution.CodeNotFound, execErr.Code)
		assert.Contains(t, execErr.Message, "does not belong to the specified agent")
	})

	t.Run("unpublished draft version execution is allowed and correctly pinned", func(t *testing.T) {
		draftVersionID := uuid.New()
		registryMock := &mockRegistryClient{
			getVersionFn: func(ctx context.Context, tenantID, aID, vID uuid.UUID) (*domain.AgentVersion, error) {
				return &domain.AgentVersion{
					ID:            draftVersionID,
					AgentID:       agentID,
					VersionNumber: 2,
					Published:     false, // Draft version
					Configuration: domain.Configuration{
						ExecutionMode: domain.ExecutionModeSupervised,
					},
				}, nil
			},
		}
		dispatcherMock := &mockWorkflowDispatcher{}
		svc, err := execution.NewService(dispatcherMock, registryMock)
		require.NoError(t, err)

		req := execution.SubmitExecutionRequest{
			AgentID:        agentID,
			AgentVersionID: draftVersionID,
		}

		resp, err := svc.SubmitExecution(ctx, identity, req)
		require.NoError(t, err)
		assert.Equal(t, "ACCEPTED", resp.Status)
		assert.Equal(t, draftVersionID, resp.AgentVersionID)
		assert.Equal(t, domain.ExecutionModeSupervised, resp.ExecutionMode)
	})
}

// ============================================================================
// 4. Duplicate Executions and Idempotency Key Handling
// ============================================================================

func TestExecutionService_DuplicateExecution_And_Idempotency(t *testing.T) {
	ctx := context.Background()
	identity, agentID, versionID := defaultTestContext()

	t.Run("duplicate execution submission returns 409 CONFLICT", func(t *testing.T) {
		dispatcherMock := &mockWorkflowDispatcher{
			startFn: func(ctx context.Context, workflowID string, input temporal.AgentExecutionInput) (client.WorkflowRun, error) {
				return nil, errors.New("WorkflowExecutionAlreadyStarted: execution is already running")
			},
		}
		registryMock := &mockRegistryClient{}

		svc, err := execution.NewService(dispatcherMock, registryMock)
		require.NoError(t, err)

		req := execution.SubmitExecutionRequest{
			AgentID:        agentID,
			AgentVersionID: versionID,
			ExecutionID:    "idem-p0-claim-42",
		}

		_, err = svc.SubmitExecution(ctx, identity, req)
		require.Error(t, err)
		var execErr *execution.ExecutionError
		require.True(t, errors.As(err, &execErr))
		assert.Equal(t, execution.CodeConflict, execErr.Code)
		assert.Equal(t, 409, execErr.HTTPStatus)
		assert.Contains(t, execErr.Message, "execution already in progress")
		assert.Contains(t, execErr.Message, "idem-p0-claim-42")
	})

	t.Run("idempotency key deterministically incorporated into workflow ID", func(t *testing.T) {
		dispatcherMock := &mockWorkflowDispatcher{}
		registryMock := &mockRegistryClient{}

		svc, err := execution.NewService(dispatcherMock, registryMock)
		require.NoError(t, err)

		idempotencyKey := "unique-external-tx-999"
		req := execution.SubmitExecutionRequest{
			AgentID:        agentID,
			AgentVersionID: versionID,
			ExecutionID:    idempotencyKey,
		}

		// First submission
		resp1, err := svc.SubmitExecution(ctx, identity, req)
		require.NoError(t, err)

		// Second submission with exact same key
		resp2, err := svc.SubmitExecution(ctx, identity, req)
		require.NoError(t, err)

		// Both must have generated identical workflow IDs
		assert.Equal(t, resp1.WorkflowID, resp2.WorkflowID)
		assert.Contains(t, resp1.WorkflowID, idempotencyKey)
		assert.Contains(t, resp1.WorkflowID, identity.TenantID.String())
		assert.Contains(t, resp1.WorkflowID, agentID.String())
	})

	t.Run("idempotency key with whitespace is trimmed", func(t *testing.T) {
		dispatcherMock := &mockWorkflowDispatcher{}
		registryMock := &mockRegistryClient{}

		svc, err := execution.NewService(dispatcherMock, registryMock)
		require.NoError(t, err)

		req := execution.SubmitExecutionRequest{
			AgentID:        agentID,
			AgentVersionID: versionID,
			ExecutionID:    "   spaced-idem-key-1   ",
		}

		resp, err := svc.SubmitExecution(ctx, identity, req)
		require.NoError(t, err)
		assert.Contains(t, resp.WorkflowID, "spaced-idem-key-1")
		assert.False(t, strings.Contains(resp.WorkflowID, "   "))
	})

	t.Run("unspecified execution ID generates unique workflow ID per run", func(t *testing.T) {
		dispatcherMock := &mockWorkflowDispatcher{}
		registryMock := &mockRegistryClient{}

		svc, err := execution.NewService(dispatcherMock, registryMock)
		require.NoError(t, err)

		req := execution.SubmitExecutionRequest{
			AgentID:        agentID,
			AgentVersionID: versionID,
			// ExecutionID omitted
		}

		resp1, err := svc.SubmitExecution(ctx, identity, req)
		require.NoError(t, err)

		resp2, err := svc.SubmitExecution(ctx, identity, req)
		require.NoError(t, err)

		// Since ExecutionID is omitted, each run should have a distinct UUID
		assert.NotEqual(t, resp1.WorkflowID, resp2.WorkflowID)
	})
}

// ============================================================================
// 5. Execution Status Transitions Matrix Tests
// ============================================================================

func TestExecutionService_StatusTransitions_TableDriven(t *testing.T) {
	identity, agentID, versionID := defaultTestContext()

	tests := []struct {
		name           string
		req            execution.SubmitExecutionRequest
		setupRuntime   *mockExecutionRuntime
		setupDisp      *mockWorkflowDispatcher
		expectedStatus string
		expectedCode   execution.ErrorCode
		expectErr      bool
	}{
		{
			name: "durable async transitions to ACCEPTED",
			req: execution.SubmitExecutionRequest{
				AgentID:        agentID,
				AgentVersionID: versionID,
				Mode:           "async",
			},
			setupDisp:      &mockWorkflowDispatcher{},
			expectedStatus: "ACCEPTED",
			expectErr:      false,
		},
		{
			name: "realtime sync transitions to SUCCESS",
			req: execution.SubmitExecutionRequest{
				AgentID:        agentID,
				AgentVersionID: versionID,
				Mode:           "sync",
			},
			setupRuntime: &mockExecutionRuntime{
				result: agentruntime.ExecutionResult{
					Status: agentruntime.StatusSuccess,
					Output: map[string]any{"ok": true},
				},
			},
			expectedStatus: "SUCCESS",
			expectErr:      false,
		},
		{
			name: "realtime sync escalation transitions to ESCALATED",
			req: execution.SubmitExecutionRequest{
				AgentID:        agentID,
				AgentVersionID: versionID,
				Mode:           "sync",
			},
			setupRuntime: &mockExecutionRuntime{
				result: agentruntime.ExecutionResult{
					Status: agentruntime.StatusEscalated,
					Reason: "low confidence",
					Escalation: &agentruntime.EscalationInfo{
						Reason: "confidence below threshold",
					},
					Output: map[string]any{"proposed_decision": "REJECT"},
				},
			},
			expectedStatus: "ESCALATED",
			expectErr:      false,
		},
		{
			name: "duplicate execution transitions to CONFLICT",
			req: execution.SubmitExecutionRequest{
				AgentID:        agentID,
				AgentVersionID: versionID,
				ExecutionID:    "dup-key",
			},
			setupDisp: &mockWorkflowDispatcher{
				startFn: func(ctx context.Context, workflowID string, input temporal.AgentExecutionInput) (client.WorkflowRun, error) {
					return nil, errors.New("workflow already started")
				},
			},
			expectedCode: execution.CodeConflict,
			expectErr:    true,
		},
		{
			name: "invalid mode transitions to VALIDATION_FAILED",
			req: execution.SubmitExecutionRequest{
				AgentID:        agentID,
				AgentVersionID: versionID,
				Mode:           "unsupported_streaming_mode",
			},
			expectedCode: execution.CodeValidationFailed,
			expectErr:    true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			registryMock := &mockRegistryClient{}
			disp := tc.setupDisp
			if disp == nil {
				disp = &mockWorkflowDispatcher{}
			}

			var opts []execution.Option
			if tc.setupRuntime != nil {
				opts = append(opts, execution.WithAgentRuntime(tc.setupRuntime))
			}

			svc, err := execution.NewService(disp, registryMock, opts...)
			require.NoError(t, err)

			resp, err := svc.SubmitExecution(context.Background(), identity, tc.req)
			if tc.expectErr {
				require.Error(t, err)
				var execErr *execution.ExecutionError
				require.True(t, errors.As(err, &execErr))
				assert.Equal(t, tc.expectedCode, execErr.Code)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.expectedStatus, resp.Status)
			}
		})
	}
}

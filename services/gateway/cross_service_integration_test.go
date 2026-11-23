package gateway_test

import (
	"context"
	"sync"
	"testing"
	"time"

	ardav1 "github.com/aswinsreeraj/arda/gen/go/arda/v1"
	"github.com/aswinsreeraj/arda/pkg/agentruntime"
	"github.com/aswinsreeraj/arda/pkg/mcp"
	"github.com/aswinsreeraj/arda/pkg/mcp/simulator"
	"github.com/aswinsreeraj/arda/pkg/toolgateway"
	"github.com/aswinsreeraj/arda/services/execution"
	"github.com/aswinsreeraj/arda/services/gateway/auth"
	"github.com/aswinsreeraj/arda/services/gateway/proxy"
	registrydomain "github.com/aswinsreeraj/arda/services/registry/domain"
	reviewdomain "github.com/aswinsreeraj/arda/services/review/domain"
	reviewevents "github.com/aswinsreeraj/arda/services/review/events"
	reviewservice "github.com/aswinsreeraj/arda/services/review/service"
	reviewstore "github.com/aswinsreeraj/arda/services/review/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// 1. Cross-Service: Execution Service to Agent Runtime
// ---------------------------------------------------------------------------

func TestCrossService_ExecutionService_To_AgentRuntime(t *testing.T) {
	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()

	mockRuntimeExecutor := agentruntime.NewMockExecutor()
	mockRuntimeExecutor.Result = agentruntime.ExecutionResult{
		Status: agentruntime.StatusSuccess,
		Output: map[string]any{
			"summary": "Financial report generated successfully",
			"status":  "completed",
		},
		StructuredOutput: map[string]any{
			"total_revenue": 1500000.0,
			"net_margin":    0.28,
		},
	}

	runtime, err := agentruntime.New(mockRuntimeExecutor)
	require.NoError(t, err)

	// Mock registry returning the pinned agent version
	mockReg := execution.RegistryClientFunc(func(ctx context.Context, tID, aID, vID uuid.UUID) (*registrydomain.AgentVersion, error) {
		assert.Equal(t, tenantID, tID)
		assert.Equal(t, agentID, aID)
		assert.Equal(t, versionID, vID)
		return &registrydomain.AgentVersion{
			ID:            versionID,
			AgentID:       agentID,
			VersionNumber: 1,
			Configuration: registrydomain.Configuration{
				ExecutionMode:        registrydomain.ExecutionModeSupervised,
				ReliabilityThreshold: 0.85,
			},
		}, nil
	})

	dispatcher := &mockTemporalWorkflowDispatcher{}
	execSvc, err := execution.NewService(
		dispatcher,
		mockReg,
		execution.WithAgentRuntime(runtime),
	)
	require.NoError(t, err)

	id := auth.Identity{
		UserID:   "dev-1",
		TenantID: tenantID,
		Role:     auth.RoleAgentDeveloper,
	}

	req := execution.SubmitExecutionRequest{
		AgentID:        agentID,
		AgentVersionID: versionID,
		Mode:           "sync",
		Input: map[string]any{
			"quarter": "Q3",
			"year":    2026,
		},
	}

	resp, err := execSvc.SubmitExecution(context.Background(), id, req)
	require.NoError(t, err)
	assert.Equal(t, string(agentruntime.StatusSuccess), resp.Status)
	assert.Equal(t, "sync", resp.Mode)
	assert.Equal(t, agentID, resp.AgentID)
	assert.Equal(t, versionID, resp.AgentVersionID)
	assert.Equal(t, "Financial report generated successfully", resp.Output["summary"])

	structuredMap, ok := resp.StructuredOutput.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, 1500000.0, structuredMap["total_revenue"])
}

// ---------------------------------------------------------------------------
// 2. Cross-Service: Agent Runtime to Reliability Service
// ---------------------------------------------------------------------------

func TestCrossService_AgentRuntime_To_ReliabilityService(t *testing.T) {
	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()

	t.Run("Reliability Gate returns PASS allows execution to succeed", func(t *testing.T) {
		mockLLM := agentruntime.NewMockLLMClient()
		mockConfig := agentruntime.NewMockConfigProvider()

		cfg := registrydomain.Configuration{
			PromptTemplate:       "Evaluate request: {{input.action}}",
			ExecutionMode:        registrydomain.ExecutionModeSupervised,
			ReliabilityThreshold: 0.85,
		}
		mockConfig.SetConfig(tenantID, agentID, versionID, cfg)

		mockRel := &mockReliabilityService{
			gateFunc: func(ctx context.Context, req *ardav1.GateRequest) (*ardav1.GateResponse, error) {
				assert.Equal(t, tenantID.String(), req.TenantId)
				assert.Equal(t, agentID.String(), req.AgentId)
				return &ardav1.GateResponse{
					Confidence: 0.94,
					Outcome:    ardav1.GateOutcome_GATE_OUTCOME_PASS,
					ReasonCode: "PASS_VERIFIED",
				}, nil
			},
		}

		runtimeAdapter := proxy.NewRuntimeAdapter(mockRel)
		executor, err := agentruntime.NewLLMExecutor(
			mockLLM,
			mockConfig,
			agentruntime.WithReliabilityService(runtimeAdapter),
		)
		require.NoError(t, err)

		rt, err := agentruntime.New(executor)
		require.NoError(t, err)

		res, err := rt.Run(context.Background(), agentruntime.ExecutionInput{
			TenantID:       tenantID,
			AgentID:        agentID,
			AgentVersionID: versionID,
			Payload:        map[string]any{"action": "check_balance"},
		})
		require.NoError(t, err)
		assert.Equal(t, agentruntime.StatusSuccess, res.Status)
	})

	t.Run("Reliability Gate returns ESCALATE transitions execution to StatusEscalated", func(t *testing.T) {
		mockLLM := agentruntime.NewMockLLMClient()
		mockConfig := agentruntime.NewMockConfigProvider()

		cfg := registrydomain.Configuration{
			PromptTemplate:       "Transfer funds: {{input.amount}}",
			ExecutionMode:        registrydomain.ExecutionModeSupervised,
			ReliabilityThreshold: 0.90,
		}
		mockConfig.SetConfig(tenantID, agentID, versionID, cfg)

		mockRel := &mockReliabilityService{
			gateFunc: func(ctx context.Context, req *ardav1.GateRequest) (*ardav1.GateResponse, error) {
				return &ardav1.GateResponse{
					Confidence: 0.62,
					Outcome:    ardav1.GateOutcome_GATE_OUTCOME_REVIEW_REQUIRED,
					ReasonCode: "LOW_CONFIDENCE_BELOW_THRESHOLD",
				}, nil
			},
		}

		runtimeAdapter := proxy.NewRuntimeAdapter(mockRel)
		executor, err := agentruntime.NewLLMExecutor(
			mockLLM,
			mockConfig,
			agentruntime.WithReliabilityService(runtimeAdapter),
		)
		require.NoError(t, err)

		rt, err := agentruntime.New(executor)
		require.NoError(t, err)

		res, err := rt.Run(context.Background(), agentruntime.ExecutionInput{
			TenantID:       tenantID,
			AgentID:        agentID,
			AgentVersionID: versionID,
			Payload:        map[string]any{"amount": 100000.0},
		})
		require.NoError(t, err)
		assert.Equal(t, agentruntime.StatusEscalated, res.Status)
		require.NotNil(t, res.Escalation)
		assert.Contains(t, res.Escalation.Reason, "reliability threshold not met")
	})
}

// ---------------------------------------------------------------------------
// 3. Cross-Service: Agent Runtime to Tool Gateway
// ---------------------------------------------------------------------------

type customToolHandler struct {
	execFn func(ctx context.Context, execCtx toolgateway.HandlerExecutionContext, args map[string]any) (map[string]any, error)
}

func (h *customToolHandler) Execute(ctx context.Context, execCtx toolgateway.HandlerExecutionContext, args map[string]any) (map[string]any, error) {
	return h.execFn(ctx, execCtx, args)
}

func TestCrossService_AgentRuntime_To_ToolGateway(t *testing.T) {
	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()

	toolStore := toolgateway.NewMemoryStore()
	toolReg := toolgateway.NewRegistry(toolStore)
	toolHandlers := toolgateway.NewHandlerRegistry()

	// Register an account query tool handler
	toolHandlers.Register("builtin:lookup_account", &customToolHandler{
		execFn: func(ctx context.Context, execCtx toolgateway.HandlerExecutionContext, args map[string]any) (map[string]any, error) {
			return map[string]any{
				"account_id": args["account_id"],
				"balance":    4250.75,
				"currency":   "USD",
			}, nil
		},
	})

	// Register the tool definition in Tool Gateway
	_, err := toolReg.RegisterTool(context.Background(), toolgateway.ToolDefinition{
		TenantID:       tenantID,
		Name:           "lookup_account",
		Classification: toolgateway.ClassificationRead,
		HandlerID:      "builtin:lookup_account",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"account_id": map[string]any{"type": "string"},
			},
			"required": []any{"account_id"},
		},
	})
	require.NoError(t, err)

	toolGw := toolgateway.NewGateway(toolgateway.GatewayConfig{
		Registry:        toolReg,
		Store:           toolStore,
		HandlerRegistry: toolHandlers,
		AuditLogger:     toolgateway.NewStoreAuditLogger(toolStore),
	})

	// Invoke tool via Tool Gateway interface used by runtime
	invResp, err := toolGw.ExecuteTool(context.Background(), agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ToolName:       "lookup_account",
		ExecutionID:    "exec-runtime-1",
		Arguments: map[string]any{
			"account_id": "acc-9999",
		},
	})
	require.NoError(t, err)
	assert.True(t, invResp.Allowed)
	assert.Equal(t, 4250.75, invResp.Result["balance"])
	assert.Equal(t, "USD", invResp.Result["currency"])

	// Verify that the invocation generated a persisted audit event
	audits, err := toolStore.ListAuditEvents(context.Background(), tenantID, 10)
	require.NoError(t, err)
	require.Len(t, audits, 1)
	assert.Equal(t, "lookup_account", audits[0].ToolName)
	assert.True(t, audits[0].Allowed)
}

// ---------------------------------------------------------------------------
// 4. Cross-Service: Tool Gateway to Simulated MCP Server
// ---------------------------------------------------------------------------

func TestCrossService_ToolGateway_To_SimulatedMCPServer(t *testing.T) {
	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()

	// 1. In-process Transaction Simulator MCP server
	sim := simulator.NewTransactionSimulator(tenantID)
	mcpMgr := mcp.NewConnectionManager(mcp.ManagerConfig{AllowLocalhost: true})
	connID := "mcp-tx-sim"
	err := mcpMgr.RegisterInProcessServer(connID, tenantID, sim.Server())
	require.NoError(t, err)

	// 2. Setup Tool Gateway and register MCP handler
	toolStore := toolgateway.NewMemoryStore()
	toolReg := toolgateway.NewRegistry(toolStore)
	toolHandlers := toolgateway.NewHandlerRegistry()

	toolHandlers.Register("mcp:mcp-tx-sim:get_transaction", mcp.NewToolHandler(mcpMgr, connID, "get_transaction"))
	toolHandlers.Register("mcp:mcp-tx-sim:reverse_transaction", mcp.NewToolHandler(mcpMgr, connID, "reverse_transaction"))

	_, err = toolReg.RegisterTool(context.Background(), toolgateway.ToolDefinition{
		TenantID:       tenantID,
		Name:           "reverse_transaction",
		Classification: toolgateway.ClassificationWrite,
		HandlerID:      "mcp:mcp-tx-sim:reverse_transaction",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"transaction_id": map[string]any{"type": "string"},
				"amount":         map[string]any{"type": "number"},
				"reason":         map[string]any{"type": "string"},
			},
			"required": []any{"transaction_id", "amount", "reason"},
		},
	})
	require.NoError(t, err)

	toolGw := toolgateway.NewGateway(toolgateway.GatewayConfig{
		Registry:        toolReg,
		Store:           toolStore,
		HandlerRegistry: toolHandlers,
		Guardrail:       toolgateway.NewParameterBoundsGuardrail(5000.0), // Hard guardrail max 5000
		AuditLogger:     toolgateway.NewStoreAuditLogger(toolStore),
	})

	t.Run("authorized invocation executes through MCP simulator", func(t *testing.T) {
		invResp, err := toolGw.ExecuteTool(context.Background(), agentruntime.ToolExecutionRequest{
			TenantID:       tenantID,
			AgentID:        agentID,
			AgentVersionID: versionID,
			ToolName:       "reverse_transaction",
			ExecutionID:    "exec-mcp-1",
			Arguments: map[string]any{
				"transaction_id": "tx_1002",
				"amount":         42.50,
				"reason":         "customer_return",
			},
		})
		require.NoError(t, err)
		assert.True(t, invResp.Allowed)
		assert.NotNil(t, invResp.Result)
	})

	t.Run("invocation exceeding guardrail is blocked before MCP dispatch", func(t *testing.T) {
		invResp, err := toolGw.ExecuteTool(context.Background(), agentruntime.ToolExecutionRequest{
			TenantID:       tenantID,
			AgentID:        agentID,
			AgentVersionID: versionID,
			ToolName:       "reverse_transaction",
			ExecutionID:    "exec-mcp-2",
			Arguments: map[string]any{
				"transaction_id": "tx_1003",
				"amount":         99999.0, // Exceeds guardrail limit 5000
				"reason":         "unauthorized_charge",
			},
		})
		require.NoError(t, err)
		assert.False(t, invResp.Allowed)
		assert.Equal(t, toolgateway.DenialCodeGuardrailDenied, invResp.DenialCode)
	})
}

// ---------------------------------------------------------------------------
// 5. Cross-Service: Human Review Service to Temporal Workflow Signal
// ---------------------------------------------------------------------------

func TestCrossService_ReviewService_To_TemporalWorkflow(t *testing.T) {
	tenantID := uuid.New()
	caseID := "case_temporal_signal_test"
	executionWorkflowID := "wf-exec-tenant-durable-4455"

	st := reviewstore.NewMemoryStore()

	// Seed open case awaiting human review
	reviewCase := &reviewdomain.ReviewCase{
		ID:                   caseID,
		TenantID:             tenantID,
		ExecutionID:          executionWorkflowID,
		AgentID:              uuid.New(),
		AgentName:            "LoanApprover",
		AgentVersionID:       uuid.New(),
		AgentVersionNumber:   1,
		ExecutionMode:        "durable",
		Status:               reviewdomain.CaseStatusOpen,
		ProposedDecision:     "APPROVE",
		Confidence:           0.65,
		ReliabilityThreshold: 0.85,
		EscalationReasons:    []string{"Low confidence on applicant employment verification"},
		CreatedAt:            time.Now().UTC(),
		UpdatedAt:            time.Now().UTC(),
	}
	require.NoError(t, st.CreateCase(context.Background(), reviewCase, nil))

	var signaledWorkflowID string
	var signaledSignalName string
	var signaledPayload any
	var signalMu sync.Mutex

	mockSignaler := reviewservice.TemporalSignalerFunc(func(ctx context.Context, workflowID, runID, signalName string, arg any) error {
		signalMu.Lock()
		defer signalMu.Unlock()
		signaledWorkflowID = workflowID
		signaledSignalName = signalName
		signaledPayload = arg
		return nil
	})

	revSvc := reviewservice.NewService(
		st,
		reviewservice.WithTemporalSignaler(mockSignaler),
		reviewservice.WithProducerSecret("test-secret"),
	)

	// Adjudicate / resolve case
	resolveReq := reviewdomain.ResolveCaseRequest{
		TenantID:   tenantID,
		CaseID:     caseID,
		Decision:   reviewdomain.DecisionApprove,
		Reason:     "Verified employment via manual HR phone call",
		ReviewerID: "human-reviewer-9",
	}

	resolved, err := revSvc.ResolveCase(context.Background(), resolveReq)
	require.NoError(t, err)
	assert.Equal(t, "resolved", resolved.Status)

	// Verify Temporal workflow received adjudication signal
	signalMu.Lock()
	defer signalMu.Unlock()
	assert.Equal(t, executionWorkflowID, signaledWorkflowID, "Signaler must target the case's execution workflow ID")
	assert.Equal(t, reviewservice.HumanReviewSignalName, signaledSignalName, "Signaler must emit the canonical HumanReviewSignalName")
	require.NotNil(t, signaledPayload)

	payload, ok := signaledPayload.(reviewservice.HumanResolutionSignal)
	require.True(t, ok)
	assert.Equal(t, caseID, payload.CaseID)
	assert.Equal(t, string(reviewdomain.DecisionApprove), payload.Decision)
	assert.Equal(t, "human-reviewer-9", payload.ReviewerID)
}

// ---------------------------------------------------------------------------
// 6. Cross-Service: Transactional Outbox Relay Publishing
// ---------------------------------------------------------------------------

func TestCrossService_RedpandaOutboxRelay_Publishing(t *testing.T) {
	st := reviewstore.NewMemoryStore()
	mockProducer := reviewevents.NewMockProducer()

	var wsBroadcastPayload []byte
	var wsMu sync.Mutex
	onBroadcast := func(topic string, payload []byte) {
		wsMu.Lock()
		defer wsMu.Unlock()
		wsBroadcastPayload = payload
	}

	relay := reviewevents.NewOutboxRelay(
		st,
		mockProducer,
		reviewevents.WithOnPublished(onBroadcast),
	)

	// Seed an escalated case that enqueues an outbox event
	caseID := "case_outbox_relay_test"
	tenantID := uuid.New()
	now := time.Now().UTC()

	payloadMap := map[string]any{
		"event_id":  "evt-outbox-1",
		"tenant_id": tenantID.String(),
		"case_id":   caseID,
		"status":    "OPEN",
	}

	outboxEvt := &reviewstore.OutboxEventModel{
		ID:        "evt-outbox-1",
		TenantID:  tenantID,
		EventType: "review.case.escalated",
		Topic:     "arda.review.cases",
		Payload:   payloadMap,
		Status:    "PENDING",
		CreatedAt: now,
	}

	rc := &reviewdomain.ReviewCase{
		ID:               caseID,
		TenantID:         tenantID,
		ExecutionID:      "exec-relay-1",
		Status:           reviewdomain.CaseStatusOpen,
		ProposedDecision: "REJECT",
		CreatedAt:        now,
		UpdatedAt:        now,
	}

	require.NoError(t, st.CreateCase(context.Background(), rc, outboxEvt))

	// Flush the outbox relay
	flushed, err := relay.Flush(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, flushed, "Outbox relay should flush exactly 1 pending event")

	// Verify event was delivered to producer
	publishedEvents := mockProducer.GetPublished()
	require.Len(t, publishedEvents, 1)
	assert.Equal(t, "arda.review.cases", publishedEvents[0].Topic)
	assert.Contains(t, string(publishedEvents[0].Payload), "evt-outbox-1")

	// Verify WebSocket notification callback was executed
	wsMu.Lock()
	defer wsMu.Unlock()
	assert.NotEmpty(t, wsBroadcastPayload)
	assert.Contains(t, string(wsBroadcastPayload), "evt-outbox-1")
}

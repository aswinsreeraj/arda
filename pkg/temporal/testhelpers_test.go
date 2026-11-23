package temporal_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/aswinsreeraj/arda/pkg/agentruntime"
	"github.com/aswinsreeraj/arda/pkg/mcp"
	"github.com/aswinsreeraj/arda/pkg/mcp/simulator"
	"github.com/aswinsreeraj/arda/pkg/temporal"
	"github.com/aswinsreeraj/arda/pkg/toolgateway"
	"github.com/aswinsreeraj/arda/services/registry/domain"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/testsuite"
)

// setupTestWorkflowEnv creates an in-memory Temporal workflow test environment
// with registered ARDA workflows and activities.
func setupTestWorkflowEnv(t *testing.T, rt agentruntime.AgentRuntime) (*testsuite.WorkflowTestSuite, *testsuite.TestWorkflowEnvironment, *temporal.AgentActivities) {
	t.Helper()

	suite := &testsuite.WorkflowTestSuite{}
	env := suite.NewTestWorkflowEnvironment()

	if rt == nil {
		rt = agentruntime.NewDefaultRuntime()
	}

	activities := temporal.NewAgentActivities(rt)
	env.RegisterWorkflow(temporal.NoopWorkflow)
	env.RegisterWorkflow(temporal.AgentExecutionWorkflow)
	env.RegisterActivity(temporal.NoopActivity)
	env.RegisterActivity(activities.AgentExecutionActivity)

	return suite, env, activities
}

// governedTestEnv encapsulates all components necessary to execute governed agent workflows
// against a simulated MCP transaction system and verify idempotency and guardrails.
type governedTestEnv struct {
	TenantID       uuid.UUID
	AgentID        uuid.UUID
	VersionID      uuid.UUID
	Simulator      *simulator.TransactionSimulator
	MCPManager     *mcp.ConnectionManager
	ToolStore      *toolgateway.MemoryStore
	ToolRegistry   *toolgateway.DefaultRegistry
	ToolGateway    *toolgateway.Gateway
	ConfigProvider *agentruntime.MockConfigProvider
	MockLLM        *agentruntime.MockLLMClient
	Runtime        agentruntime.AgentRuntime
	Activities     *temporal.AgentActivities
}

// setupGovernedTestEnv initializes an end-to-end governed agent environment with an in-memory MCP simulator.
func setupGovernedTestEnv(t *testing.T, tenantID, agentID, versionID uuid.UUID, maxReversal float64) *governedTestEnv {
	t.Helper()

	if tenantID == uuid.Nil {
		tenantID = uuid.New()
	}
	if agentID == uuid.Nil {
		agentID = uuid.New()
	}
	if versionID == uuid.Nil {
		versionID = uuid.New()
	}

	// 1. Transaction Simulator MCP Server
	sim := simulator.NewTransactionSimulator(tenantID)
	mgr := mcp.NewConnectionManager(mcp.ManagerConfig{AllowLocalhost: true})
	connID := fmt.Sprintf("mcp-conn-%s", uuid.New().String()[:8])
	err := mgr.RegisterInProcessServer(connID, tenantID, sim.Server())
	require.NoError(t, err)

	// 2. Tool Gateway, Store, Registry, and Handlers
	toolStore := toolgateway.NewMemoryStore()
	toolReg := toolgateway.NewRegistry(toolStore)
	toolHandlers := toolgateway.NewHandlerRegistry()

	readHandlerID := mcp.FormatHandlerID(connID, "get_transaction")
	toolHandlers.Register(readHandlerID, mcp.NewToolHandler(mgr, connID, "get_transaction"))

	writeHandlerID := mcp.FormatHandlerID(connID, "reverse_transaction")
	toolHandlers.Register(writeHandlerID, mcp.NewToolHandler(mgr, connID, "reverse_transaction"))

	ctx := context.Background()
	_, err = toolReg.RegisterTool(ctx, toolgateway.ToolDefinition{
		TenantID:       tenantID,
		Name:           "get_transaction",
		Description:    "Retrieve synthetic transaction",
		Classification: toolgateway.ClassificationRead,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"transaction_id": map[string]any{"type": "string"},
			},
			"required": []any{"transaction_id"},
		},
		HandlerID: readHandlerID,
	})
	require.NoError(t, err)

	_, err = toolReg.RegisterTool(ctx, toolgateway.ToolDefinition{
		TenantID:       tenantID,
		Name:           "reverse_transaction",
		Description:    "Reverse an existing settled transaction",
		Classification: toolgateway.ClassificationWrite,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"transaction_id": map[string]any{"type": "string"},
				"amount":         map[string]any{"type": "number"},
				"reason":         map[string]any{"type": "string"},
			},
			"required": []any{"transaction_id", "amount", "reason"},
		},
		HandlerID: writeHandlerID,
	})
	require.NoError(t, err)

	guardrail := toolgateway.NewCompositeGuardrail(
		toolgateway.NewDestructiveOperationGuardrail(),
		toolgateway.NewParameterBoundsGuardrail(maxReversal),
	)

	configProvider := agentruntime.NewMockConfigProvider()
	configProvider.SetConfig(tenantID, agentID, versionID, domain.Configuration{
		PromptTemplate: "Execute transaction task for {{input.transaction_id}}",
		Tools:          []string{"get_transaction", "reverse_transaction"},
		ExecutionMode:  domain.ExecutionModeAutonomous,
	})

	toolGw := toolgateway.NewGateway(toolgateway.GatewayConfig{
		Registry:        toolReg,
		Store:           toolStore,
		Guardrail:       guardrail,
		HandlerRegistry: toolHandlers,
		ConfigProvider:  configProvider,
		AuditLogger:     toolgateway.NewStoreAuditLogger(toolStore),
	})

	// 3. Agent Runtime with LLMExecutor
	mockLLM := agentruntime.NewMockLLMClient()
	executor, err := agentruntime.NewLLMExecutor(mockLLM, configProvider, agentruntime.WithToolGateway(toolGw))
	require.NoError(t, err)

	rt, err := agentruntime.New(executor)
	require.NoError(t, err)

	activities := temporal.NewAgentActivities(rt)

	return &governedTestEnv{
		TenantID:       tenantID,
		AgentID:        agentID,
		VersionID:      versionID,
		Simulator:      sim,
		MCPManager:     mgr,
		ToolStore:      toolStore,
		ToolRegistry:   toolReg,
		ToolGateway:    toolGw,
		ConfigProvider: configProvider,
		MockLLM:        mockLLM,
		Runtime:        rt,
		Activities:     activities,
	}
}

// setupLiveTemporalWorker initializes a client and starts a live worker listening on the specified task queue.
// It skips the test cleanly if the local Temporal server is unavailable.
func setupLiveTemporalWorker(t *testing.T, taskQueue string, rt agentruntime.AgentRuntime) (*temporal.Client, *temporal.Worker, func()) {
	t.Helper()

	cfg := temporal.ConfigFromEnv()
	cfg.TaskQueue = taskQueue

	c, err := temporal.NewClient(cfg)
	if err != nil {
		t.Skipf("skipping live temporal test: connection to %s failed: %v", cfg.Address, err)
	}

	// Verify health
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err = c.RawClient().CheckHealth(ctx, &client.CheckHealthRequest{})
	if err != nil {
		c.Close()
		t.Skipf("skipping live temporal test: health check failed on %s: %v", cfg.Address, err)
	}

	w, err := temporal.NewWorker(cfg, c.RawClient(), temporal.WithAgentRuntime(rt))
	if err != nil {
		c.Close()
		t.Fatalf("failed to create worker: %v", err)
	}

	if err := w.Start(); err != nil {
		c.Close()
		t.Fatalf("failed to start worker on task queue %s: %v", taskQueue, err)
	}

	cleanup := func() {
		w.Stop()
		c.Close()
	}

	return c, w, cleanup
}

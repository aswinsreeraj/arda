package gateway_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	ardav1 "github.com/aswinsreeraj/arda/gen/go/arda/v1"
	"github.com/aswinsreeraj/arda/pkg/mcp"
	"github.com/aswinsreeraj/arda/pkg/temporal"
	"github.com/aswinsreeraj/arda/pkg/toolgateway"
	"github.com/aswinsreeraj/arda/pkg/vault"
	"github.com/aswinsreeraj/arda/services/execution"
	"github.com/aswinsreeraj/arda/services/gateway/auth"
	"github.com/aswinsreeraj/arda/services/gateway/credentials"
	gatewayhttp "github.com/aswinsreeraj/arda/services/gateway/http"
	"github.com/aswinsreeraj/arda/services/gateway/proxy"
	"github.com/aswinsreeraj/arda/services/gateway/ratelimit"
	registrydomain "github.com/aswinsreeraj/arda/services/registry/domain"
	registrygrpc "github.com/aswinsreeraj/arda/services/registry/grpc"
	registryhttp "github.com/aswinsreeraj/arda/services/registry/http"
	registryservice "github.com/aswinsreeraj/arda/services/registry/service"
	registrystore "github.com/aswinsreeraj/arda/services/registry/store"
	reviewdomain "github.com/aswinsreeraj/arda/services/review/domain"
	reviewgrpc "github.com/aswinsreeraj/arda/services/review/grpc"
	reviewservice "github.com/aswinsreeraj/arda/services/review/service"
	reviewstore "github.com/aswinsreeraj/arda/services/review/store"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/client"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

type tenantIsolationTestEnv struct {
	server       *httptest.Server
	validator    *auth.TokenValidator
	regStore     registrystore.Store
	regService   *registryservice.RegistryService
	reviewStore  *reviewstore.MemoryStore
	toolStore    toolgateway.Store
	toolRegistry toolgateway.ToolRegistry
	credStore    credentials.Store
	credService  *credentials.Service
	mcpManager   *mcp.ConnectionManager
	relService   *mockReliabilityService
	cleanup      func()
}

type isolationWorkflowDispatcher struct{}

func (d *isolationWorkflowDispatcher) StartAgentExecutionWorkflow(ctx context.Context, workflowID string, input temporal.AgentExecutionInput) (client.WorkflowRun, error) {
	return &mockWorkflowRun{workflowID: workflowID, runID: "run-" + uuid.New().String()}, nil
}

func setupTenantIsolationEnv(t *testing.T) *tenantIsolationTestEnv {
	validator, err := auth.NewTokenValidator(getTestConfig())
	require.NoError(t, err)

	// 1. Agent Registry in-memory setup over bufconn gRPC
	regStore := registrystore.NewMemoryStore()
	regSvc := registryservice.NewRegistryService(regStore)
	regGrpcServer := registrygrpc.NewServer(regSvc)

	regLis := bufconn.Listen(1024 * 1024)
	go func() {
		_ = regGrpcServer.Serve(regLis)
	}()

	regConn, err := grpc.NewClient("passthrough://bufnet-isolation-reg",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return regLis.Dial()
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	regClient := ardav1.NewAgentRegistryServiceClient(regConn)

	// 2. Review Service in-memory setup over bufconn gRPC
	revStore := reviewstore.NewMemoryStore()
	revSvc := reviewservice.NewService(revStore, reviewservice.WithProducerSecret("isolation-secret"))
	revGrpcServer := reviewgrpc.NewServer(revSvc)

	revLis := bufconn.Listen(1024 * 1024)
	go func() {
		_ = revGrpcServer.Serve(revLis)
	}()

	revConn, err := grpc.NewClient("passthrough://bufnet-isolation-rev",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return revLis.Dial()
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	revClient := ardav1.NewReviewServiceClient(revConn)

	// 3. Tool Gateway & Store setup
	toolStore := toolgateway.NewMemoryStore()
	toolRegistry := toolgateway.NewRegistry(toolStore)
	toolsHandler := gatewayhttp.NewToolsHandler(toolRegistry, toolStore, gatewayhttp.WriteErrorResponse)

	// 4. Credential Service setup
	vaultStore := vault.NewMemoryStore()
	credStore := credentials.NewMemoryStore()
	credSvc := credentials.NewService(vaultStore, credStore)
	credHandler := credentials.NewHandler(credSvc, gatewayhttp.WriteErrorResponse)

	// 5. MCP Connection Manager
	mcpManager := mcp.NewConnectionManager(mcp.ManagerConfig{AllowLocalhost: true})

	// 6. Reliability Service mock
	relSvc := &mockReliabilityService{
		gateFunc: func(ctx context.Context, req *ardav1.GateRequest) (*ardav1.GateResponse, error) {
			return &ardav1.GateResponse{
				Confidence: 0.96,
				Outcome:    ardav1.GateOutcome_GATE_OUTCOME_PASS,
				ReasonCode: "PASS_VERIFIED",
			}, nil
		},
	}

	// 7. Real Execution Service setup verifying version ownership
	execSvc, err := execution.NewService(&isolationWorkflowDispatcher{}, execution.NewGRPCRegistryAdapter(regClient))
	require.NoError(t, err)

	execRouter := gin.New()
	execHandler := execution.NewHandler(execSvc, validator)
	execHandler.RegisterRoutes(execRouter)

	mockExecServer := httptest.NewServer(execRouter)

	execClient, err := proxy.NewExecutionClient(mockExecServer.URL)
	require.NoError(t, err)

	limiter := ratelimit.NewLimiter(ratelimit.Config{Enabled: false})

	gwHandler := gatewayhttp.NewGateway(gatewayhttp.GatewayConfig{
		JWTValidator:       validator,
		RateLimiter:        limiter,
		RegistryClient:     regClient,
		RegistryService:    regSvc,
		ReviewClient:       revClient,
		ToolsHandler:       toolsHandler,
		CredentialHandler:  credHandler,
		ReliabilityService: relSvc,
		ExecutionClient:    execClient,
	})

	ts := httptest.NewServer(gwHandler)

	cleanup := func() {
		ts.Close()
		mockExecServer.Close()
		_ = regConn.Close()
		_ = revConn.Close()
		regGrpcServer.GracefulStop()
		revGrpcServer.GracefulStop()
	}

	return &tenantIsolationTestEnv{
		server:       ts,
		validator:    validator,
		regStore:     regStore,
		regService:   regSvc,
		reviewStore:  revStore,
		toolStore:    toolStore,
		toolRegistry: toolRegistry,
		credStore:    credStore,
		credService:  credSvc,
		mcpManager:   mcpManager,
		relService:   relSvc,
		cleanup:      cleanup,
	}
}

// 1. agent and agent version multi-tenant isolation

func TestTenantIsolation_AgentsAndVersions(t *testing.T) {
	env := setupTenantIsolationEnv(t)
	defer env.cleanup()

	tenantA := uuid.New()
	tenantB := uuid.New()

	adminTokenA := issueUserToken(t, env.validator, tenantA, auth.RoleCompanyAdmin)
	adminTokenB := issueUserToken(t, env.validator, tenantB, auth.RoleCompanyAdmin)
	devTokenA := issueUserToken(t, env.validator, tenantA, auth.RoleAgentDeveloper)
	devTokenB := issueUserToken(t, env.validator, tenantB, auth.RoleAgentDeveloper)
	revTokenA := issueUserToken(t, env.validator, tenantA, auth.RoleReviewer)
	revTokenB := issueUserToken(t, env.validator, tenantB, auth.RoleReviewer)

	// Step 1: Tenant A creates an agent
	createAgentBody := map[string]any{
		"name": "tenant-a-agent",
		"configuration": map[string]any{
			"prompt_template":       "Proprietary financial analysis agent for Tenant A",
			"tools":                 []string{"calculator"},
			"reliability_threshold": 0.90,
			"execution_mode":        "supervised",
		},
	}
	respA, bodyA := doRequest(env.server, "POST", "/api/v1/agents", adminTokenA, nil, createAgentBody)
	require.Equal(t, http.StatusCreated, respA.StatusCode, "Tenant A should successfully create agent: %s", string(bodyA))

	var detailA registrydomain.AgentDetail
	require.NoError(t, json.Unmarshal(bodyA, &detailA))
	agentIDA := detailA.Agent.ID.String()

	// Step 2: Tenant A can retrieve the agent
	respGetA, bodyGetA := doRequest(env.server, "GET", "/api/v1/agents/"+agentIDA, adminTokenA, nil, nil)
	assert.Equal(t, http.StatusOK, respGetA.StatusCode)
	assert.Contains(t, string(bodyGetA), "tenant-a-agent")

	// Step 3: Tenant A listing contains the agent
	respListA, bodyListA := doRequest(env.server, "GET", "/api/v1/agents", adminTokenA, nil, nil)
	assert.Equal(t, http.StatusOK, respListA.StatusCode)
	assert.Contains(t, string(bodyListA), agentIDA)

	// Step 4: Cross-Tenant Isolation - Tenant B CANNOT retrieve Tenant A's agent (404 Not Found)
	respGetB, _ := doRequest(env.server, "GET", "/api/v1/agents/"+agentIDA, adminTokenB, nil, nil)
	assert.Equal(t, http.StatusNotFound, respGetB.StatusCode, "Tenant B must receive 404 when querying Tenant A's agent")

	// Step 5: Cross-Tenant Isolation - Tenant B listing does NOT contain Tenant A's agent
	respListB, bodyListB := doRequest(env.server, "GET", "/api/v1/agents", adminTokenB, nil, nil)
	assert.Equal(t, http.StatusOK, respListB.StatusCode)
	assert.NotContains(t, string(bodyListB), agentIDA, "Tenant B must not see Tenant A's agent in agent list")

	// Step 6: Cross-Tenant Isolation - Tenant B CANNOT delete Tenant A's agent
	respDelB, _ := doRequest(env.server, "DELETE", "/api/v1/agents/"+agentIDA, adminTokenB, nil, nil)
	assert.Equal(t, http.StatusNotFound, respDelB.StatusCode, "Tenant B must receive 404 when attempting to delete Tenant A's agent")

	// Step 7: Tenant A creates a draft version for its agent
	createVerBody := map[string]any{
		"prompt_template": "You are a secure internal banking assistant.",
		"llm_model":       "gpt-4o",
		"llm_provider":    "openai",
	}
	respVerA, bodyVerA := doRequest(env.server, "POST", "/api/v1/agents/"+agentIDA+"/versions", devTokenA, nil, createVerBody)
	require.Equal(t, http.StatusCreated, respVerA.StatusCode, "Tenant A should create draft version: %s", string(bodyVerA))

	var createdVer registrydomain.AgentVersion
	require.NoError(t, json.Unmarshal(bodyVerA, &createdVer))
	versionIDA := createdVer.ID.String()

	// Step 8: Tenant A can list and retrieve versions
	respVerListA, bodyVerListA := doRequest(env.server, "GET", "/api/v1/agents/"+agentIDA+"/versions", devTokenA, nil, nil)
	assert.Equal(t, http.StatusOK, respVerListA.StatusCode)
	assert.Contains(t, string(bodyVerListA), versionIDA)

	respVerGetA, _ := doRequest(env.server, "GET", "/api/v1/agents/"+agentIDA+"/versions/"+versionIDA, devTokenA, nil, nil)
	assert.Equal(t, http.StatusOK, respVerGetA.StatusCode)

	// Step 9: Cross-Tenant Isolation - Tenant B CANNOT list or get Tenant A's agent versions
	respVerListB, _ := doRequest(env.server, "GET", "/api/v1/agents/"+agentIDA+"/versions", devTokenB, nil, nil)
	assert.Equal(t, http.StatusNotFound, respVerListB.StatusCode)

	respVerGetB, _ := doRequest(env.server, "GET", "/api/v1/agents/"+agentIDA+"/versions/"+versionIDA, devTokenB, nil, nil)
	assert.Equal(t, http.StatusNotFound, respVerGetB.StatusCode)

	// Step 10: Cross-Tenant Isolation - Tenant B CANNOT update or publish Tenant A's version
	updateBody := map[string]any{
		"prompt_template": "Hacked prompt by foreign tenant",
	}
	respVerPutB, _ := doRequest(env.server, "PUT", "/api/v1/agents/"+agentIDA+"/versions/"+versionIDA, devTokenB, nil, updateBody)
	assert.Equal(t, http.StatusNotFound, respVerPutB.StatusCode)

	respPubB, _ := doRequest(env.server, "POST", "/api/v1/agents/"+agentIDA+"/versions/"+versionIDA+"/publish", revTokenB, nil, nil)
	assert.Equal(t, http.StatusNotFound, respPubB.StatusCode)

	// Step 11: Cross-Tenant Isolation - Tenant B CANNOT delete Tenant A's version
	respVerDelB, _ := doRequest(env.server, "DELETE", "/api/v1/agents/"+agentIDA+"/versions/"+versionIDA, adminTokenB, nil, nil)
	assert.Equal(t, http.StatusNotFound, respVerDelB.StatusCode)

	// Step 12: Tenant A Reviewer publishes the version successfully
	respPubA, _ := doRequest(env.server, "POST", "/api/v1/agents/"+agentIDA+"/versions/"+versionIDA+"/publish", revTokenA, nil, nil)
	assert.Equal(t, http.StatusOK, respPubA.StatusCode)

	t.Logf("[ISOLATION] Agents & Versions: Tenant A (%s) created agent=%s version=%s; Tenant B (%s) cross-tenant GET/LIST/PUT/PUBLISH/DELETE blocked (HTTP %d)",
		tenantA.String()[:8], agentIDA[:8], versionIDA[:8], tenantB.String()[:8], respGetB.StatusCode)
}

// 2. execution dispatch isolation

func TestTenantIsolation_ExecutionDispatch(t *testing.T) {
	env := setupTenantIsolationEnv(t)
	defer env.cleanup()

	tenantA := uuid.New()
	tenantB := uuid.New()

	devTokenA := issueUserToken(t, env.validator, tenantA, auth.RoleAgentDeveloper)
	devTokenB := issueUserToken(t, env.validator, tenantB, auth.RoleAgentDeveloper)
	revTokenA := issueUserToken(t, env.validator, tenantA, auth.RoleReviewer)

	// Create and publish Agent in Tenant A
	respA, bodyA := doRequest(env.server, "POST", "/api/v1/agents", devTokenA, nil, map[string]any{
		"name": "agent-for-exec",
		"configuration": map[string]any{
			"prompt_template":       "Calculate analytics.",
			"reliability_threshold": 0.85,
			"execution_mode":        "supervised",
		},
	})
	require.Equal(t, http.StatusCreated, respA.StatusCode)
	var detailExec registrydomain.AgentDetail
	require.NoError(t, json.Unmarshal(bodyA, &detailExec))
	agentIDA := detailExec.Agent.ID.String()

	respV, bodyV := doRequest(env.server, "POST", "/api/v1/agents/"+agentIDA+"/versions", devTokenA, nil, map[string]any{
		"prompt_template": "Calculate analytics.",
		"llm_model":       "gpt-4o",
	})
	require.Equal(t, http.StatusCreated, respV.StatusCode)
	var verExec registrydomain.AgentVersion
	require.NoError(t, json.Unmarshal(bodyV, &verExec))
	verIDA := verExec.ID.String()

	respPub, _ := doRequest(env.server, "POST", "/api/v1/agents/"+agentIDA+"/versions/"+verIDA+"/publish", revTokenA, nil, nil)
	require.Equal(t, http.StatusOK, respPub.StatusCode)

	execPayload := map[string]any{
		"input": map[string]any{
			"query": "Generate report",
		},
		"mode": "async",
	}

	// 1. Tenant A executes its own agent -> succeeds (200 or 202)
	respExecA, bodyExecA := doRequest(env.server, "POST", "/api/v1/agents/"+agentIDA+"/execute", devTokenA, nil, execPayload)
	assert.True(t, respExecA.StatusCode == http.StatusOK || respExecA.StatusCode == http.StatusAccepted,
		"Tenant A should successfully dispatch execution: status=%d, body=%s", respExecA.StatusCode, string(bodyExecA))

	// 2. Tenant B attempts to execute Tenant A's agent -> rejected with 404 Not Found
	respExecB, bodyExecB := doRequest(env.server, "POST", "/api/v1/agents/"+agentIDA+"/execute", devTokenB, nil, execPayload)
	assert.Equal(t, http.StatusNotFound, respExecB.StatusCode,
		"Tenant B must be denied execution of Tenant A's agent: status=%d, body=%s", respExecB.StatusCode, string(bodyExecB))

	// 3. Tenant B attempts with exact version ID pinned -> still rejected with 404
	pinnedPayload := map[string]any{
		"agent_version_id": verIDA,
		"input": map[string]any{
			"query": "Malicious probe",
		},
	}
	respPinnedB, bodyPinnedB := doRequest(env.server, "POST", "/api/v1/agents/"+agentIDA+"/execute", devTokenB, nil, pinnedPayload)
	assert.Equal(t, http.StatusNotFound, respPinnedB.StatusCode,
		"Tenant B pinned execution must be rejected: %s", string(bodyPinnedB))

	t.Logf("[ISOLATION] Execution Dispatch: Tenant A (%s) dispatched HTTP %d; Tenant B (%s) unpinned & version-pinned execution rejected (HTTP %d/%d)",
		tenantA.String()[:8], respExecA.StatusCode, tenantB.String()[:8], respExecB.StatusCode, respPinnedB.StatusCode)
}

// 3. human review queue isolation

func TestTenantIsolation_ReviewCases(t *testing.T) {
	env := setupTenantIsolationEnv(t)
	defer env.cleanup()

	tenantA := uuid.New()
	tenantB := uuid.New()

	revTokenA := issueUserToken(t, env.validator, tenantA, auth.RoleReviewer)
	revTokenB := issueUserToken(t, env.validator, tenantB, auth.RoleReviewer)

	// Seed an escalated review case belonging to Tenant A directly in store
	caseIDA := "case_tenant_a_12345"
	reviewCaseA := &reviewdomain.ReviewCase{
		ID:                   caseIDA,
		TenantID:             tenantA,
		ExecutionID:          "exec-tenant-a",
		AgentID:              uuid.New(),
		AgentName:            "Agent A",
		AgentVersionID:       uuid.New(),
		AgentVersionNumber:   1,
		ExecutionMode:        "realtime",
		Status:               reviewdomain.CaseStatusOpen,
		ProposedDecision:     "APPROVE_TRANSFER",
		Confidence:           0.64,
		ReliabilityThreshold: 0.85,
		EscalationReasons:    []string{"High amount transfer requires manual reviewer approval"},
		CreatedAt:            time.Now().UTC(),
		UpdatedAt:            time.Now().UTC(),
	}
	require.NoError(t, env.reviewStore.CreateCase(context.Background(), reviewCaseA, nil))

	// 1. Tenant A Reviewer can retrieve Tenant A's review case
	respGetA, bodyGetA := doRequest(env.server, "GET", "/api/v1/reviews/"+caseIDA, revTokenA, nil, nil)
	assert.Equal(t, http.StatusOK, respGetA.StatusCode)
	assert.Contains(t, string(bodyGetA), caseIDA)

	// 2. Tenant A Reviewer listing contains Tenant A's case
	respListA, bodyListA := doRequest(env.server, "GET", "/api/v1/reviews", revTokenA, nil, nil)
	assert.Equal(t, http.StatusOK, respListA.StatusCode)
	assert.Contains(t, string(bodyListA), caseIDA)

	// 3. Cross-Tenant Isolation: Tenant B Reviewer CANNOT retrieve Tenant A's review case (404)
	respGetB, _ := doRequest(env.server, "GET", "/api/v1/reviews/"+caseIDA, revTokenB, nil, nil)
	assert.Equal(t, http.StatusNotFound, respGetB.StatusCode, "Tenant B must receive 404 for Tenant A's review case")

	// 4. Cross-Tenant Isolation: Tenant B Reviewer listing does NOT include Tenant A's case
	respListB, bodyListB := doRequest(env.server, "GET", "/api/v1/reviews", revTokenB, nil, nil)
	assert.Equal(t, http.StatusOK, respListB.StatusCode)
	assert.NotContains(t, string(bodyListB), caseIDA, "Tenant B must not see Tenant A's review case in queue")

	// 5. Cross-Tenant Isolation: Tenant B Reviewer CANNOT resolve Tenant A's case
	resolvePayload := map[string]any{
		"decision":  "approve",
		"reason":    "Foreign reviewer approving without authorization",
		"user_id":   "foreign-reviewer",
		"user_role": "reviewer",
	}
	respResB, _ := doRequest(env.server, "POST", "/api/v1/reviews/"+caseIDA+"/resolve", revTokenB, nil, resolvePayload)
	assert.Equal(t, http.StatusNotFound, respResB.StatusCode, "Tenant B must receive 404 when trying to resolve Tenant A's case")

	// 6. Tenant A Reviewer resolves own case -> succeeds
	respResA, bodyResA := doRequest(env.server, "POST", "/api/v1/reviews/"+caseIDA+"/resolve", revTokenA, nil, resolvePayload)
	assert.Equal(t, http.StatusOK, respResA.StatusCode, "Tenant A should resolve case: %s", string(bodyResA))

	t.Logf("[ISOLATION] Review Queue: Tenant A (%s) resolved %s (HTTP %d); Tenant B (%s) GET/LIST/RESOLVE blocked (HTTP %d)",
		tenantA.String()[:8], caseIDA, respResA.StatusCode, tenantB.String()[:8], respResB.StatusCode)
}

// 4. tool registry and governance isolation

func TestTenantIsolation_ToolRegistryAndAudit(t *testing.T) {
	env := setupTenantIsolationEnv(t)
	defer env.cleanup()

	tenantA := uuid.New()
	tenantB := uuid.New()

	adminTokenA := issueUserToken(t, env.validator, tenantA, auth.RoleCompanyAdmin)
	adminTokenB := issueUserToken(t, env.validator, tenantB, auth.RoleCompanyAdmin)

	// 1. Tenant A registers a tool
	createToolBody := map[string]any{
		"name":           "internal_db_query",
		"description":    "Queries tenant A customer DB",
		"classification": "read",
		"handler_id":     "builtin:kb_search",
		"input_schema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string"},
			},
		},
	}
	respToolA, bodyToolA := doRequest(env.server, "POST", "/api/v1/tools", adminTokenA, nil, createToolBody)
	require.Equal(t, http.StatusCreated, respToolA.StatusCode, "Tenant A registers tool: %s", string(bodyToolA))

	var toolMapA map[string]any
	require.NoError(t, json.Unmarshal(bodyToolA, &toolMapA))
	toolIDA := toolMapA["id"].(string)

	// 2. Tenant A can retrieve and list its tool
	respGetToolA, _ := doRequest(env.server, "GET", "/api/v1/tools/"+toolIDA, adminTokenA, nil, nil)
	assert.Equal(t, http.StatusOK, respGetToolA.StatusCode)

	respListToolA, bodyListToolA := doRequest(env.server, "GET", "/api/v1/tools", adminTokenA, nil, nil)
	assert.Equal(t, http.StatusOK, respListToolA.StatusCode)
	assert.Contains(t, string(bodyListToolA), toolIDA)

	// 3. Cross-Tenant Isolation: Tenant B CANNOT retrieve Tenant A's tool (404)
	respGetToolB, _ := doRequest(env.server, "GET", "/api/v1/tools/"+toolIDA, adminTokenB, nil, nil)
	assert.Equal(t, http.StatusNotFound, respGetToolB.StatusCode)

	// 4. Cross-Tenant Isolation: Tenant B listing does NOT contain Tenant A's tool
	respListToolB, bodyListToolB := doRequest(env.server, "GET", "/api/v1/tools", adminTokenB, nil, nil)
	assert.Equal(t, http.StatusOK, respListToolB.StatusCode)
	assert.NotContains(t, string(bodyListToolB), toolIDA)

	// 5. Cross-Tenant Isolation: Tenant B CANNOT update, enable, or delete Tenant A's tool
	updateToolBody := map[string]any{
		"description": "Attempted foreign update",
	}
	respPutToolB, _ := doRequest(env.server, "PUT", "/api/v1/tools/"+toolIDA, adminTokenB, nil, updateToolBody)
	assert.Equal(t, http.StatusNotFound, respPutToolB.StatusCode)

	respPatchToolB, _ := doRequest(env.server, "PATCH", "/api/v1/tools/"+toolIDA+"/enable", adminTokenB, nil, map[string]any{"enabled": false})
	assert.Equal(t, http.StatusNotFound, respPatchToolB.StatusCode)

	respDelToolB, _ := doRequest(env.server, "DELETE", "/api/v1/tools/"+toolIDA, adminTokenB, nil, nil)
	assert.Equal(t, http.StatusNotFound, respDelToolB.StatusCode)

	// 6. Cross-Tenant Audit Log Isolation:
	// Record audit events for both Tenant A and Tenant B
	now := time.Now().UTC()
	err := env.toolStore.SaveAuditEvent(context.Background(), &toolgateway.AuditEvent{
		EventID:            "audit-a-1",
		TenantID:           tenantA,
		ExecutionID:        "exec-a-1",
		AgentID:            uuid.New(),
		AgentVersionID:     uuid.New(),
		ToolID:             toolIDA,
		ToolName:           "internal_db_query",
		ToolVersion:        1,
		InvocationID:       "inv-a-1",
		Classification:     toolgateway.ClassificationRead,
		Allowed:            true,
		SanitizedArguments: map[string]any{"query": "SELECT 1"},
		DurationMs:         12,
		Timestamp:          now,
	})
	require.NoError(t, err)

	err = env.toolStore.SaveAuditEvent(context.Background(), &toolgateway.AuditEvent{
		EventID:            "audit-b-1",
		TenantID:           tenantB,
		ExecutionID:        "exec-b-1",
		AgentID:            uuid.New(),
		AgentVersionID:     uuid.New(),
		ToolID:             uuid.New().String(),
		ToolName:           "other_tool",
		ToolVersion:        1,
		InvocationID:       "inv-b-1",
		Classification:     toolgateway.ClassificationWrite,
		Allowed:            false,
		DenialCode:         "POLICY_VIOLATION",
		SanitizedArguments: map[string]any{"action": "drop table"},
		DurationMs:         5,
		Timestamp:          now,
	})
	require.NoError(t, err)

	// Tenant A queries audit trail: gets audit-a-1, NEVER audit-b-1
	respAuditA, bodyAuditA := doRequest(env.server, "GET", "/api/v1/tools/audit", adminTokenA, nil, nil)
	assert.Equal(t, http.StatusOK, respAuditA.StatusCode)
	assert.Contains(t, string(bodyAuditA), "audit-a-1")
	assert.NotContains(t, string(bodyAuditA), "audit-b-1", "Tenant A must never see Tenant B's audit events")

	// Tenant B queries audit trail: gets audit-b-1, NEVER audit-a-1
	respAuditB, bodyAuditB := doRequest(env.server, "GET", "/api/v1/tools/audit", adminTokenB, nil, nil)
	assert.Equal(t, http.StatusOK, respAuditB.StatusCode)
	assert.Contains(t, string(bodyAuditB), "audit-b-1")
	assert.NotContains(t, string(bodyAuditB), "audit-a-1", "Tenant B must never see Tenant A's audit events")

	t.Logf("[ISOLATION] Tool Registry & Audit: Tenant B cross-tenant GET/PUT/ENABLE/DELETE on tool=%s rejected (HTTP %d); audit queries strictly partitioned (audit-a-1 vs audit-b-1)",
		toolIDA[:8], respGetToolB.StatusCode)
}

// 5. credential and llm configuration isolation

func TestTenantIsolation_Credentials(t *testing.T) {
	env := setupTenantIsolationEnv(t)
	defer env.cleanup()

	tenantA := uuid.New()
	tenantB := uuid.New()

	adminTokenA := issueUserToken(t, env.validator, tenantA, auth.RoleCompanyAdmin)
	adminTokenB := issueUserToken(t, env.validator, tenantB, auth.RoleCompanyAdmin)

	// 1. Tenant A stores an LLM API key
	credBodyA := map[string]any{
		"category":     "llm",
		"provider":     "openai",
		"secret_value": "sk-secret-tenant-a-key-9999",
	}
	respCredA, bodyCredA := doRequest(env.server, "POST", "/api/v1/credentials", adminTokenA, nil, credBodyA)
	require.Equal(t, http.StatusCreated, respCredA.StatusCode, "Tenant A saves credential: %s", string(bodyCredA))

	var credMapA map[string]any
	require.NoError(t, json.Unmarshal(bodyCredA, &credMapA))
	credIDA := credMapA["id"].(string)

	// 2. Tenant A can get and list the credential
	respGetA, _ := doRequest(env.server, "GET", "/api/v1/credentials/"+credIDA, adminTokenA, nil, nil)
	assert.Equal(t, http.StatusOK, respGetA.StatusCode)

	respListA, bodyListA := doRequest(env.server, "GET", "/api/v1/credentials", adminTokenA, nil, nil)
	assert.Equal(t, http.StatusOK, respListA.StatusCode)
	assert.Contains(t, string(bodyListA), credIDA)

	// 3. Cross-Tenant Isolation: Tenant B CANNOT get Tenant A's credential (404)
	respGetB, _ := doRequest(env.server, "GET", "/api/v1/credentials/"+credIDA, adminTokenB, nil, nil)
	assert.Equal(t, http.StatusNotFound, respGetB.StatusCode, "Tenant B must receive 404 for foreign credential")

	// 4. Cross-Tenant Isolation: Tenant B listing does NOT contain Tenant A's credential
	respListB, bodyListB := doRequest(env.server, "GET", "/api/v1/credentials", adminTokenB, nil, nil)
	assert.Equal(t, http.StatusOK, respListB.StatusCode)
	assert.NotContains(t, string(bodyListB), credIDA, "Tenant B must not see Tenant A's credentials")

	// 5. Cross-Tenant Isolation: Tenant B CANNOT verify or delete Tenant A's credential
	respVerB, _ := doRequest(env.server, "POST", "/api/v1/credentials/"+credIDA+"/verify", adminTokenB, nil, nil)
	assert.Equal(t, http.StatusNotFound, respVerB.StatusCode)

	respDelB, _ := doRequest(env.server, "DELETE", "/api/v1/credentials/"+credIDA, adminTokenB, nil, nil)
	assert.Equal(t, http.StatusNotFound, respDelB.StatusCode)

	t.Logf("[ISOLATION] Vault Credentials: Tenant A (%s) stored openai key id=%s; Tenant B (%s) GET/LIST/VERIFY/DELETE blocked (HTTP %d)",
		tenantA.String()[:8], credIDA[:8], tenantB.String()[:8], respGetB.StatusCode)
}

// 6. mcp connection manager multi-tenant isolation

func TestTenantIsolation_MCPConnectionManager(t *testing.T) {
	mgr := mcp.NewConnectionManager(mcp.ManagerConfig{AllowLocalhost: true})
	ctx := context.Background()

	tenantA := uuid.New()
	tenantB := uuid.New()

	// 1. Tenant A registers a custom internal MCP connection
	connDefA := mcp.ConnectionDefinition{
		ID:         "internal-erp-conn",
		TenantID:   tenantA,
		ServerName: "internal-erp",
		Endpoint:   "http://localhost:9099/mcp",
		Transport:  mcp.TransportStreamableHTTP,
	}
	registeredA, err := mgr.RegisterConnection(ctx, connDefA)
	require.NoError(t, err)
	assert.Equal(t, tenantA, registeredA.TenantID)

	// 2. Tenant A can retrieve the connection
	gotA, err := mgr.GetConnection(ctx, tenantA, "internal-erp-conn")
	require.NoError(t, err)
	assert.Equal(t, "internal-erp-conn", gotA.ID)
	assert.Equal(t, tenantA, gotA.TenantID)

	// 3. Tenant A listing includes the connection
	listA, err := mgr.ListConnections(ctx, tenantA)
	require.NoError(t, err)
	require.Len(t, listA, 1)
	assert.Equal(t, "internal-erp-conn", listA[0].ID)

	// 4. Cross-Tenant Isolation: Tenant B CANNOT retrieve Tenant A's MCP connection
	gotB, getErrB := mgr.GetConnection(ctx, tenantB, "internal-erp-conn")
	assert.ErrorIs(t, getErrB, mcp.ErrConnectionNotFound, "Tenant B must not access Tenant A's MCP connection")
	assert.Nil(t, gotB)

	// 5. Cross-Tenant Isolation: Tenant B listing is empty (does not expose Tenant A's connection)
	listB, err := mgr.ListConnections(ctx, tenantB)
	require.NoError(t, err)
	assert.Empty(t, listB, "Tenant B must not see foreign connections")

	t.Logf("[ISOLATION] MCP Connection Pool: Tenant A (%s) connection=%s; Tenant B (%s) GetConnection -> %v, ListConnections -> 0 entries",
		tenantA.String()[:8], gotA.ID, tenantB.String()[:8], getErrB)
}

// 7. reliability gate endpoint & header spoofing prevention

func TestTenantIsolation_ReliabilityGateAntiSpoofing(t *testing.T) {
	env := setupTenantIsolationEnv(t)
	defer env.cleanup()

	tenantA := uuid.New()
	tenantB := uuid.New()

	adminTokenA := issueUserToken(t, env.validator, tenantA, auth.RoleCompanyAdmin)

	var recordedTenantInGate string
	env.relService.gateFunc = func(ctx context.Context, req *ardav1.GateRequest) (*ardav1.GateResponse, error) {
		recordedTenantInGate = req.TenantId
		return &ardav1.GateResponse{
			Confidence: 0.95,
			Outcome:    ardav1.GateOutcome_GATE_OUTCOME_PASS,
			ReasonCode: "APPROVED",
		}, nil
	}

	gateReq := map[string]any{
		"agent_id":          uuid.New().String(),
		"case_description":  "Execute wire transfer evaluation",
		"proposed_decision": "APPROVE",
	}

	// Caller authenticates as Tenant A, but tries to inject X-Tenant-ID header for Tenant B
	extraHeaders := map[string]string{
		registryhttp.TenantHeader: tenantB.String(),
	}

	resp, body := doRequest(env.server, "POST", "/api/v1/reliability/gate", adminTokenA, extraHeaders, gateReq)
	assert.Equal(t, http.StatusOK, resp.StatusCode, "Gate call should succeed: %s", string(body))

	// The upstream gate request MUST be evaluated for Tenant A (the JWT identity), NOT Tenant B (the spoofed header)
	assert.Equal(t, tenantA.String(), recordedTenantInGate,
		"Tenant identity must originate exclusively from validated JWT claims, ignoring spoofed client header")

	t.Logf("[ISOLATION] Reliability Gate Anti-Spoofing: caller JWT=%s sent spoofed X-Tenant-ID=%s; upstream GateRequest received tenant_id=%s",
		tenantA.String()[:8], tenantB.String()[:8], recordedTenantInGate[:8])
}

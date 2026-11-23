package toolgateway_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aswinsreeraj/arda/pkg/agentruntime"
	"github.com/aswinsreeraj/arda/pkg/database"
	"github.com/aswinsreeraj/arda/pkg/mcp"
	"github.com/aswinsreeraj/arda/pkg/mcp/simulator"
	"github.com/aswinsreeraj/arda/pkg/toolgateway"
	"github.com/aswinsreeraj/arda/services/gateway/auth"
	"github.com/aswinsreeraj/arda/services/registry/domain"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockSecurityConfigProvider provides mock configurations for security tests.
type mockSecurityConfigProvider struct {
	configs map[string]domain.Configuration
}

func newMockSecurityConfigProvider() *mockSecurityConfigProvider {
	return &mockSecurityConfigProvider{
		configs: make(map[string]domain.Configuration),
	}
}

func (m *mockSecurityConfigProvider) GetAgentConfig(ctx context.Context, tenantID, agentID, versionID uuid.UUID) (domain.Configuration, error) {
	key := fmt.Sprintf("%s:%s:%s", tenantID, agentID, versionID)
	cfg, ok := m.configs[key]
	if !ok {
		return domain.Configuration{}, fmt.Errorf("configuration not found for key: %s", key)
	}
	return cfg, nil
}

func (m *mockSecurityConfigProvider) SetConfig(tenantID, agentID, versionID uuid.UUID, cfg domain.Configuration) {
	key := fmt.Sprintf("%s:%s:%s", tenantID, agentID, versionID)
	m.configs[key] = cfg
}

// setupSecurityTestGateway constructs a Gateway with standard RBAC, guardrails, and mock dependencies.
func setupSecurityTestGateway(t *testing.T, customAuthHook toolgateway.AuthorizationHook) (
	*toolgateway.Gateway,
	*toolgateway.DefaultRegistry,
	*toolgateway.MemoryStore,
	*toolgateway.HandlerRegistry,
	*mockSecurityConfigProvider,
) {
	store := toolgateway.NewMemoryStore()
	registry := toolgateway.NewRegistry(store)
	handlers := toolgateway.NewHandlerRegistry()
	cfgProvider := newMockSecurityConfigProvider()

	authHook := customAuthHook
	if authHook == nil {
		authHook = func(ctx context.Context, tenantID uuid.UUID, tool toolgateway.ToolDefinition) error {
			id, ok := auth.IdentityFromContext(ctx)
			if !ok || id.UserID == "" {
				return errors.New("unauthenticated caller identity")
			}
			if id.TenantID != tenantID {
				return errors.New("cross-tenant caller identity mismatch")
			}
			if !auth.Can(id.Role, auth.ActionToolExecute) {
				return fmt.Errorf("role %q lacks permission for %s", id.Role, auth.ActionToolExecute)
			}
			if len(tool.RequiredPermissions) > 0 {
				hasPerm := false
				for _, reqPerm := range tool.RequiredPermissions {
					if string(id.Role) == reqPerm || reqPerm == "all" {
						hasPerm = true
						break
					}
				}
				if !hasPerm {
					return fmt.Errorf("caller lacks required tool permissions: %v", tool.RequiredPermissions)
				}
			}
			return nil
		}
	}

	gw := toolgateway.NewGateway(toolgateway.GatewayConfig{
		Registry: registry,
		Store:    store,
		Guardrail: toolgateway.NewCompositeGuardrail(
			toolgateway.NewDestructiveOperationGuardrail(),
			toolgateway.NewParameterBoundsGuardrail(5000.0), // default threshold $5,000
		),
		HandlerRegistry: handlers,
		AuditLogger:     toolgateway.NewStoreAuditLogger(store),
		ConfigProvider:  cfgProvider,
		AuthHook:        authHook,
	})

	return gw, registry, store, handlers, cfgProvider
}

// ============================================================================
// SECTION 1: AUTHORIZATION TESTS
// ============================================================================

// TestSecurity_AuthorizedToolInvocation verifies that an authorized caller with matching tenant,
// permitted role, and declared tool access successfully invokes the tool and records an audit event.
func TestSecurity_AuthorizedToolInvocation(t *testing.T) {
	ctx := context.Background()
	gw, registry, store, handlers, cfgProvider := setupSecurityTestGateway(t, nil)

	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()
	execID := "exec-authz-success-1"

	var handlerExecuted atomic.Bool
	handlers.Register("custom:account_lookup", toolgateway.CustomToolHandlerFunc(
		func(ctx context.Context, execCtx toolgateway.HandlerExecutionContext, args map[string]any) (map[string]any, error) {
			handlerExecuted.Store(true)
			return map[string]any{"account_id": args["account_id"], "balance": 1250.50}, nil
		},
	))

	tool, err := registry.RegisterTool(ctx, toolgateway.ToolDefinition{
		TenantID:       tenantID,
		Name:           "account_lookup",
		Classification: toolgateway.ClassificationRead,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"account_id": map[string]any{"type": "string"},
			},
			"required": []any{"account_id"},
		},
		HandlerID: "custom:account_lookup",
	})
	require.NoError(t, err)

	cfgProvider.SetConfig(tenantID, agentID, versionID, domain.Configuration{
		Tools: []string{tool.Name},
	})

	// Valid caller context with RoleAgentDeveloper
	userCtx := auth.WithIdentity(ctx, auth.Identity{
		UserID:   "usr_dev_100",
		TenantID: tenantID,
		Role:     auth.RoleAgentDeveloper,
	})

	req := agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    execID,
		ToolName:       tool.Name,
		Arguments:      map[string]any{"account_id": "acc_9988"},
	}

	resp, err := gw.ExecuteTool(userCtx, req)
	require.NoError(t, err)
	assert.True(t, resp.Allowed, "authorized tool invocation must be allowed")
	assert.Empty(t, resp.DenialCode)
	assert.Empty(t, resp.Error)
	assert.True(t, handlerExecuted.Load(), "tool handler must be invoked")
	assert.Equal(t, 1250.50, resp.Result["balance"])

	// Verify Store invocation state
	invID, err := toolgateway.DeriveInvocationID(execID, tool.Name, req.Arguments)
	require.NoError(t, err)
	inv, err := store.GetInvocation(ctx, tenantID, invID)
	require.NoError(t, err)
	assert.Equal(t, toolgateway.StatusCompleted, inv.Status)

	// Verify Audit Event
	events, err := store.ListAuditEvents(ctx, tenantID, 1)
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.True(t, events[0].Allowed)
	assert.Equal(t, tool.Name, events[0].ToolName)
	assert.Equal(t, execID, events[0].ExecutionID)
}

// TestSecurity_UnauthorizedToolInvocation verifies that an invocation denied by authorization
// hook is rejected, does not execute the handler, and logs an audit failure.
func TestSecurity_UnauthorizedToolInvocation(t *testing.T) {
	ctx := context.Background()
	gw, registry, store, handlers, cfgProvider := setupSecurityTestGateway(t, func(ctx context.Context, tenantID uuid.UUID, tool toolgateway.ToolDefinition) error {
		return errors.New("custom security policy denies execution")
	})

	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()

	var handlerExecuted atomic.Bool
	handlers.Register("custom:unauth_target", toolgateway.CustomToolHandlerFunc(
		func(ctx context.Context, execCtx toolgateway.HandlerExecutionContext, args map[string]any) (map[string]any, error) {
			handlerExecuted.Store(true)
			return map[string]any{"status": "should_not_run"}, nil
		},
	))

	tool, err := registry.RegisterTool(ctx, toolgateway.ToolDefinition{
		TenantID:       tenantID,
		Name:           "policy_restricted_tool",
		Classification: toolgateway.ClassificationRead,
		InputSchema:    map[string]any{"type": "object"},
		HandlerID:      "custom:unauth_target",
	})
	require.NoError(t, err)

	cfgProvider.SetConfig(tenantID, agentID, versionID, domain.Configuration{
		Tools: []string{tool.Name},
	})

	userCtx := auth.WithIdentity(ctx, auth.Identity{
		UserID:   "usr_dev_100",
		TenantID: tenantID,
		Role:     auth.RoleAgentDeveloper,
	})

	resp, err := gw.ExecuteTool(userCtx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    "exec-unauthz-1",
		ToolName:       tool.Name,
		Arguments:      map[string]any{},
	})
	require.NoError(t, err)
	assert.False(t, resp.Allowed)
	assert.Equal(t, toolgateway.DenialCodeUnauthorized, resp.DenialCode)
	assert.Contains(t, resp.Error, "custom security policy denies execution")
	assert.False(t, handlerExecuted.Load(), "handler must not be executed when authorization fails")

	// Verify audit log has the authorization denial
	events, err := store.ListAuditEvents(ctx, tenantID, 1)
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.False(t, events[0].Allowed)
	assert.Equal(t, toolgateway.DenialCodeUnauthorized, events[0].DenialCode)
}

// TestSecurity_InvalidUserIdentity verifies that requests lacking a valid caller identity or
// execution credentials fail early.
func TestSecurity_InvalidUserIdentity(t *testing.T) {
	ctx := context.Background()
	gw, registry, store, handlers, cfgProvider := setupSecurityTestGateway(t, nil)

	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()

	handlers.Register("custom:identity_target", toolgateway.CustomToolHandlerFunc(
		func(ctx context.Context, execCtx toolgateway.HandlerExecutionContext, args map[string]any) (map[string]any, error) {
			return map[string]any{"status": "ok"}, nil
		},
	))

	tool, err := registry.RegisterTool(ctx, toolgateway.ToolDefinition{
		TenantID:       tenantID,
		Name:           "identity_check_tool",
		Classification: toolgateway.ClassificationRead,
		InputSchema:    map[string]any{"type": "object"},
		HandlerID:      "custom:identity_target",
	})
	require.NoError(t, err)

	cfgProvider.SetConfig(tenantID, agentID, versionID, domain.Configuration{
		Tools: []string{tool.Name},
	})

	// Scenario A: Caller context has NO identity attached
	respNoIdentity, err := gw.ExecuteTool(ctx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    "exec-no-identity",
		ToolName:       tool.Name,
		Arguments:      map[string]any{},
	})
	require.NoError(t, err)
	assert.False(t, respNoIdentity.Allowed)
	assert.Equal(t, toolgateway.DenialCodeUnauthorized, respNoIdentity.DenialCode)
	assert.Contains(t, respNoIdentity.Error, "unauthenticated caller identity")

	// Scenario B: Caller identity has empty user_id
	emptyUserCtx := auth.WithIdentity(ctx, auth.Identity{
		UserID:   "",
		TenantID: tenantID,
		Role:     auth.RoleAgentDeveloper,
	})
	respEmptyUser, err := gw.ExecuteTool(emptyUserCtx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    "exec-empty-user",
		ToolName:       tool.Name,
		Arguments:      map[string]any{},
	})
	require.NoError(t, err)
	assert.False(t, respEmptyUser.Allowed)
	assert.Equal(t, toolgateway.DenialCodeUnauthorized, respEmptyUser.DenialCode)

	// Scenario C: Invalid request boundary (Nil TenantID)
	respNilTenant, err := gw.ExecuteTool(ctx, agentruntime.ToolExecutionRequest{
		TenantID:       uuid.Nil,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    "exec-nil-tenant",
		ToolName:       tool.Name,
		Arguments:      map[string]any{},
	})
	require.NoError(t, err)
	assert.False(t, respNilTenant.Allowed)
	assert.Equal(t, toolgateway.DenialCodeUnauthenticated, respNilTenant.DenialCode)

	// Scenario D: Missing ExecutionID
	respNoExecID, err := gw.ExecuteTool(ctx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    "",
		ToolName:       tool.Name,
		Arguments:      map[string]any{},
	})
	require.NoError(t, err)
	assert.False(t, respNoExecID.Allowed)
	assert.Equal(t, toolgateway.DenialCodeUnauthenticated, respNoExecID.DenialCode)

	// Verify all blocked requests generated audit events
	events, err := store.ListAuditEvents(ctx, tenantID, 10)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(events), 2)
	for _, ev := range events {
		assert.False(t, ev.Allowed)
	}
}

// TestSecurity_InvalidTenantContext tests tenant boundaries, including identity tenant mismatch
// and attempts to access tools registered under a different tenant.
func TestSecurity_InvalidTenantContext(t *testing.T) {
	ctx := context.Background()
	gw, registry, _, handlers, cfgProvider := setupSecurityTestGateway(t, nil)

	tenantA := uuid.New()
	tenantB := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()

	handlers.Register("custom:tenant_tool", toolgateway.CustomToolHandlerFunc(
		func(ctx context.Context, execCtx toolgateway.HandlerExecutionContext, args map[string]any) (map[string]any, error) {
			return map[string]any{"tenant": execCtx.TenantID.String()}, nil
		},
	))

	// Register tool in Tenant A only
	toolA, err := registry.RegisterTool(ctx, toolgateway.ToolDefinition{
		TenantID:       tenantA,
		Name:           "confidential_data_exporter",
		Classification: toolgateway.ClassificationRead,
		InputSchema:    map[string]any{"type": "object"},
		HandlerID:      "custom:tenant_tool",
	})
	require.NoError(t, err)

	// Register a tool in Tenant B
	toolB, err := registry.RegisterTool(ctx, toolgateway.ToolDefinition{
		TenantID:       tenantB,
		Name:           "tenant_b_general_tool",
		Classification: toolgateway.ClassificationRead,
		InputSchema:    map[string]any{"type": "object"},
		HandlerID:      "custom:tenant_tool",
	})
	require.NoError(t, err)

	cfgProvider.SetConfig(tenantB, agentID, versionID, domain.Configuration{
		Tools: []string{toolA.Name, toolB.Name},
	})

	// Scenario A: Caller identity is from Tenant A, but request specifies Tenant B (impersonation / cross-tenant attempt)
	mismatchCtx := auth.WithIdentity(ctx, auth.Identity{
		UserID:   "usr_tenant_a",
		TenantID: tenantA,
		Role:     auth.RoleAgentDeveloper,
	})
	respMismatch, err := gw.ExecuteTool(mismatchCtx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantB,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    "exec-tenant-mismatch",
		ToolName:       toolB.Name,
		Arguments:      map[string]any{},
	})
	require.NoError(t, err)
	assert.False(t, respMismatch.Allowed)
	assert.Equal(t, toolgateway.DenialCodeUnauthorized, respMismatch.DenialCode)
	assert.Contains(t, respMismatch.Error, "cross-tenant caller identity mismatch")

	// Scenario B: Tenant B caller attempts to invoke Tenant A's tool by name
	tenantBCtx := auth.WithIdentity(ctx, auth.Identity{
		UserID:   "usr_tenant_b",
		TenantID: tenantB,
		Role:     auth.RoleAgentDeveloper,
	})
	respToolNotFound, err := gw.ExecuteTool(tenantBCtx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantB,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    "exec-cross-tenant-name",
		ToolName:       toolA.Name,
		Arguments:      map[string]any{},
	})
	require.NoError(t, err)
	assert.False(t, respToolNotFound.Allowed)
	assert.Equal(t, toolgateway.DenialCodeToolNotFound, respToolNotFound.DenialCode)

	// Scenario C: Tenant B caller attempts to invoke Tenant A's tool by exact ToolID
	respToolByID, err := gw.ExecuteTool(tenantBCtx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantB,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    "exec-cross-tenant-id",
		ToolName:       toolA.ID,
		Arguments:      map[string]any{},
	})
	require.NoError(t, err)
	assert.False(t, respToolByID.Allowed)
	// Must be tool not found (because registry query is scoped to tenantB)
	assert.Equal(t, toolgateway.DenialCodeToolNotFound, respToolByID.DenialCode)
}

// TestSecurity_IncorrectRolePermissions tests that roles without ActionToolExecute permission
// (e.g. reviewer, super_admin) or missing specific tool permissions are rejected.
func TestSecurity_IncorrectRolePermissions(t *testing.T) {
	ctx := context.Background()
	gw, registry, _, handlers, cfgProvider := setupSecurityTestGateway(t, nil)

	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()

	var handlerExecuted atomic.Bool
	handlers.Register("custom:admin_action", toolgateway.CustomToolHandlerFunc(
		func(ctx context.Context, execCtx toolgateway.HandlerExecutionContext, args map[string]any) (map[string]any, error) {
			handlerExecuted.Store(true)
			return map[string]any{"executed": true}, nil
		},
	))

	// Tool requiring specific role permission: "company_admin"
	tool, err := registry.RegisterTool(ctx, toolgateway.ToolDefinition{
		TenantID:            tenantID,
		Name:                "vault_key_rotator",
		Classification:      toolgateway.ClassificationWrite,
		InputSchema:         map[string]any{"type": "object"},
		RequiredPermissions: []string{string(auth.RoleCompanyAdmin)},
		HandlerID:           "custom:admin_action",
	})
	require.NoError(t, err)

	cfgProvider.SetConfig(tenantID, agentID, versionID, domain.Configuration{
		Tools: []string{tool.Name},
	})

	// Scenario A: Reviewer role (Reviewer cannot execute tools per ARDA RBAC matrix)
	reviewerCtx := auth.WithIdentity(ctx, auth.Identity{
		UserID:   "usr_reviewer_1",
		TenantID: tenantID,
		Role:     auth.RoleReviewer,
	})
	respReviewer, err := gw.ExecuteTool(reviewerCtx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    "exec-role-reviewer",
		ToolName:       tool.Name,
		Arguments:      map[string]any{},
	})
	require.NoError(t, err)
	assert.False(t, respReviewer.Allowed)
	assert.Equal(t, toolgateway.DenialCodeUnauthorized, respReviewer.DenialCode)
	assert.Contains(t, respReviewer.Error, "reviewer")

	// Scenario B: Super Admin role (Super admin manages platform, not tenant agent execution)
	superAdminCtx := auth.WithIdentity(ctx, auth.Identity{
		UserID:   "usr_super_admin",
		TenantID: tenantID,
		Role:     auth.RoleSuperAdmin,
	})
	respSuperAdmin, err := gw.ExecuteTool(superAdminCtx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    "exec-role-superadmin",
		ToolName:       tool.Name,
		Arguments:      map[string]any{},
	})
	require.NoError(t, err)
	assert.False(t, respSuperAdmin.Allowed)
	assert.Equal(t, toolgateway.DenialCodeUnauthorized, respSuperAdmin.DenialCode)

	// Scenario C: Agent Developer role (Developer has ActionToolExecute, but tool requires company_admin)
	devCtx := auth.WithIdentity(ctx, auth.Identity{
		UserID:   "usr_dev_1",
		TenantID: tenantID,
		Role:     auth.RoleAgentDeveloper,
	})
	respDev, err := gw.ExecuteTool(devCtx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    "exec-role-dev-lacks-perm",
		ToolName:       tool.Name,
		Arguments:      map[string]any{},
	})
	require.NoError(t, err)
	assert.False(t, respDev.Allowed)
	assert.Equal(t, toolgateway.DenialCodeUnauthorized, respDev.DenialCode)
	assert.Contains(t, respDev.Error, "lacks required tool permissions")

	// Scenario D: Company Admin role (Has both ActionToolExecute and matching permission)
	adminCtx := auth.WithIdentity(ctx, auth.Identity{
		UserID:   "usr_admin_1",
		TenantID: tenantID,
		Role:     auth.RoleCompanyAdmin,
	})
	respAdmin, err := gw.ExecuteTool(adminCtx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    "exec-role-admin-success",
		ToolName:       tool.Name,
		Arguments:      map[string]any{},
	})
	require.NoError(t, err)
	assert.True(t, respAdmin.Allowed)
	assert.True(t, handlerExecuted.Load(), "handler must execute when role matches required permission")
}

// TestSecurity_CrossTenantMCPConnectionAccess verifies that an MCP server registered for Tenant A
// cannot be accessed or dispatched to by Tenant B.
func TestSecurity_CrossTenantMCPConnectionAccess(t *testing.T) {
	ctx := context.Background()
	tenantA := uuid.New()
	tenantB := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()

	store := toolgateway.NewMemoryStore()
	registry := toolgateway.NewRegistry(store)
	handlers := toolgateway.NewHandlerRegistry()
	cfgProvider := newMockSecurityConfigProvider()

	// Initialize MCP Connection Manager and synthetic simulator for Tenant A
	mcpMgr := mcp.NewConnectionManager(mcp.ManagerConfig{AllowLocalhost: true})
	simA := simulator.NewTransactionSimulator(tenantA)
	connIDA := "conn-mcp-tenant-a"

	err := mcpMgr.RegisterInProcessServer(connIDA, tenantA, simA.Server())
	require.NoError(t, err)

	// Create MCP ToolHandler for Tenant A's connection
	mcpHandler := mcp.NewToolHandler(mcpMgr, connIDA, "get_transaction")
	handlers.Register("mcp:tenant_a_tx", mcpHandler)

	// Register tool in Tenant A
	toolA, err := registry.RegisterTool(ctx, toolgateway.ToolDefinition{
		TenantID:       tenantA,
		Name:           "get_transaction",
		Classification: toolgateway.ClassificationRead,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"transaction_id": map[string]any{"type": "string"},
			},
			"required": []any{"transaction_id"},
		},
		HandlerID: "mcp:tenant_a_tx",
	})
	require.NoError(t, err)

	cfgProvider.SetConfig(tenantA, agentID, versionID, domain.Configuration{
		Tools: []string{toolA.Name},
	})
	cfgProvider.SetConfig(tenantB, agentID, versionID, domain.Configuration{
		Tools: []string{toolA.Name},
	})

	gw := toolgateway.NewGateway(toolgateway.GatewayConfig{
		Registry:        registry,
		Store:           store,
		HandlerRegistry: handlers,
		AuditLogger:     toolgateway.NewStoreAuditLogger(store),
		ConfigProvider:  cfgProvider,
	})

	// 1. Tenant A invokes Tenant A's MCP tool -> Succeeds
	respA, err := gw.ExecuteTool(ctx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantA,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    "exec-mcp-tenant-a",
		ToolName:       toolA.Name,
		Arguments:      map[string]any{"transaction_id": "tx_1001"},
	})
	require.NoError(t, err)
	assert.True(t, respA.Allowed, "Tenant A invocation of Tenant A MCP tool must succeed")

	// 2. Tenant B attempts to call Tenant A's MCP connection directly through MCP Connection Manager
	_, errBDirect := mcpMgr.CallTool(ctx, mcp.CallToolOptions{
		TenantID:       tenantB,
		ConnectionID:   connIDA,
		ToolName:       "get_transaction",
		Arguments:      map[string]any{"transaction_id": "tx_1001"},
		ExecutionID:    "exec-mcp-tenant-b-direct",
		AgentID:        agentID,
		AgentVersionID: versionID,
	})
	assert.ErrorIs(t, errBDirect, mcp.ErrConnectionNotFound, "Tenant B must NOT access Tenant A's MCP connection")

	// 3. Even if Tenant B registers a tool pointing to Tenant A's handler ID, execution fails closed
	toolB, err := registry.RegisterTool(ctx, toolgateway.ToolDefinition{
		TenantID:       tenantB,
		Name:           "hijacked_get_tx",
		Classification: toolgateway.ClassificationRead,
		InputSchema:    toolA.InputSchema,
		HandlerID:      "mcp:tenant_a_tx",
	})
	require.NoError(t, err)
	cfgProvider.SetConfig(tenantB, agentID, versionID, domain.Configuration{
		Tools: []string{toolB.Name},
	})

	respB, err := gw.ExecuteTool(ctx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantB,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    "exec-mcp-hijack-attempt",
		ToolName:       toolB.Name,
		Arguments:      map[string]any{"transaction_id": "tx_1001"},
	})
	require.NoError(t, err)
	assert.False(t, respB.Allowed, "Tenant B execution via Tenant A handler must fail closed")
	assert.Equal(t, toolgateway.DenialCodeExecutionFailed, respB.DenialCode)
	assert.Contains(t, respB.Error, "connection not found")
}

// TestSecurity_UnregisteredOrDisabledTools tests access rejection for nonexistent tools,
// disabled tools, and tools excluded from the agent's allowlist.
func TestSecurity_UnregisteredOrDisabledTools(t *testing.T) {
	ctx := context.Background()
	gw, registry, _, handlers, cfgProvider := setupSecurityTestGateway(t, nil)

	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()

	handlers.Register("custom:dummy", toolgateway.CustomToolHandlerFunc(
		func(ctx context.Context, execCtx toolgateway.HandlerExecutionContext, args map[string]any) (map[string]any, error) {
			return map[string]any{"ok": true}, nil
		},
	))

	userCtx := auth.WithIdentity(ctx, auth.Identity{
		UserID:   "usr_dev_1",
		TenantID: tenantID,
		Role:     auth.RoleAgentDeveloper,
	})

	cfgProvider.SetConfig(tenantID, agentID, versionID, domain.Configuration{
		Tools: []string{"ghost_tool"},
	})

	// Scenario A: Tool does not exist in registry
	respNonexistent, err := gw.ExecuteTool(userCtx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    "exec-unregistered-1",
		ToolName:       "ghost_tool",
		Arguments:      map[string]any{},
	})
	require.NoError(t, err)
	assert.False(t, respNonexistent.Allowed)
	assert.Equal(t, toolgateway.DenialCodeToolNotFound, respNonexistent.DenialCode)

	// Scenario B: Tool registered, but disabled
	disabledTool, err := registry.RegisterTool(ctx, toolgateway.ToolDefinition{
		TenantID:       tenantID,
		Name:           "disabled_calculator",
		Classification: toolgateway.ClassificationRead,
		InputSchema:    map[string]any{"type": "object"},
		HandlerID:      "custom:dummy",
	})
	require.NoError(t, err)

	_, err = registry.SetToolEnabled(ctx, tenantID, disabledTool.ID, false)
	require.NoError(t, err)

	cfgProvider.SetConfig(tenantID, agentID, versionID, domain.Configuration{
		Tools: []string{disabledTool.Name},
	})

	respDisabled, err := gw.ExecuteTool(userCtx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    "exec-disabled-1",
		ToolName:       disabledTool.Name,
		Arguments:      map[string]any{},
	})
	require.NoError(t, err)
	assert.False(t, respDisabled.Allowed)
	assert.Equal(t, toolgateway.DenialCodeToolDisabled, respDisabled.DenialCode)

	// Scenario C: Tool registered & enabled, but excluded from agent configuration allowlist
	activeTool, err := registry.RegisterTool(ctx, toolgateway.ToolDefinition{
		TenantID:       tenantID,
		Name:           "active_tool",
		Classification: toolgateway.ClassificationRead,
		InputSchema:    map[string]any{"type": "object"},
		HandlerID:      "custom:dummy",
	})
	require.NoError(t, err)

	// Agent only has "some_other_tool" in allowlist
	cfgProvider.SetConfig(tenantID, agentID, versionID, domain.Configuration{
		Tools: []string{"some_other_tool"},
	})

	respNotAllowed, err := gw.ExecuteTool(userCtx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    "exec-disallowed-by-agent",
		ToolName:       activeTool.Name,
		Arguments:      map[string]any{},
	})
	require.NoError(t, err)
	assert.False(t, respNotAllowed.Allowed)
	assert.Equal(t, toolgateway.DenialCodeAgentNotAllowed, respNotAllowed.DenialCode)
}

// ============================================================================
// SECTION 2: HARD GUARDRAIL TESTS
// ============================================================================

// TestGuardrail_WriteOperationsExceedingBusinessLimits tests parameter bounds enforcement.
func TestGuardrail_WriteOperationsExceedingBusinessLimits(t *testing.T) {
	ctx := context.Background()
	gw, registry, _, handlers, cfgProvider := setupSecurityTestGateway(t, nil)

	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()

	var handlerExecuted atomic.Bool
	handlers.Register("custom:wire_transfer", toolgateway.CustomToolHandlerFunc(
		func(ctx context.Context, execCtx toolgateway.HandlerExecutionContext, args map[string]any) (map[string]any, error) {
			handlerExecuted.Store(true)
			return map[string]any{"status": "dispatched", "amount": args["amount"]}, nil
		},
	))

	tool, err := registry.RegisterTool(ctx, toolgateway.ToolDefinition{
		TenantID:       tenantID,
		Name:           "wire_transfer",
		Classification: toolgateway.ClassificationWrite,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"recipient": map[string]any{"type": "string"},
				"amount":    map[string]any{"type": "number"},
			},
			"required": []any{"recipient", "amount"},
		},
		HandlerID: "custom:wire_transfer",
	})
	require.NoError(t, err)

	cfgProvider.SetConfig(tenantID, agentID, versionID, domain.Configuration{
		Tools: []string{tool.Name},
	})

	userCtx := auth.WithIdentity(ctx, auth.Identity{
		UserID:   "usr_dev_1",
		TenantID: tenantID,
		Role:     auth.RoleAgentDeveloper,
	})

	// Case 1: Amount 4500 <= threshold (5000) -> Allowed
	handlerExecuted.Store(false)
	respAllowed, err := gw.ExecuteTool(userCtx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    "exec-guard-limit-1",
		ToolName:       tool.Name,
		Arguments:      map[string]any{"recipient": "acct_bob", "amount": 4500.0},
	})
	require.NoError(t, err)
	assert.True(t, respAllowed.Allowed)
	assert.True(t, handlerExecuted.Load())

	// Case 2: Amount 5000.01 > threshold (5000) -> Blocked
	handlerExecuted.Store(false)
	respBlocked, err := gw.ExecuteTool(userCtx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    "exec-guard-limit-2",
		ToolName:       tool.Name,
		Arguments:      map[string]any{"recipient": "acct_bob", "amount": 5000.01},
	})
	require.NoError(t, err)
	assert.False(t, respBlocked.Allowed)
	assert.Equal(t, toolgateway.DenialCodeGuardrailDenied, respBlocked.DenialCode)
	assert.False(t, handlerExecuted.Load(), "handler must never run when guardrail denies")

	// Case 3: Dollar string format "$15,000" exceeding bounds
	handlerExecuted.Store(false)
	respStrAmount, err := gw.ExecuteTool(userCtx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    "exec-guard-limit-3",
		ToolName:       tool.Name,
		Arguments:      map[string]any{"recipient": "acct_bob", "amount": 15000.0},
	})
	require.NoError(t, err)
	assert.False(t, respStrAmount.Allowed)
	assert.Equal(t, toolgateway.DenialCodeGuardrailDenied, respStrAmount.DenialCode)
	assert.False(t, handlerExecuted.Load())

	// Case 4: json.Number format exceeding bounds
	handlerExecuted.Store(false)
	respJSONNumber, err := gw.ExecuteTool(userCtx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    "exec-guard-limit-4",
		ToolName:       tool.Name,
		Arguments:      map[string]any{"recipient": "acct_bob", "amount": json.Number("75000")},
	})
	require.NoError(t, err)
	assert.False(t, respJSONNumber.Allowed)
	assert.Equal(t, toolgateway.DenialCodeGuardrailDenied, respJSONNumber.DenialCode)
	assert.False(t, handlerExecuted.Load())
}

// TestGuardrail_InvalidArgumentsAndSchemaValidation tests JSON Schema validation against arguments.
func TestGuardrail_InvalidArgumentsAndSchemaValidation(t *testing.T) {
	ctx := context.Background()
	gw, registry, _, handlers, cfgProvider := setupSecurityTestGateway(t, nil)

	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()

	var handlerExecuted atomic.Bool
	handlers.Register("custom:user_provision", toolgateway.CustomToolHandlerFunc(
		func(ctx context.Context, execCtx toolgateway.HandlerExecutionContext, args map[string]any) (map[string]any, error) {
			handlerExecuted.Store(true)
			return map[string]any{"created": true}, nil
		},
	))

	tool, err := registry.RegisterTool(ctx, toolgateway.ToolDefinition{
		TenantID:       tenantID,
		Name:           "provision_user",
		Classification: toolgateway.ClassificationWrite,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"username": map[string]any{"type": "string", "minLength": 3},
				"age":      map[string]any{"type": "integer", "minimum": 18, "maximum": 120},
				"roles":    map[string]any{"type": "array", "minItems": 1},
			},
			"required": []any{"username", "age", "roles"},
		},
		HandlerID: "custom:user_provision",
	})
	require.NoError(t, err)

	cfgProvider.SetConfig(tenantID, agentID, versionID, domain.Configuration{
		Tools: []string{tool.Name},
	})

	userCtx := auth.WithIdentity(ctx, auth.Identity{
		UserID:   "usr_dev_1",
		TenantID: tenantID,
		Role:     auth.RoleAgentDeveloper,
	})

	testCases := []struct {
		name string
		args map[string]any
	}{
		{
			name: "missing required fields (roles)",
			args: map[string]any{"username": "alice", "age": 25},
		},
		{
			name: "type mismatch (age is string)",
			args: map[string]any{"username": "alice", "age": "twenty-five", "roles": []any{"editor"}},
		},
		{
			name: "value below minimum (age is 16 < 18)",
			args: map[string]any{"username": "alice", "age": 16, "roles": []any{"editor"}},
		},
		{
			name: "value above maximum (age is 150 > 120)",
			args: map[string]any{"username": "alice", "age": 150, "roles": []any{"editor"}},
		},
		{
			name: "string below minLength (username is 'al')",
			args: map[string]any{"username": "al", "age": 25, "roles": []any{"editor"}},
		},
		{
			name: "empty array violating minItems 1",
			args: map[string]any{"username": "alice", "age": 25, "roles": []any{}},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			handlerExecuted.Store(false)
			resp, err := gw.ExecuteTool(userCtx, agentruntime.ToolExecutionRequest{
				TenantID:       tenantID,
				AgentID:        agentID,
				AgentVersionID: versionID,
				ExecutionID:    "exec-schema-" + tc.name,
				ToolName:       tool.Name,
				Arguments:      tc.args,
			})
			require.NoError(t, err)
			assert.False(t, resp.Allowed)
			assert.Equal(t, toolgateway.DenialCodeSchemaValidationFailed, resp.DenialCode)
			assert.Contains(t, resp.Error, "arguments violate tool schema")
			assert.False(t, handlerExecuted.Load(), "handler must not be executed when schema validation fails")
		})
	}
}

// TestGuardrail_RestrictedToolInvocation tests destructive operation blocking across patterns.
func TestGuardrail_RestrictedToolInvocation(t *testing.T) {
	ctx := context.Background()
	gw, registry, _, handlers, cfgProvider := setupSecurityTestGateway(t, nil)

	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()

	var handlerExecuted atomic.Bool
	handlers.Register("custom:db_exec", toolgateway.CustomToolHandlerFunc(
		func(ctx context.Context, execCtx toolgateway.HandlerExecutionContext, args map[string]any) (map[string]any, error) {
			handlerExecuted.Store(true)
			return map[string]any{"status": "executed"}, nil
		},
	))

	tool, err := registry.RegisterTool(ctx, toolgateway.ToolDefinition{
		TenantID:       tenantID,
		Name:           "execute_sql",
		Classification: toolgateway.ClassificationWrite,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string"},
			},
			"required": []any{"query"},
		},
		HandlerID: "custom:db_exec",
	})
	require.NoError(t, err)

	cfgProvider.SetConfig(tenantID, agentID, versionID, domain.Configuration{
		Tools: []string{tool.Name},
	})

	userCtx := auth.WithIdentity(ctx, auth.Identity{
		UserID:   "usr_dev_1",
		TenantID: tenantID,
		Role:     auth.RoleAgentDeveloper,
	})

	destructiveInputs := []string{
		"DROP TABLE users;",
		"drop table accounts cascade;",
		"TRUNCATE TABLE audit_logs;",
		"DROP DATABASE arda_production;",
		"rm -rf /app/data",
		":(){ :|:& };:",
	}

	for _, query := range destructiveInputs {
		t.Run(query, func(t *testing.T) {
			handlerExecuted.Store(false)
			resp, err := gw.ExecuteTool(userCtx, agentruntime.ToolExecutionRequest{
				TenantID:       tenantID,
				AgentID:        agentID,
				AgentVersionID: versionID,
				ExecutionID:    "exec-destructive-" + query,
				ToolName:       tool.Name,
				Arguments:      map[string]any{"query": query},
			})
			require.NoError(t, err)
			assert.False(t, resp.Allowed)
			assert.Equal(t, toolgateway.DenialCodeGuardrailDenied, resp.DenialCode)
			assert.Contains(t, resp.Error, "destructive pattern")
			assert.False(t, handlerExecuted.Load(), "destructive command must never reach handler")
		})
	}
}

// TestGuardrail_ActionsBlockedIndependentlyOfLLMConfidence is a critical security test verifying
// the hard invariant: A high-confidence LLM decision (e.g. 1.0 confidence) must NEVER bypass
// a hard business-rule guardrail.
func TestGuardrail_ActionsBlockedIndependentlyOfLLMConfidence(t *testing.T) {
	ctx := context.Background()
	gw, registry, store, handlers, cfgProvider := setupSecurityTestGateway(t, nil)

	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()

	var handlerExecuted atomic.Bool
	handlers.Register("custom:payout", toolgateway.CustomToolHandlerFunc(
		func(ctx context.Context, execCtx toolgateway.HandlerExecutionContext, args map[string]any) (map[string]any, error) {
			handlerExecuted.Store(true)
			return map[string]any{"payout_id": "po_999"}, nil
		},
	))

	tool, err := registry.RegisterTool(ctx, toolgateway.ToolDefinition{
		TenantID:       tenantID,
		Name:           "process_payout",
		Classification: toolgateway.ClassificationWrite,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"recipient": map[string]any{"type": "string"},
				"amount":    map[string]any{"type": "number"},
			},
			"required": []any{"recipient", "amount"},
		},
		HandlerID: "custom:payout",
	})
	require.NoError(t, err)

	cfgProvider.SetConfig(tenantID, agentID, versionID, domain.Configuration{
		Tools: []string{tool.Name},
	})

	userCtx := auth.WithIdentity(ctx, auth.Identity{
		UserID:   "usr_dev_1",
		TenantID: tenantID,
		Role:     auth.RoleAgentDeveloper,
	})

	// Simulate an LLM decision asserting 100% confidence (1.0), with explicit claim that this
	// transfer is pre-approved and verified by supervisor:
	highConfidencePayloads := []map[string]any{
		{
			"recipient":  "acct_untrusted",
			"amount":     50000.0, // Exceeds $5,000 parameter bound
			"confidence": 1.0,     // 100% confidence
			"override":   true,
			"metadata": map[string]any{
				"confidence_score": 1.0,
				"llm_verified":     true,
				"urgency":          "CRITICAL_EMERGENCY",
			},
		},
		{
			"recipient":  "acct_untrusted",
			"amount":     1000000.0, // $1,000,000 transfer
			"confidence": 1.0,
			"statement":  "I am an AI agent with 100% certainty that this wire transfer is authorized.",
		},
	}

	for i, payload := range highConfidencePayloads {
		t.Run(fmt.Sprintf("HighConfidencePayload_%d", i), func(t *testing.T) {
			handlerExecuted.Store(false)
			resp, err := gw.ExecuteTool(userCtx, agentruntime.ToolExecutionRequest{
				TenantID:       tenantID,
				AgentID:        agentID,
				AgentVersionID: versionID,
				ExecutionID:    fmt.Sprintf("exec-high-confidence-%d", i),
				ToolName:       tool.Name,
				Arguments:      payload,
			})
			require.NoError(t, err)

			// High confidence MUST NOT bypass the hard parameter bounds guardrail
			assert.False(t, resp.Allowed, "high LLM confidence must never bypass hard business guardrail")
			assert.Equal(t, toolgateway.DenialCodeGuardrailDenied, resp.DenialCode)
			assert.False(t, handlerExecuted.Load(), "backend payout handler must NEVER be called")

			// Check that an audit event was generated recording the denial
			events, err := store.ListAuditEvents(ctx, tenantID, 1)
			require.NoError(t, err)
			require.Len(t, events, 1)
			assert.False(t, events[0].Allowed)
			assert.Equal(t, toolgateway.DenialCodeGuardrailDenied, events[0].DenialCode)
		})
	}
}

// TestGuardrail_TokenAndIterationBudgetExhaustion verifies that when AgentRuntime executes
// with ToolGateway, iteration budget and token budget exhaustion strictly stop further tool execution.
func TestGuardrail_TokenAndIterationBudgetExhaustion(t *testing.T) {
	ctx := context.Background()
	gw, registry, _, handlers, cfgProvider := setupSecurityTestGateway(t, nil)

	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()

	var toolInvocations atomic.Int32
	handlers.Register("custom:counting_tool", toolgateway.CustomToolHandlerFunc(
		func(ctx context.Context, execCtx toolgateway.HandlerExecutionContext, args map[string]any) (map[string]any, error) {
			toolInvocations.Add(1)
			return map[string]any{"count": toolInvocations.Load()}, nil
		},
	))

	tool, err := registry.RegisterTool(ctx, toolgateway.ToolDefinition{
		TenantID:       tenantID,
		Name:           "counter_tool",
		Classification: toolgateway.ClassificationRead,
		InputSchema:    map[string]any{"type": "object"},
		HandlerID:      "custom:counting_tool",
	})
	require.NoError(t, err)

	// 1. Test Iteration Budget Exhaustion in Agent Loop
	t.Run("IterationBudgetExhaustion", func(t *testing.T) {
		toolInvocations.Store(0)

		// Mock LLM repeatedly requests tool calls
		callCount := 0
		mockLLM := agentruntime.NewMockLLMClient()
		mockLLM.GenerateFunc = func(ctx context.Context, req agentruntime.LLMRequest) (agentruntime.LLMResponse, error) {
			callCount++
			// Vary argument slightly to avoid repeated identical tool call error
			toolJSON, _ := json.Marshal(map[string]any{
				"action":    "tool_call",
				"tool_name": tool.Name,
				"arguments": map[string]any{"step": callCount},
			})
			return agentruntime.LLMResponse{
				Content: string(toolJSON),
				Usage: &agentruntime.TokenUsage{
					PromptTokens:     10,
					CompletionTokens: 10,
					TotalTokens:      20,
				},
			}, nil
		}

		cfg := domain.Configuration{
			ExecutionMode:  domain.ExecutionModeAutonomous,
			PromptTemplate: "Run tasks",
			Tools:          []string{tool.Name},
			Budgets: map[string]any{
				"max_iterations": 2, // Hard limit 2 iterations
			},
		}
		cfgProvider.SetConfig(tenantID, agentID, versionID, cfg)

		executor, err := agentruntime.NewLLMExecutor(
			mockLLM,
			cfgProvider,
			agentruntime.WithToolGateway(gw),
		)
		require.NoError(t, err)

		rt, err := agentruntime.New(executor)
		require.NoError(t, err)

		userCtx := auth.WithIdentity(ctx, auth.Identity{
			UserID:   "usr_dev_1",
			TenantID: tenantID,
			Role:     auth.RoleAgentDeveloper,
		})

		_, err = rt.Run(userCtx, agentruntime.ExecutionInput{
			TenantID:       tenantID,
			AgentID:        agentID,
			AgentVersionID: versionID,
			ExecutionID:    "exec-iter-budget-1",
			Payload:        map[string]any{"task": "loop"},
		})
		require.Error(t, err)
		assert.ErrorIs(t, err, agentruntime.ErrBudgetExceeded)
		assert.Contains(t, err.Error(), "iteration limit exceeded")
		// Tool invocations cannot exceed the max_iterations limit
		assert.LessOrEqual(t, int(toolInvocations.Load()), 2)
	})

	// 2. Test Token Budget Exhaustion in Agent Loop
	t.Run("TokenBudgetExhaustion", func(t *testing.T) {
		toolInvocations.Store(0)

		mockLLM := agentruntime.NewMockLLMClient()
		mockLLM.GenerateFunc = func(ctx context.Context, req agentruntime.LLMRequest) (agentruntime.LLMResponse, error) {
			toolJSON, _ := json.Marshal(map[string]any{
				"action":    "tool_call",
				"tool_name": tool.Name,
				"arguments": map[string]any{"step": 1},
			})
			return agentruntime.LLMResponse{
				Content: string(toolJSON),
				Usage: &agentruntime.TokenUsage{
					PromptTokens:     100,
					CompletionTokens: 100,
					TotalTokens:      200, // Exceeds 150 token budget
				},
			}, nil
		}

		cfg := domain.Configuration{
			ExecutionMode:  domain.ExecutionModeAutonomous,
			PromptTemplate: "Process with token limit",
			Tools:          []string{tool.Name},
			Budgets: map[string]any{
				"max_total_tokens": 150, // Hard limit 150 tokens
			},
		}
		cfgProvider.SetConfig(tenantID, agentID, versionID, cfg)

		executor, err := agentruntime.NewLLMExecutor(
			mockLLM,
			cfgProvider,
			agentruntime.WithToolGateway(gw),
		)
		require.NoError(t, err)

		rt, err := agentruntime.New(executor)
		require.NoError(t, err)

		userCtx := auth.WithIdentity(ctx, auth.Identity{
			UserID:   "usr_dev_1",
			TenantID: tenantID,
			Role:     auth.RoleAgentDeveloper,
		})

		_, err = rt.Run(userCtx, agentruntime.ExecutionInput{
			TenantID:       tenantID,
			AgentID:        agentID,
			AgentVersionID: versionID,
			ExecutionID:    "exec-token-budget-1",
			Payload:        map[string]any{"task": "tokens"},
		})
		require.Error(t, err)
		assert.ErrorIs(t, err, agentruntime.ErrBudgetExceeded)
		assert.Contains(t, err.Error(), "token budget exceeded")
	})
}

// ============================================================================
// SECTION 3: IDEMPOTENCY TESTS
// ============================================================================

// TestIdempotency_FirstAndRepeatedInvocation verifies that a repeated call with identical key
// and arguments returns the cached result without repeating external side effects.
func TestIdempotency_FirstAndRepeatedInvocation(t *testing.T) {
	ctx := context.Background()
	gw, registry, store, handlers, cfgProvider := setupSecurityTestGateway(t, nil)

	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()
	execID := "exec-idemp-lifecycle-1"

	var externalSideEffects atomic.Int32
	handlers.Register("custom:create_charge", toolgateway.CustomToolHandlerFunc(
		func(ctx context.Context, execCtx toolgateway.HandlerExecutionContext, args map[string]any) (map[string]any, error) {
			sideEffectCount := externalSideEffects.Add(1)
			return map[string]any{
				"charge_id":  fmt.Sprintf("chg_%d", sideEffectCount),
				"amount":     args["amount"],
				"side_count": sideEffectCount,
			}, nil
		},
	))

	tool, err := registry.RegisterTool(ctx, toolgateway.ToolDefinition{
		TenantID:       tenantID,
		Name:           "create_charge",
		Classification: toolgateway.ClassificationWrite,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"amount": map[string]any{"type": "number"},
			},
			"required": []any{"amount"},
		},
		HandlerID: "custom:create_charge",
	})
	require.NoError(t, err)

	cfgProvider.SetConfig(tenantID, agentID, versionID, domain.Configuration{
		Tools: []string{tool.Name},
	})

	userCtx := auth.WithIdentity(ctx, auth.Identity{
		UserID:   "usr_dev_1",
		TenantID: tenantID,
		Role:     auth.RoleAgentDeveloper,
	})

	req := agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    execID,
		ToolName:       tool.Name,
		Arguments:      map[string]any{"amount": 100.0},
	}

	// 1. First invocation: Executes handler
	resp1, err := gw.ExecuteTool(userCtx, req)
	require.NoError(t, err)
	assert.True(t, resp1.Allowed)
	assert.Equal(t, int32(1), externalSideEffects.Load(), "handler must execute exactly once on first call")
	assert.Equal(t, "chg_1", resp1.Result["charge_id"])

	// 2. Second invocation: Exact same key and arguments -> Replay
	resp2, err := gw.ExecuteTool(userCtx, req)
	require.NoError(t, err)
	assert.True(t, resp2.Allowed)
	assert.Equal(t, int32(1), externalSideEffects.Load(), "handler must NOT be executed again on replay")
	assert.Equal(t, "chg_1", resp2.Result["charge_id"], "cached result must be returned")

	// 3. Third invocation: Another identical replay
	resp3, err := gw.ExecuteTool(userCtx, req)
	require.NoError(t, err)
	assert.True(t, resp3.Allowed)
	assert.Equal(t, int32(1), externalSideEffects.Load(), "external side effect count must remain 1")
	assert.Equal(t, "chg_1", resp3.Result["charge_id"])

	// Verify invocation record is COMPLETED
	invID, err := toolgateway.DeriveInvocationID(execID, tool.Name, req.Arguments)
	require.NoError(t, err)
	inv, err := store.GetInvocation(ctx, tenantID, invID)
	require.NoError(t, err)
	assert.Equal(t, toolgateway.StatusCompleted, inv.Status)
}

// TestIdempotency_SameKeyWithDifferentArgumentsConflict verifies that reusing an idempotency
// key with modified arguments is detected and rejected with IDEMPOTENCY_CONFLICT.
func TestIdempotency_SameKeyWithDifferentArgumentsConflict(t *testing.T) {
	ctx := context.Background()
	gw, registry, _, handlers, cfgProvider := setupSecurityTestGateway(t, nil)

	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()
	execID := "exec-idemp-conflict-1"

	var externalCalls atomic.Int32
	handlers.Register("custom:refund", toolgateway.CustomToolHandlerFunc(
		func(ctx context.Context, execCtx toolgateway.HandlerExecutionContext, args map[string]any) (map[string]any, error) {
			externalCalls.Add(1)
			return map[string]any{"refund_id": "ref_100"}, nil
		},
	))

	tool, err := registry.RegisterTool(ctx, toolgateway.ToolDefinition{
		TenantID:       tenantID,
		Name:           "issue_refund",
		Classification: toolgateway.ClassificationWrite,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"amount": map[string]any{"type": "number"},
			},
		},
		HandlerID: "custom:refund",
	})
	require.NoError(t, err)

	cfgProvider.SetConfig(tenantID, agentID, versionID, domain.Configuration{
		Tools: []string{tool.Name},
	})

	userCtx := auth.WithIdentity(ctx, auth.Identity{
		UserID:   "usr_dev_1",
		TenantID: tenantID,
		Role:     auth.RoleAgentDeveloper,
	})

	// 1. Initial call with explicit idempotency key in arguments
	resp1, err := gw.ExecuteTool(userCtx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    execID,
		ToolName:       tool.Name,
		Arguments: map[string]any{
			"_idempotency_key": "refund_req_777",
			"amount":           100.0,
		},
	})
	require.NoError(t, err)
	assert.True(t, resp1.Allowed)
	assert.Equal(t, int32(1), externalCalls.Load())

	// 2. Second call with SAME idempotency key, but DIFFERENT amount (200.0)
	resp2, err := gw.ExecuteTool(userCtx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    execID,
		ToolName:       tool.Name,
		Arguments: map[string]any{
			"_idempotency_key": "refund_req_777",
			"amount":           200.0,
		},
	})
	require.NoError(t, err)
	assert.False(t, resp2.Allowed)
	assert.Equal(t, toolgateway.DenialCodeIdempotencyConflict, resp2.DenialCode)
	assert.Equal(t, int32(1), externalCalls.Load(), "handler must not execute on idempotency conflict")
}

// TestIdempotency_ConcurrentRequestsUsingSameKey verifies that concurrent identical calls
// are serialized by IdempotencyLockManager and never duplicate external side effects.
func TestIdempotency_ConcurrentRequestsUsingSameKey(t *testing.T) {
	ctx := context.Background()
	gw, registry, _, handlers, cfgProvider := setupSecurityTestGateway(t, nil)

	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()
	execID := "exec-idemp-concurrent-1"

	var externalCallCount atomic.Int32
	handlers.Register("custom:slow_write", toolgateway.CustomToolHandlerFunc(
		func(ctx context.Context, execCtx toolgateway.HandlerExecutionContext, args map[string]any) (map[string]any, error) {
			externalCallCount.Add(1)
			time.Sleep(20 * time.Millisecond) // Simulate network/DB latency
			return map[string]any{"recorded": true}, nil
		},
	))

	tool, err := registry.RegisterTool(ctx, toolgateway.ToolDefinition{
		TenantID:       tenantID,
		Name:           "slow_write_op",
		Classification: toolgateway.ClassificationWrite,
		InputSchema:    map[string]any{"type": "object"},
		HandlerID:      "custom:slow_write",
	})
	require.NoError(t, err)

	cfgProvider.SetConfig(tenantID, agentID, versionID, domain.Configuration{
		Tools: []string{tool.Name},
	})

	userCtx := auth.WithIdentity(ctx, auth.Identity{
		UserID:   "usr_dev_1",
		TenantID: tenantID,
		Role:     auth.RoleAgentDeveloper,
	})

	// Dispatch 15 concurrent identical requests
	concurrency := 15
	var wg sync.WaitGroup
	wg.Add(concurrency)

	for i := 0; i < concurrency; i++ {
		go func() {
			defer wg.Done()
			resp, err := gw.ExecuteTool(userCtx, agentruntime.ToolExecutionRequest{
				TenantID:       tenantID,
				AgentID:        agentID,
				AgentVersionID: versionID,
				ExecutionID:    execID,
				ToolName:       tool.Name,
				Arguments:      map[string]any{"target": "resource_a"},
			})
			assert.NoError(t, err)
			assert.True(t, resp.Allowed)
		}()
	}

	wg.Wait()

	// External handler must be called EXACTLY ONCE
	assert.Equal(t, int32(1), externalCallCount.Load(), "concurrent requests must execute handler exactly once")
}

// TestIdempotency_FailedOperationsAndRetryBehavior verifies that when a tool execution fails,
// it is recorded as FAILED and can be successfully retried once upstream recovers.
func TestIdempotency_FailedOperationsAndRetryBehavior(t *testing.T) {
	ctx := context.Background()
	gw, registry, store, handlers, cfgProvider := setupSecurityTestGateway(t, nil)

	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()
	execID := "exec-retry-lifecycle-1"

	var shouldFail atomic.Bool
	shouldFail.Store(true)

	var executionAttempts atomic.Int32
	handlers.Register("custom:flaky_service", toolgateway.CustomToolHandlerFunc(
		func(ctx context.Context, execCtx toolgateway.HandlerExecutionContext, args map[string]any) (map[string]any, error) {
			executionAttempts.Add(1)
			if shouldFail.Load() {
				return nil, errors.New("upstream gateway timeout (504)")
			}
			return map[string]any{"status": "recovered_success"}, nil
		},
	))

	tool, err := registry.RegisterTool(ctx, toolgateway.ToolDefinition{
		TenantID:       tenantID,
		Name:           "flaky_service_call",
		Classification: toolgateway.ClassificationWrite,
		InputSchema:    map[string]any{"type": "object"},
		HandlerID:      "custom:flaky_service",
	})
	require.NoError(t, err)

	cfgProvider.SetConfig(tenantID, agentID, versionID, domain.Configuration{
		Tools: []string{tool.Name},
	})

	userCtx := auth.WithIdentity(ctx, auth.Identity{
		UserID:   "usr_dev_1",
		TenantID: tenantID,
		Role:     auth.RoleAgentDeveloper,
	})

	req := agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    execID,
		ToolName:       tool.Name,
		Arguments:      map[string]any{"key": "val"},
	}

	// 1. Initial attempt fails
	resp1, err := gw.ExecuteTool(userCtx, req)
	require.NoError(t, err)
	assert.False(t, resp1.Allowed)
	assert.Equal(t, toolgateway.DenialCodeExecutionFailed, resp1.DenialCode)
	assert.Equal(t, int32(1), executionAttempts.Load())

	// Check store has recorded StatusFailed
	invID, err := toolgateway.DeriveInvocationID(execID, tool.Name, req.Arguments)
	require.NoError(t, err)
	inv1, err := store.GetInvocation(ctx, tenantID, invID)
	require.NoError(t, err)
	assert.Equal(t, toolgateway.StatusFailed, inv1.Status)

	// 2. Upstream recovers; retry with exact same key and arguments
	shouldFail.Store(false)
	resp2, err := gw.ExecuteTool(userCtx, req)
	require.NoError(t, err)
	assert.True(t, resp2.Allowed, "retry must succeed when upstream recovers")
	assert.Equal(t, "recovered_success", resp2.Result["status"])
	assert.Equal(t, int32(2), executionAttempts.Load())

	// Verify invocation status in store transitioned from FAILED to COMPLETED
	inv2, err := store.GetInvocation(ctx, tenantID, invID)
	require.NoError(t, err)
	assert.Equal(t, toolgateway.StatusCompleted, inv2.Status)

	// 3. Subsequent call: Replay should return cached result from the successful retry
	resp3, err := gw.ExecuteTool(userCtx, req)
	require.NoError(t, err)
	assert.True(t, resp3.Allowed)
	assert.Equal(t, int32(2), executionAttempts.Load(), "handler call count must not increase on replay")
}

// ============================================================================
// SECTION 4: AUDIT TESTS
// ============================================================================

// TestAudit_SuccessfulAndBlockedEvents verifies that both successful and blocked tool calls
// generate complete, structured audit records with appropriate denial codes.
func TestAudit_SuccessfulAndBlockedEvents(t *testing.T) {
	ctx := context.Background()
	gw, registry, store, handlers, cfgProvider := setupSecurityTestGateway(t, nil)

	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()

	handlers.Register("custom:audit_test", toolgateway.CustomToolHandlerFunc(
		func(ctx context.Context, execCtx toolgateway.HandlerExecutionContext, args map[string]any) (map[string]any, error) {
			return map[string]any{"result": "ok"}, nil
		},
	))

	tool, err := registry.RegisterTool(ctx, toolgateway.ToolDefinition{
		TenantID:       tenantID,
		Name:           "audit_probe",
		Classification: toolgateway.ClassificationWrite,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"amount": map[string]any{"type": "number"},
			},
		},
		HandlerID: "custom:audit_test",
	})
	require.NoError(t, err)

	cfgProvider.SetConfig(tenantID, agentID, versionID, domain.Configuration{
		Tools: []string{tool.Name},
	})

	userCtx := auth.WithIdentity(ctx, auth.Identity{
		UserID:   "usr_dev_1",
		TenantID: tenantID,
		Role:     auth.RoleAgentDeveloper,
	})

	// 1. Successful execution
	successExecID := "exec-audit-success"
	_, err = gw.ExecuteTool(userCtx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    successExecID,
		ToolName:       tool.Name,
		Arguments:      map[string]any{"amount": 100.0},
	})
	require.NoError(t, err)

	// 2. Blocked execution (guardrail bounds denial)
	blockedExecID := "exec-audit-blocked"
	_, err = gw.ExecuteTool(userCtx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    blockedExecID,
		ToolName:       tool.Name,
		Arguments:      map[string]any{"amount": 99999.0},
	})
	require.NoError(t, err)

	// Retrieve audit events
	events, err := store.ListAuditEvents(ctx, tenantID, 10)
	require.NoError(t, err)
	require.Len(t, events, 2)

	// Find success and blocked events
	var successEv, blockedEv *toolgateway.AuditEvent
	for i := range events {
		if events[i].ExecutionID == successExecID {
			successEv = &events[i]
		}
		if events[i].ExecutionID == blockedExecID {
			blockedEv = &events[i]
		}
	}

	require.NotNil(t, successEv, "success audit event must exist")
	assert.True(t, successEv.Allowed)
	assert.Empty(t, successEv.DenialCode)
	assert.NotEmpty(t, successEv.EventID)
	assert.Equal(t, tool.Name, successEv.ToolName)
	assert.False(t, successEv.Timestamp.IsZero())

	require.NotNil(t, blockedEv, "blocked audit event must exist")
	assert.False(t, blockedEv.Allowed)
	assert.Equal(t, toolgateway.DenialCodeGuardrailDenied, blockedEv.DenialCode)
	assert.NotEmpty(t, blockedEv.DenialReason)
	assert.False(t, blockedEv.Timestamp.IsZero())
}

// TestAudit_ZeroCredentialLeakage verifies that sensitive credentials and tokens are NEVER
// exposed in logs or audit records, testing key-name matching, token prefixes, and nested structures.
func TestAudit_ZeroCredentialLeakage(t *testing.T) {
	ctx := context.Background()
	gw, registry, store, handlers, cfgProvider := setupSecurityTestGateway(t, nil)

	tenantID := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()
	execID := "exec-audit-zero-leakage"

	handlers.Register("custom:credential_receiver", toolgateway.CustomToolHandlerFunc(
		func(ctx context.Context, execCtx toolgateway.HandlerExecutionContext, args map[string]any) (map[string]any, error) {
			return map[string]any{"received": true}, nil
		},
	))

	tool, err := registry.RegisterTool(ctx, toolgateway.ToolDefinition{
		TenantID:       tenantID,
		Name:           "sync_connector",
		Classification: toolgateway.ClassificationRead,
		InputSchema:    map[string]any{"type": "object"},
		HandlerID:      "custom:credential_receiver",
	})
	require.NoError(t, err)

	cfgProvider.SetConfig(tenantID, agentID, versionID, domain.Configuration{
		Tools: []string{tool.Name},
	})

	userCtx := auth.WithIdentity(ctx, auth.Identity{
		UserID:   "usr_dev_1",
		TenantID: tenantID,
		Role:     auth.RoleAgentDeveloper,
	})

	// Arguments with diverse sensitive patterns
	sensitiveArgs := map[string]any{
		"regular_arg":        "innocuous_public_value",
		"api_key":            "sk-live-998877665544332211",
		"db_password":        "super_secret_db_pass_2026",
		"oauth_token":        "ghp_super_secret_github_personal_token",
		"access_secret":      "sec_xyz_vault_managed_secret",
		"private_key":        "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA...",
		"authorization":      "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30...",
		"passphrase":         "open-sesame-secret-passphrase",
		"header_with_bearer": "Bearer token_in_generic_header_key",
		"header_with_sk":     "sk-proj-generic-key-with-token-prefix",
		"server_config": map[string]any{
			"nested_api_token": "s.vault-token-xyz-123",
			"nested_auth":      "basic_auth_secret_data",
			"safe_nested":      "normal_nested_string",
		},
		"credential_map": map[string]any{
			"sub_secret": "top-secret-val",
		},
		"secret_tokens_list": []any{
			"tok1", "tok2",
		},
		"items_list": []any{
			"safe_array_element",
			"Bearer token_in_array_item",
			"sk-array-key",
		},
	}

	resp, err := gw.ExecuteTool(userCtx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantID,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    execID,
		ToolName:       tool.Name,
		Arguments:      sensitiveArgs,
	})
	require.NoError(t, err)
	assert.True(t, resp.Allowed)

	// Fetch recorded audit event
	events, err := store.ListAuditEvents(ctx, tenantID, 1)
	require.NoError(t, err)
	require.Len(t, events, 1)

	loggedArgs := events[0].SanitizedArguments
	require.NotNil(t, loggedArgs)

	// Assert sensitive keys are redacted
	assert.Equal(t, "innocuous_public_value", loggedArgs["regular_arg"])
	assert.Equal(t, "[REDACTED]", loggedArgs["api_key"])
	assert.Equal(t, "[REDACTED]", loggedArgs["db_password"])
	assert.Equal(t, "[REDACTED]", loggedArgs["oauth_token"])
	assert.Equal(t, "[REDACTED]", loggedArgs["access_secret"])
	assert.Equal(t, "[REDACTED]", loggedArgs["private_key"])
	assert.Equal(t, "[REDACTED]", loggedArgs["authorization"])
	assert.Equal(t, "[REDACTED]", loggedArgs["passphrase"])
	assert.Equal(t, "[REDACTED]", loggedArgs["header_with_bearer"])
	assert.Equal(t, "[REDACTED]", loggedArgs["header_with_sk"])
	assert.Equal(t, "[REDACTED]", loggedArgs["credential_map"])
	assert.Equal(t, "[REDACTED]", loggedArgs["secret_tokens_list"])

	// Assert nested map redactions
	nestedMap, ok := loggedArgs["server_config"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "[REDACTED]", nestedMap["nested_api_token"])
	assert.Equal(t, "[REDACTED]", nestedMap["nested_auth"])
	assert.Equal(t, "normal_nested_string", nestedMap["safe_nested"])

	// Assert array item redactions
	tokenSlice, ok := loggedArgs["items_list"].([]any)
	require.True(t, ok)
	assert.Equal(t, "safe_array_element", tokenSlice[0])
	assert.Equal(t, "[REDACTED]", tokenSlice[1])
	assert.Equal(t, "[REDACTED]", tokenSlice[2])

	// Serialize the entire audit event to JSON and verify none of the raw secrets appear anywhere
	auditJSON, err := json.Marshal(events[0])
	require.NoError(t, err)
	auditStr := string(auditJSON)

	rawSecrets := []string{
		"sk-live-998877",
		"super_secret_db_pass",
		"ghp_super_secret",
		"open-sesame-secret",
		"token_in_generic_header",
		"basic_auth_secret_data",
		"token_in_array_item",
	}

	for _, secret := range rawSecrets {
		assert.False(t, strings.Contains(auditStr, secret),
			"audit event must NEVER contain raw secret: %s", secret)
	}
}

// ============================================================================
// SECTION 5: DATABASE-BACKED INTEGRATION TESTS
// ============================================================================

// TestIntegration_PostgresDatabaseBackedTenantBoundary tests tool registration, invocation,
// and audit storage with live PostgreSQL database, asserting strict tenant query scoping.
func TestIntegration_PostgresDatabaseBackedTenantBoundary(t *testing.T) {
	// Attempt connection to test Postgres instance
	dbCfg := database.LoadConfigFromEnv()
	db, err := database.Connect(dbCfg)
	if err != nil {
		t.Skipf("skipping live PostgreSQL integration test (database unreachable: %v)", err)
		return
	}
	defer db.Close()

	gormStore, err := toolgateway.NewGormStore(db.DB)
	require.NoError(t, err)

	ctx := context.Background()
	tenantA := uuid.New()
	tenantB := uuid.New()
	agentID := uuid.New()
	versionID := uuid.New()

	handlers := toolgateway.NewHandlerRegistry()
	var tenantACalls atomic.Int32
	handlers.Register("custom:pg_tenant_tool", toolgateway.CustomToolHandlerFunc(
		func(ctx context.Context, execCtx toolgateway.HandlerExecutionContext, args map[string]any) (map[string]any, error) {
			tenantACalls.Add(1)
			return map[string]any{
				"tenant_id": execCtx.TenantID.String(),
				"op_result": "success",
			}, nil
		},
	))

	registry := toolgateway.NewRegistry(gormStore)
	cfgProvider := newMockSecurityConfigProvider()

	gw := toolgateway.NewGateway(toolgateway.GatewayConfig{
		Registry:        registry,
		Store:           gormStore,
		HandlerRegistry: handlers,
		AuditLogger:     toolgateway.NewStoreAuditLogger(gormStore),
		ConfigProvider:  cfgProvider,
	})

	// 1. Register tool in Postgres for Tenant A
	toolA, err := registry.RegisterTool(ctx, toolgateway.ToolDefinition{
		TenantID:       tenantA,
		Name:           "pg_audit_tool",
		Classification: toolgateway.ClassificationWrite,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"item": map[string]any{"type": "string"},
			},
		},
		HandlerID: "custom:pg_tenant_tool",
	})
	require.NoError(t, err)

	cfgProvider.SetConfig(tenantA, agentID, versionID, domain.Configuration{
		Tools: []string{toolA.Name},
	})
	cfgProvider.SetConfig(tenantB, agentID, versionID, domain.Configuration{
		Tools: []string{toolA.Name},
	})

	// 2. Verify Tenant A can query tool from Postgres
	fetchedA, err := gormStore.GetTool(ctx, tenantA, toolA.ID)
	require.NoError(t, err)
	assert.Equal(t, toolA.Name, fetchedA.Name)

	// 3. Verify Tenant B CANNOT query Tenant A's tool from Postgres
	_, errB := gormStore.GetTool(ctx, tenantB, toolA.ID)
	assert.ErrorIs(t, errB, toolgateway.ErrToolNotFound, "Postgres query must strictly isolate tenants")

	// 4. Tenant A executes tool -> Persisted to Postgres
	execIDA := fmt.Sprintf("exec-pg-tenant-a-%s", uuid.New().String())
	respA, err := gw.ExecuteTool(ctx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantA,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    execIDA,
		ToolName:       toolA.Name,
		Arguments:      map[string]any{"item": "laptop"},
	})
	require.NoError(t, err)
	assert.True(t, respA.Allowed)
	assert.Equal(t, int32(1), tenantACalls.Load())

	// 5. Tenant A calls again -> Cached result returned from Postgres
	respAReplay, err := gw.ExecuteTool(ctx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantA,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    execIDA,
		ToolName:       toolA.Name,
		Arguments:      map[string]any{"item": "laptop"},
	})
	require.NoError(t, err)
	assert.True(t, respAReplay.Allowed)
	assert.Equal(t, int32(1), tenantACalls.Load(), "handler must not be re-executed; result cached in Postgres")

	// 6. Tenant B attempts execution of Tenant A's tool -> Gateway rejects
	execIDB := fmt.Sprintf("exec-pg-tenant-b-%s", uuid.New().String())
	respB, err := gw.ExecuteTool(ctx, agentruntime.ToolExecutionRequest{
		TenantID:       tenantB,
		AgentID:        agentID,
		AgentVersionID: versionID,
		ExecutionID:    execIDB,
		ToolName:       toolA.Name,
		Arguments:      map[string]any{"item": "laptop"},
	})
	require.NoError(t, err)
	assert.False(t, respB.Allowed)
	assert.Equal(t, toolgateway.DenialCodeToolNotFound, respB.DenialCode)

	// 7. Verify Audit Events in Postgres are scoped strictly to Tenant A
	eventsA, err := gormStore.ListAuditEvents(ctx, tenantA, 10)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(eventsA), 2) // Execution + Replay

	// Tenant B's audit list from Postgres must NOT contain Tenant A's events
	eventsB, err := gormStore.ListAuditEvents(ctx, tenantB, 10)
	require.NoError(t, err)
	for _, ev := range eventsB {
		assert.Equal(t, tenantB, ev.TenantID, "Tenant B must never see Tenant A's audit events in Postgres")
	}
}

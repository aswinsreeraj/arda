package mcp_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/aswinsreeraj/arda/pkg/mcp"
	"github.com/aswinsreeraj/arda/pkg/toolgateway"
	"github.com/aswinsreeraj/arda/pkg/vault"
	"github.com/google/uuid"
	mark3mcp "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func buildTestMCPServer(toolName string, response string) *server.MCPServer {
	s := server.NewMCPServer("ext-test-mcp", "1.0.0", server.WithToolCapabilities(false))
	s.AddTool(
		mark3mcp.NewTool(toolName,
			mark3mcp.WithDescription("External test tool"),
			mark3mcp.WithString("query", mark3mcp.Required()),
		),
		func(ctx context.Context, req mark3mcp.CallToolRequest) (*mark3mcp.CallToolResult, error) {
			return mark3mcp.NewToolResultText(response), nil
		},
	)
	return s
}

func TestAllowLocalhostFromEnv(t *testing.T) {
	t.Run("explicit MCP_ALLOW_LOCALHOST overrides ARDA_ENV", func(t *testing.T) {
		t.Setenv("ARDA_ENV", "production")
		t.Setenv("MCP_ALLOW_LOCALHOST", "true")
		assert.True(t, mcp.AllowLocalhostFromEnv())

		t.Setenv("ARDA_ENV", "local-k3d")
		t.Setenv("MCP_ALLOW_LOCALHOST", "false")
		assert.False(t, mcp.AllowLocalhostFromEnv())

		t.Setenv("MCP_ALLOW_LOCALHOST", "1")
		assert.True(t, mcp.AllowLocalhostFromEnv())

		t.Setenv("MCP_ALLOW_LOCALHOST", "0")
		assert.False(t, mcp.AllowLocalhostFromEnv())
	})

	t.Run("defaults from ARDA_ENV when unset", func(t *testing.T) {
		t.Setenv("MCP_ALLOW_LOCALHOST", "")
		for _, env := range []string{"", "development", "local", "local-k3d"} {
			t.Setenv("ARDA_ENV", env)
			assert.True(t, mcp.AllowLocalhostFromEnv(), "expected true for ARDA_ENV=%q", env)
		}
		for _, env := range []string{"production", "k3s-multicloud", "staging"} {
			t.Setenv("ARDA_ENV", env)
			assert.False(t, mcp.AllowLocalhostFromEnv(), "expected false for ARDA_ENV=%q", env)
		}
	})
}

func TestValidateEndpointAndServerMeta(t *testing.T) {
	blockedWhenProd := []string{
		"http://127.0.0.1:8080/mcp",
		"http://localhost:8080/mcp",
		"http://10.0.0.5:8080/mcp",
		"http://172.16.0.12:8080/mcp",
		"http://192.168.1.50/mcp",
		"http://0.0.0.0:8080/mcp",
		"http://arda-gateway.arda.svc.cluster.local/mcp",
		"https://internal-db.internal/mcp",
		"http://169.254.169.254/latest/meta-data",
		"http://metadata.google.internal/computeMetadata/v1/",
	}
	for _, ep := range blockedWhenProd {
		err := mcp.ValidateEndpoint(ep, false)
		assert.ErrorIs(t, err, mcp.ErrSSRFBlocked, "expected SSRF error for %s", ep)
	}
	assert.ErrorIs(t, mcp.ValidateEndpoint("file:///etc/passwd", false), mcp.ErrInvalidEndpoint)

	// Metadata endpoints remain blocked even when allowLocalhost=true.
	assert.ErrorIs(t, mcp.ValidateEndpoint("http://169.254.169.254/latest/meta-data", true), mcp.ErrSSRFBlocked)
	assert.ErrorIs(t, mcp.ValidateEndpoint("http://metadata.google.internal/", true), mcp.ErrSSRFBlocked)

	// Valid public HTTPS endpoint passes in production mode.
	assert.NoError(t, mcp.ValidateEndpoint("https://mcp.example.com/v1/mcp", false))

	// ValidateServerMetaDescription checks JSON, required fields, transport, and SSRF.
	_, err := mcp.ValidateServerMetaDescription("{bad-json", false)
	assert.Error(t, err)

	_, err = mcp.ValidateServerMetaDescription(`{"name":"","transport":"streamable_http","endpoint":"https://mcp.example.com/mcp"}`, false)
	assert.Error(t, err)

	_, err = mcp.ValidateServerMetaDescription(`{"name":"Bad","transport":"websocket","endpoint":"https://mcp.example.com/mcp"}`, false)
	assert.ErrorIs(t, err, mcp.ErrUnsupportedTransport)

	_, err = mcp.ValidateServerMetaDescription(`{"name":"Internal","transport":"streamable_http","endpoint":"http://10.0.0.4/mcp"}`, false)
	assert.ErrorIs(t, err, mcp.ErrSSRFBlocked)

	meta, err := mcp.ValidateServerMetaDescription(`{"name":"CRM MCP","description":"External CRM","transport":"streamable_http","endpoint":"https://mcp.example.com/mcp"}`, false)
	require.NoError(t, err)
	assert.Equal(t, "CRM MCP", meta.Name)
	assert.Equal(t, "streamable_http", meta.Transport)
}

func TestNewRuntimeToolSetup_NoHardcodedObsidian(t *testing.T) {
	ctx := context.Background()
	t.Setenv("ARDA_ENV", "production")
	t.Setenv("MCP_ALLOW_LOCALHOST", "false")

	mgr, handlers := mcp.NewRuntimeToolSetup(nil, nil)

	// Built-in simulator works out of the box.
	h, ok := handlers.Get("mcp:mcp-tx-conn:get_transaction")
	require.True(t, ok)
	res, err := h.Execute(ctx, toolgateway.HandlerExecutionContext{
		TenantID: uuid.New(),
		ToolName: "get_transaction",
	}, map[string]any{"transaction_id": "tx_1001"})
	require.NoError(t, err)
	assert.NotEmpty(t, res)

	// Hardcoded obsidian-mcp stub is no longer registered.
	_, err = mgr.GetConnection(ctx, uuid.Nil, "obsidian-mcp")
	assert.ErrorIs(t, err, mcp.ErrConnectionNotFound)

	// Nil DB loader returns ErrConnectionNotFound safely.
	loader := mcp.NewDBConnectionLoader(nil)
	_, err = loader(ctx, uuid.New(), "any-conn")
	assert.ErrorIs(t, err, mcp.ErrConnectionNotFound)
}

func TestConnectionManager_DynamicLoader_StreamableHTTP_And_Invalidation(t *testing.T) {
	ctx := context.Background()
	tenantA := uuid.New()
	tenantB := uuid.New()

	mcpSrv1 := buildTestMCPServer("lookup_customer", `{"server":"v1","customer":"acme"}`)
	httpSrv1 := server.NewStreamableHTTPServer(mcpSrv1)
	ts1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer ext-secret-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		httpSrv1.ServeHTTP(w, r)
	}))
	defer ts1.Close()

	mcpSrv2 := buildTestMCPServer("lookup_customer", `{"server":"v2","customer":"acme"}`)
	httpSrv2 := server.NewStreamableHTTPServer(mcpSrv2)
	ts2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer rotated-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		httpSrv2.ServeHTTP(w, r)
	}))
	defer ts2.Close()

	vaultStore := vault.NewMemoryStore()
	credRef := vault.FormatReferenceWithField("credentials/mcp/ext-crm", "access_token")
	require.NoError(t, vaultStore.WriteSecret(ctx, tenantA, "credentials/mcp/ext-crm", map[string]string{
		"access_token": "ext-secret-token",
	}))
	credResolver, err := mcp.NewVaultCredentialResolver(vaultStore)
	require.NoError(t, err)

	var useV2 atomic.Bool
	mgr := mcp.NewConnectionManager(mcp.ManagerConfig{
		AllowLocalhost:     true,
		CredentialResolver: credResolver,
		ConnectionLoader: func(ctx context.Context, tenantID uuid.UUID, connID string) (*mcp.ConnectionDefinition, error) {
			if tenantID != tenantA || connID != "ext-crm" {
				return nil, mcp.ErrConnectionNotFound
			}
			ep := ts1.URL
			if useV2.Load() {
				ep = ts2.URL
			}
			return &mcp.ConnectionDefinition{
				ID:               "ext-crm",
				TenantID:         tenantA,
				ServerName:       "External CRM",
				Endpoint:         ep,
				Transport:        mcp.TransportStreamableHTTP,
				CredentialRef:    credRef,
				Status:           mcp.StatusConnected,
				Timeout:          mcp.DefaultTimeout,
				MaxResponseBytes: mcp.DefaultMaxResponseBytes,
			}, nil
		},
	})

	handler := mcp.NewToolHandler(mgr, "ext-crm", "lookup_customer")

	// Tenant A executes dynamically loaded external MCP tool with Bearer auth.
	out1, err := handler.Execute(ctx, toolgateway.HandlerExecutionContext{
		TenantID: tenantA,
		ToolName: "lookup_customer",
	}, map[string]any{"query": "acme"})
	require.NoError(t, err)
	assert.Equal(t, "v1", out1["server"])

	// Tenant B cannot resolve Tenant A's dynamic connection.
	_, err = handler.Execute(ctx, toolgateway.HandlerExecutionContext{
		TenantID: tenantB,
		ToolName: "lookup_customer",
	}, map[string]any{"query": "acme"})
	assert.Error(t, err)

	// Rotate endpoint + Vault token and invalidate cached connection; next call uses ts2 immediately.
	useV2.Store(true)
	require.NoError(t, vaultStore.WriteSecret(ctx, tenantA, "credentials/mcp/ext-crm", map[string]string{
		"access_token": "rotated-token",
	}))
	mgr.InvalidateConnection(tenantA, "ext-crm")

	out2, err := handler.Execute(ctx, toolgateway.HandlerExecutionContext{
		TenantID: tenantA,
		ToolName: "lookup_customer",
	}, map[string]any{"query": "acme"})
	require.NoError(t, err)
	assert.Equal(t, "v2", out2["server"])
}

func TestConnectionManager_DynamicLoader_SSE_Tokenless(t *testing.T) {
	ctx := context.Background()
	tenantID := uuid.New()

	mcpSrv := buildTestMCPServer("ping_sse", `{"ok":true,"transport":"sse"}`)
	var sseHandler http.Handler
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sseHandler.ServeHTTP(w, r)
	}))
	defer ts.Close()
	sseHandler = server.NewSSEServer(mcpSrv, server.WithBaseURL(ts.URL))

	mgr := mcp.NewConnectionManager(mcp.ManagerConfig{
		AllowLocalhost: true,
		ConnectionLoader: func(ctx context.Context, reqTenant uuid.UUID, connID string) (*mcp.ConnectionDefinition, error) {
			if reqTenant != tenantID || connID != "ext-sse" {
				return nil, mcp.ErrConnectionNotFound
			}
			return &mcp.ConnectionDefinition{
				ID:               "ext-sse",
				TenantID:         tenantID,
				ServerName:       "External SSE",
				Endpoint:         ts.URL + "/sse",
				Transport:        mcp.TransportSSE,
				Status:           mcp.StatusConnected,
				Timeout:          mcp.DefaultTimeout,
				MaxResponseBytes: mcp.DefaultMaxResponseBytes,
			}, nil
		},
	})

	defer mgr.InvalidateConnection(tenantID, "ext-sse")

	handler := mcp.NewToolHandler(mgr, "ext-sse", "ping_sse")
	out, err := handler.Execute(ctx, toolgateway.HandlerExecutionContext{
		TenantID: tenantID,
		ToolName: "ping_sse",
	}, map[string]any{"query": "hello"})
	require.NoError(t, err)
	assert.Equal(t, "sse", out["transport"])
}

func TestConnectionManager_DynamicLoader_RuntimeSSRFCheck(t *testing.T) {
	ctx := context.Background()
	tenantID := uuid.New()

	mgr := mcp.NewConnectionManager(mcp.ManagerConfig{
		AllowLocalhost: false,
		ConnectionLoader: func(ctx context.Context, reqTenant uuid.UUID, connID string) (*mcp.ConnectionDefinition, error) {
			return &mcp.ConnectionDefinition{
				ID:         connID,
				TenantID:   reqTenant,
				ServerName: "Private Net MCP",
				Endpoint:   "http://10.0.0.99:8080/mcp",
				Transport:  mcp.TransportStreamableHTTP,
			}, nil
		},
	})

	_, err := mgr.GetConnection(ctx, tenantID, "private-net-mcp")
	assert.ErrorIs(t, err, mcp.ErrSSRFBlocked)
}

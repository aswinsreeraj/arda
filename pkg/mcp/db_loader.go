package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aswinsreeraj/arda/pkg/mcp/simulator"
	"github.com/aswinsreeraj/arda/pkg/toolgateway"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ServerMetaToolSuffix is the sentinel handler suffix used to store per-tenant MCP server metadata in tool_definitions.
const ServerMetaToolSuffix = "__server_meta__"

// ServerMetadata represents the JSON payload stored in the description of a `:__server_meta__` tool record.
type ServerMetadata struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Transport   string `json:"transport"`
	Endpoint    string `json:"endpoint"`
}

// ParseServerMetadata parses and validates the structural fields of an MCP server metadata JSON string.
func ParseServerMetadata(raw string) (*ServerMetadata, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: MCP server metadata JSON is required in description", ErrInvalidEndpoint)
	}
	var meta ServerMetadata
	if err := json.Unmarshal([]byte(trimmed), &meta); err != nil {
		return nil, fmt.Errorf("%w: invalid MCP server metadata JSON: %v", ErrInvalidEndpoint, err)
	}
	meta.Name = strings.TrimSpace(meta.Name)
	meta.Description = strings.TrimSpace(meta.Description)
	meta.Transport = strings.ToLower(strings.TrimSpace(meta.Transport))
	meta.Endpoint = strings.TrimSpace(meta.Endpoint)

	if meta.Name == "" {
		return nil, fmt.Errorf("%w: MCP server display name is required", ErrInvalidEndpoint)
	}
	switch TransportType(meta.Transport) {
	case TransportInProcess, TransportSSE, TransportStreamableHTTP:
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedTransport, meta.Transport)
	}
	if TransportType(meta.Transport) != TransportInProcess && meta.Endpoint == "" {
		return nil, fmt.Errorf("%w: endpoint is required for %s transport", ErrInvalidEndpoint, meta.Transport)
	}
	return &meta, nil
}

// ValidateServerMetaDescription parses server metadata JSON and enforces SSRF checks for network transports.
func ValidateServerMetaDescription(raw string, allowLocalhost bool) (*ServerMetadata, error) {
	meta, err := ParseServerMetadata(raw)
	if err != nil {
		return nil, err
	}
	if TransportType(meta.Transport) != TransportInProcess {
		if err := ValidateEndpoint(meta.Endpoint, allowLocalhost); err != nil {
			return nil, err
		}
	}
	return meta, nil
}

type toolMetaRow struct {
	ID          string
	Description string
	UpdatedAt   time.Time
}

type credRow struct {
	Reference string
}

// NewDBConnectionLoader builds a ConnectionLoader backed by PostgreSQL `tool_definitions` and `credentials`.
// It resolves tenant-scoped `:__server_meta__` definitions and attaches Vault references when an MCP token exists.
func NewDBConnectionLoader(db *gorm.DB) ConnectionLoader {
	return func(ctx context.Context, tenantID uuid.UUID, connectionID string) (*ConnectionDefinition, error) {
		if db == nil || tenantID == uuid.Nil {
			return nil, ErrConnectionNotFound
		}
		cleanID := strings.ToLower(strings.TrimSpace(connectionID))
		if cleanID == "" {
			return nil, ErrConnectionNotFound
		}
		metaHandlerID := FormatHandlerID(cleanID, ServerMetaToolSuffix)

		var tool toolMetaRow
		err := db.WithContext(ctx).
			Table("tool_definitions").
			Select("id, description, updated_at").
			Where("tenant_id = ? AND handler_id = ?", tenantID, metaHandlerID).
			First(&tool).Error
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, ErrConnectionNotFound
			}
			return nil, fmt.Errorf("failed to query mcp server metadata: %w", err)
		}

		meta, err := ParseServerMetadata(tool.Description)
		if err != nil {
			return nil, err
		}
		transportType := TransportType(meta.Transport)
		if transportType == TransportInProcess {
			return nil, fmt.Errorf("%w: in-process server %q is not registered in this runtime", ErrConnectionUnavailable, cleanID)
		}

		var credRef string
		var cred credRow
		credErr := db.WithContext(ctx).
			Table("credentials").
			Select("reference").
			Where("tenant_id = ? AND category = ? AND provider = ?", tenantID, "mcp", cleanID).
			First(&cred).Error
		if credErr == nil {
			credRef = strings.TrimSpace(cred.Reference)
		} else if !errors.Is(credErr, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("failed to query mcp credential reference: %w", credErr)
		}

		return &ConnectionDefinition{
			ID:               cleanID,
			TenantID:         tenantID,
			ServerName:       meta.Name,
			Endpoint:         meta.Endpoint,
			Transport:        transportType,
			CredentialRef:    credRef,
			Status:           StatusConnected,
			Timeout:          DefaultTimeout,
			MaxResponseBytes: DefaultMaxResponseBytes,
			UpdatedAt:        tool.UpdatedAt,
		}, nil
	}
}

// NewRuntimeToolSetup creates the shared MCP ConnectionManager (with built-in simulator + DB loader)
// and ToolGateway HandlerRegistry used identically across gateway, execution, and worker services.
func NewRuntimeToolSetup(db *gorm.DB, credResolver CredentialResolver) (*ConnectionManager, *toolgateway.HandlerRegistry) {
	cfg := ManagerConfig{
		AllowLocalhost:     AllowLocalhostFromEnv(),
		CredentialResolver: credResolver,
	}
	if db != nil {
		cfg.ConnectionLoader = NewDBConnectionLoader(db)
	}

	mgr := NewConnectionManager(cfg)
	sim := simulator.NewTransactionSimulator(uuid.Nil)
	_ = mgr.RegisterInProcessServer("mcp-tx-conn", uuid.Nil, sim.Server())

	handlers := toolgateway.NewHandlerRegistry()
	handlers.Register("mcp:mcp-tx-conn:get_transaction", NewToolHandler(mgr, "mcp-tx-conn", "get_transaction"))
	handlers.Register("mcp:mcp-tx-conn:reverse_transaction", NewToolHandler(mgr, "mcp-tx-conn", "reverse_transaction"))
	handlers.SetDynamicFallback(func(id string) toolgateway.ToolHandler {
		if strings.HasPrefix(id, MCPHandlerIDPrefix) {
			connID, toolName, ok := ParseHandlerID(id)
			if ok {
				return NewToolHandler(mgr, connID, toolName)
			}
		}
		return nil
	})

	return mgr, handlers
}

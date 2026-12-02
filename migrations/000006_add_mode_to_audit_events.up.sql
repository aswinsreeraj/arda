-- Ensure tool_definitions, tool_invocations, and audit_events exist on fresh databases
-- (previously created only via GORM AutoMigrate at runtime) before altering columns.
CREATE TABLE IF NOT EXISTS tool_definitions (
    id TEXT PRIMARY KEY,
    tenant_id UUID NOT NULL,
    name TEXT NOT NULL,
    description TEXT,
    classification TEXT NOT NULL,
    input_schema TEXT,
    version BIGINT NOT NULL DEFAULT 1,
    enabled BOOLEAN NOT NULL DEFAULT true,
    required_permissions TEXT,
    handler_id TEXT NOT NULL,
    created_at TIMESTAMPTZ,
    updated_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_tool_definitions_tenant_id ON tool_definitions(tenant_id);
CREATE INDEX IF NOT EXISTS idx_tool_definitions_name ON tool_definitions(name);

CREATE TABLE IF NOT EXISTS tool_invocations (
    invocation_id TEXT PRIMARY KEY,
    tenant_id UUID NOT NULL,
    agent_id UUID NOT NULL,
    agent_version_id UUID NOT NULL,
    execution_id TEXT NOT NULL,
    tool_id TEXT NOT NULL,
    tool_name TEXT NOT NULL,
    mode TEXT,
    mode_type TEXT,
    arguments_hash TEXT NOT NULL,
    status TEXT NOT NULL,
    result TEXT,
    output TEXT,
    error TEXT,
    denial_code TEXT,
    duration_ms BIGINT,
    created_at TIMESTAMPTZ,
    updated_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_tool_invocations_tenant_id ON tool_invocations(tenant_id);
CREATE INDEX IF NOT EXISTS idx_tool_invocations_agent_id ON tool_invocations(agent_id);
CREATE INDEX IF NOT EXISTS idx_tool_invocations_execution_id ON tool_invocations(execution_id);
CREATE INDEX IF NOT EXISTS idx_tool_invocations_tool_id ON tool_invocations(tool_id);

CREATE TABLE IF NOT EXISTS audit_events (
    event_id TEXT PRIMARY KEY,
    tenant_id UUID NOT NULL,
    execution_id TEXT NOT NULL,
    agent_id UUID NOT NULL,
    agent_version_id UUID NOT NULL,
    tool_id TEXT NOT NULL,
    tool_name TEXT NOT NULL,
    tool_version BIGINT NOT NULL,
    invocation_id TEXT NOT NULL,
    classification TEXT NOT NULL,
    allowed BOOLEAN NOT NULL,
    denial_code TEXT,
    denial_reason TEXT,
    failure_category TEXT,
    sanitized_arguments TEXT,
    duration_ms BIGINT NOT NULL,
    timestamp TIMESTAMPTZ NOT NULL,
    mode TEXT,
    mode_type TEXT,
    execution_mode TEXT
);
CREATE INDEX IF NOT EXISTS idx_audit_events_tenant_id ON audit_events(tenant_id);
CREATE INDEX IF NOT EXISTS idx_audit_events_execution_id ON audit_events(execution_id);
CREATE INDEX IF NOT EXISTS idx_audit_events_agent_id ON audit_events(agent_id);
CREATE INDEX IF NOT EXISTS idx_audit_events_tool_id ON audit_events(tool_id);
CREATE INDEX IF NOT EXISTS idx_audit_events_invocation_id ON audit_events(invocation_id);

ALTER TABLE audit_events ADD COLUMN IF NOT EXISTS mode TEXT;
ALTER TABLE audit_events ADD COLUMN IF NOT EXISTS mode_type TEXT;
ALTER TABLE audit_events ADD COLUMN IF NOT EXISTS execution_mode TEXT;

ALTER TABLE tool_invocations ADD COLUMN IF NOT EXISTS mode TEXT;
ALTER TABLE tool_invocations ADD COLUMN IF NOT EXISTS mode_type TEXT;


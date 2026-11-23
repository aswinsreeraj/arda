package logger_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/aswinsreeraj/arda/pkg/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"
)

func TestLogger_StructuredLoggingAndRedaction(t *testing.T) {
	buf := &bytes.Buffer{}
	l := logger.New("test-service", "test-env", buf)

	// Create fake span context
	traceID, _ := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	spanID, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     spanID,
		TraceFlags: trace.FlagsSampled,
	})
	ctx := trace.ContextWithSpanContext(context.Background(), sc)

	l.Info(ctx, "Agent execution dispatched",
		"tenant_id", "tenant-alpha",
		"execution_id", "exec-1234",
		"workflow_id", "wf-5678",
		"jwt_token", "secret-jwt-token-never-log",
		"password", "user_plaintext_password",
		"api_key", "sk-secret-api-key",
		"valid_field", "safe-value",
	)

	var entry logger.Entry
	err := json.Unmarshal(buf.Bytes(), &entry)
	require.NoError(t, err)

	assert.Equal(t, logger.LevelInfo, entry.Level)
	assert.Equal(t, "test-service", entry.Service)
	assert.Equal(t, "test-env", entry.Environment)
	assert.Equal(t, "Agent execution dispatched", entry.Message)
	assert.Equal(t, "4bf92f3577b34da6a3ce929d0e0e4736", entry.TraceID)
	assert.Equal(t, "00f067aa0ba902b7", entry.SpanID)
	assert.Equal(t, "tenant-alpha", entry.TenantID)
	assert.Equal(t, "exec-1234", entry.ExecutionID)
	assert.Equal(t, "wf-5678", entry.WorkflowID)

	// Assert sensitive keys were redacted
	assert.Equal(t, "[REDACTED]", entry.Fields["jwt_token"])
	assert.Equal(t, "[REDACTED]", entry.Fields["password"])
	assert.Equal(t, "[REDACTED]", entry.Fields["api_key"])
	assert.Equal(t, "safe-value", entry.Fields["valid_field"])
}

func TestLogger_ErrorLogging(t *testing.T) {
	buf := &bytes.Buffer{}
	l := logger.New("gateway", "prod", buf)

	testErr := errors.New("upstream service connection refused")
	l.Error(context.Background(), "Failed to forward request", testErr, "tenant_id", "t-1")

	var entry logger.Entry
	require.NoError(t, json.Unmarshal(buf.Bytes(), &entry))

	assert.Equal(t, logger.LevelError, entry.Level)
	assert.Equal(t, "Failed to forward request", entry.Message)
	assert.Equal(t, "upstream service connection refused", entry.Error)
	assert.Equal(t, "t-1", entry.TenantID)
}

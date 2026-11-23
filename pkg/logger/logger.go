package logger

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"
)

type Level string

const (
	LevelDebug Level = "DEBUG"
	LevelInfo  Level = "INFO"
	LevelWarn  Level = "WARN"
	LevelError Level = "ERROR"
)

var sensitiveKeySubstrings = []string{
	"password",
	"token",
	"secret",
	"api_key",
	"apikey",
	"jwt",
	"bearer",
	"credential",
	"auth",
	"prompt",
}

// Entry defines the structured JSON log record sent to Loki.
type Entry struct {
	Timestamp   string         `json:"timestamp"`
	Level       Level          `json:"level"`
	Service     string         `json:"service"`
	Environment string         `json:"environment"`
	Message     string         `json:"message"`
	TraceID     string         `json:"trace_id,omitempty"`
	SpanID      string         `json:"span_id,omitempty"`
	TenantID    string         `json:"tenant_id,omitempty"`
	ExecutionID string         `json:"execution_id,omitempty"`
	WorkflowID  string         `json:"workflow_id,omitempty"`
	Error       string         `json:"error,omitempty"`
	Fields      map[string]any `json:"fields,omitempty"`
}

// Logger provides structured JSON logging with redaction and OpenTelemetry trace correlation.
type Logger struct {
	mu          sync.Mutex
	out         io.Writer
	service     string
	environment string
}

var defaultLogger = New("arda-backend", "development", os.Stdout)

// New initializes a new structured Logger instance.
func New(service, environment string, out io.Writer) *Logger {
	if out == nil {
		out = os.Stdout
	}
	if service == "" {
		service = "arda"
	}
	if environment == "" {
		environment = "development"
	}
	return &Logger{
		service:     service,
		environment: environment,
		out:         out,
	}
}

// Default returns the default global logger.
func Default() *Logger {
	return defaultLogger
}

// SetDefault replaces the default global logger.
func SetDefault(l *Logger) {
	if l != nil {
		defaultLogger = l
	}
}

// IsSensitiveKey returns true if the key name indicates sensitive or credential data.
func IsSensitiveKey(key string) bool {
	lower := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(key, "-", "_"), ".", "_"))
	for _, sensitive := range sensitiveKeySubstrings {
		if strings.Contains(lower, sensitive) {
			return true
		}
	}
	return false
}

// SanitizeFields redacts any sensitive keys from log fields.
func SanitizeFields(fields map[string]any) map[string]any {
	if len(fields) == 0 {
		return nil
	}
	sanitized := make(map[string]any, len(fields))
	for k, v := range fields {
		if IsSensitiveKey(k) {
			sanitized[k] = "[REDACTED]"
			continue
		}
		sanitized[k] = v
	}
	return sanitized
}

// Log writes a structured log entry in JSON format with trace context and redaction.
func (l *Logger) Log(ctx context.Context, level Level, msg string, err error, fields map[string]any) {
	entry := Entry{
		Timestamp:   time.Now().UTC().Format(time.RFC3339Nano),
		Level:       level,
		Service:     l.service,
		Environment: l.environment,
		Message:     msg,
	}

	if err != nil {
		entry.Error = err.Error()
	}

	// Correlate with active OpenTelemetry trace context
	if ctx != nil {
		sc := trace.SpanFromContext(ctx).SpanContext()
		if sc.IsValid() {
			entry.TraceID = sc.TraceID().String()
			entry.SpanID = sc.SpanID().String()
		}

		// Check for tenant or execution IDs stored in context
		if tid, ok := ctx.Value("tenant_id").(string); ok && tid != "" {
			entry.TenantID = tid
		}
		if eid, ok := ctx.Value("execution_id").(string); ok && eid != "" {
			entry.ExecutionID = eid
		}
		if wid, ok := ctx.Value("workflow_id").(string); ok && wid != "" {
			entry.WorkflowID = wid
		}
	}

	// Pull common fields out of fields map if provided
	if fields != nil {
		if tid, ok := fields["tenant_id"].(string); ok && tid != "" {
			entry.TenantID = tid
			delete(fields, "tenant_id")
		}
		if eid, ok := fields["execution_id"].(string); ok && eid != "" {
			entry.ExecutionID = eid
			delete(fields, "execution_id")
		}
		if wid, ok := fields["workflow_id"].(string); ok && wid != "" {
			entry.WorkflowID = wid
			delete(fields, "workflow_id")
		}
		entry.Fields = SanitizeFields(fields)
	}

	data, jsonErr := json.Marshal(entry)
	if jsonErr != nil {
		fmt.Fprintf(os.Stderr, "logger json error: %v\n", jsonErr)
		return
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = l.out.Write(append(data, '\n'))
}

// Info logs an informational message.
func (l *Logger) Info(ctx context.Context, msg string, fields ...any) {
	l.Log(ctx, LevelInfo, msg, nil, parseFieldPairs(fields...))
}

// Warn logs a warning message.
func (l *Logger) Warn(ctx context.Context, msg string, fields ...any) {
	l.Log(ctx, LevelWarn, msg, nil, parseFieldPairs(fields...))
}

// Error logs an error message.
func (l *Logger) Error(ctx context.Context, msg string, err error, fields ...any) {
	l.Log(ctx, LevelError, msg, err, parseFieldPairs(fields...))
}

// Debug logs a debug message.
func (l *Logger) Debug(ctx context.Context, msg string, fields ...any) {
	l.Log(ctx, LevelDebug, msg, nil, parseFieldPairs(fields...))
}

// parseFieldPairs converts variadic key-value pairs into a map.
func parseFieldPairs(pairs ...any) map[string]any {
	if len(pairs) == 0 {
		return nil
	}
	fields := make(map[string]any)
	for i := 0; i < len(pairs); i += 2 {
		key := fmt.Sprintf("%v", pairs[i])
		var val any
		if i+1 < len(pairs) {
			val = pairs[i+1]
		}
		fields[key] = val
	}
	return fields
}

// Package-level helpers forwarding to defaultLogger
func Info(ctx context.Context, msg string, fields ...any) {
	defaultLogger.Info(ctx, msg, fields...)
}

func Warn(ctx context.Context, msg string, fields ...any) {
	defaultLogger.Warn(ctx, msg, fields...)
}

func Error(ctx context.Context, msg string, err error, fields ...any) {
	defaultLogger.Error(ctx, msg, err, fields...)
}

func Debug(ctx context.Context, msg string, fields ...any) {
	defaultLogger.Debug(ctx, msg, fields...)
}

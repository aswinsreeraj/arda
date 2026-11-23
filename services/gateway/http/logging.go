package http

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/aswinsreeraj/arda/pkg/logger"
	"github.com/aswinsreeraj/arda/pkg/metrics"
	"github.com/aswinsreeraj/arda/pkg/telemetry"
	"github.com/aswinsreeraj/arda/services/gateway/auth"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type reqIDKey string

const RequestIDHeader = "X-Request-ID"
const requestIDContextKey reqIDKey = "request_id"

// WithRequestID stores the request ID in context.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDContextKey, id)
}

// RequestIDFromContext retrieves the request ID from context.
func RequestIDFromContext(ctx context.Context) string {
	if id, ok := ctx.Value(requestIDContextKey).(string); ok {
		return id
	}
	return ""
}

// LoggingMiddleware logs request metadata without leaking credentials or tokens.
func LoggingMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		reqID := strings.TrimSpace(c.GetHeader(RequestIDHeader))
		if reqID == "" {
			reqID = uuid.New().String()
		}

		tracker := &auth.IdentityTracker{}
		ctx := WithRequestID(c.Request.Context(), reqID)
		ctx = context.WithValue(ctx, auth.TrackerContextKey, tracker)
		c.Request = c.Request.WithContext(ctx)
		c.Header(RequestIDHeader, reqID)

		start := time.Now()
		c.Next()
		duration := time.Since(start)

		tenantIDStr := "-"
		userIDStr := "-"
		roleStr := "-"
		if tracker.Identity != nil {
			tenantIDStr = tracker.Identity.TenantID.String()
			userIDStr = tracker.Identity.UserID
			roleStr = string(tracker.Identity.Role)
		} else if identity, ok := auth.IdentityFromContext(c.Request.Context()); ok {
			tenantIDStr = identity.TenantID.String()
			userIDStr = identity.UserID
			roleStr = string(identity.Role)
		}

		route := c.FullPath()
		if route == "" {
			route = c.Request.URL.Path
		}
		metrics.RecordHTTPRequest("gateway", c.Request.Method, route, c.Writer.Status(), tenantIDStr, duration)

		logCtx := context.WithValue(c.Request.Context(), "tenant_id", tenantIDStr)
		level := logger.LevelInfo
		if c.Writer.Status() >= 500 {
			level = logger.LevelError
		} else if c.Writer.Status() >= 400 {
			level = logger.LevelWarn
		}
		logger.Default().Log(logCtx, level, fmt.Sprintf("%s %s %d", c.Request.Method, route, c.Writer.Status()), nil, map[string]any{
			"method":      c.Request.Method,
			"path":        c.Request.URL.Path,
			"route":       route,
			"status_code": c.Writer.Status(),
			"duration_ms": duration.Milliseconds(),
			"user_id":     userIDStr,
			"role":        roleStr,
			"request_id":  reqID,
		})

		log.Printf("[GATEWAY] req_id=%s method=%s path=%s status=%d duration_ms=%d tenant_id=%s user_id=%s role=%s",
			reqID,
			c.Request.Method,
			c.Request.URL.Path,
			c.Writer.Status(),
			duration.Milliseconds(),
			tenantIDStr,
			userIDStr,
			roleStr,
		)
	}
}

// TracingMiddleware extracts incoming W3C TraceContext headers and creates an OpenTelemetry HTTP server span.
func TracingMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := telemetry.ExtractHTTPHeaders(c.Request.Context(), c.Request.Header)

		spanName := fmt.Sprintf("HTTP %s %s", c.Request.Method, c.FullPath())
		if c.FullPath() == "" {
			spanName = fmt.Sprintf("HTTP %s %s", c.Request.Method, c.Request.URL.Path)
		}

		ctx, span := telemetry.StartSpan(ctx, "api-gateway", spanName,
			trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(
				attribute.String("http.method", c.Request.Method),
				attribute.String("http.url", c.Request.URL.String()),
				attribute.String("http.route", c.FullPath()),
				attribute.String("http.client_ip", c.ClientIP()),
			),
		)
		defer span.End()

		c.Request = c.Request.WithContext(ctx)

		// Echo traceparent in response header for downstream frontend correlation
		telemetry.InjectHTTPHeaders(ctx, c.Writer.Header())

		c.Next()

		status := c.Writer.Status()
		span.SetAttributes(attribute.Int("http.status_code", status))
		if status >= 500 {
			span.SetStatus(codes.Error, fmt.Sprintf("HTTP error status %d", status))
		} else {
			span.SetStatus(codes.Ok, "")
		}

		if identity, ok := auth.IdentityFromContext(c.Request.Context()); ok {
			span.SetAttributes(attribute.String("tenant.id", identity.TenantID.String()))
		}
	}
}

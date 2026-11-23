package telemetry_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/aswinsreeraj/arda/pkg/telemetry"
	"github.com/segmentio/kafka-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/metadata"
)

func TestTelemetry_InitAndStartSpan(t *testing.T) {
	tp, shutdown, err := telemetry.InitTracer(telemetry.Config{
		ServiceName: "test-service",
		Environment: "test",
		Version:     "1.0.0",
	})
	require.NoError(t, err)
	defer func() {
		_ = shutdown(context.Background())
	}()
	require.NotNil(t, tp)

	ctx := context.Background()
	ctxWithSpan, span := telemetry.StartSpan(ctx, "test-tracer", "test-operation")
	defer span.End()

	sc := span.SpanContext()
	assert.True(t, sc.IsValid(), "span context must be valid")
	assert.True(t, sc.HasTraceID(), "must have valid trace ID")
	assert.True(t, sc.HasSpanID(), "must have valid span ID")

	extractedSpan := trace.SpanFromContext(ctxWithSpan)
	assert.Equal(t, span.SpanContext().TraceID(), extractedSpan.SpanContext().TraceID())
}

func TestTelemetry_HTTPHeaderPropagation(t *testing.T) {
	_, shutdown, err := telemetry.InitTracer(telemetry.Config{
		ServiceName: "test-http",
	})
	require.NoError(t, err)
	defer func() { _ = shutdown(context.Background()) }()

	ctx, span := telemetry.StartSpan(context.Background(), "test", "http-client-span")
	defer span.End()

	// 1. Inject into HTTP Header
	headers := make(http.Header)
	telemetry.InjectHTTPHeaders(ctx, headers)

	traceparent := headers.Get("traceparent")
	require.NotEmpty(t, traceparent, "traceparent header must be injected")
	assert.Contains(t, traceparent, span.SpanContext().TraceID().String())

	// 2. Extract in downstream service
	extractedCtx := telemetry.ExtractHTTPHeaders(context.Background(), headers)
	extractedSpanContext := trace.SpanContextFromContext(extractedCtx)

	require.True(t, extractedSpanContext.IsValid())
	assert.Equal(t, span.SpanContext().TraceID(), extractedSpanContext.TraceID())
	assert.Equal(t, span.SpanContext().SpanID(), extractedSpanContext.SpanID())
}

func TestTelemetry_GRPCMetadataPropagation(t *testing.T) {
	_, shutdown, err := telemetry.InitTracer(telemetry.Config{
		ServiceName: "test-grpc",
	})
	require.NoError(t, err)
	defer func() { _ = shutdown(context.Background()) }()

	ctx, span := telemetry.StartSpan(context.Background(), "test", "grpc-client-call")
	defer span.End()

	// 1. Inject into gRPC metadata
	md := metadata.New(nil)
	telemetry.InjectGRPCMetadata(ctx, &md)

	vals := md.Get("traceparent")
	require.NotEmpty(t, vals)
	assert.Contains(t, vals[0], span.SpanContext().TraceID().String())

	// 2. Extract on gRPC server
	extractedCtx := telemetry.ExtractGRPCMetadata(context.Background(), md)
	extractedSC := trace.SpanContextFromContext(extractedCtx)

	require.True(t, extractedSC.IsValid())
	assert.Equal(t, span.SpanContext().TraceID(), extractedSC.TraceID())
	assert.Equal(t, span.SpanContext().SpanID(), extractedSC.SpanID())
}

func TestTelemetry_KafkaHeaderPropagation(t *testing.T) {
	_, shutdown, err := telemetry.InitTracer(telemetry.Config{
		ServiceName: "test-kafka",
	})
	require.NoError(t, err)
	defer func() { _ = shutdown(context.Background()) }()

	ctx, span := telemetry.StartSpan(context.Background(), "test", "redpanda-publish")
	defer span.End()

	// 1. Inject into Kafka headers
	var kafkaHeaders []kafka.Header
	telemetry.InjectKafkaHeaders(ctx, &kafkaHeaders)

	var foundTraceparent string
	for _, h := range kafkaHeaders {
		if h.Key == "traceparent" {
			foundTraceparent = string(h.Value)
			break
		}
	}
	require.NotEmpty(t, foundTraceparent, "traceparent must be present in Kafka headers")
	assert.Contains(t, foundTraceparent, span.SpanContext().TraceID().String())

	// 2. Extract on consumer side
	extractedCtx := telemetry.ExtractKafkaHeaders(context.Background(), kafkaHeaders)
	extractedSC := trace.SpanContextFromContext(extractedCtx)

	require.True(t, extractedSC.IsValid())
	assert.Equal(t, span.SpanContext().TraceID(), extractedSC.TraceID())
	assert.Equal(t, span.SpanContext().SpanID(), extractedSC.SpanID())
}

func TestTelemetry_SafeAttributesBuilder(t *testing.T) {
	builder := telemetry.NewAttributesBuilder()
	builder.TenantID("tenant-123").
		AgentID("agent-456").
		AgentVersionID("ver-789").
		ExecutionID("exec-abc").
		WorkflowID("wf-def").
		ActivityName("act-ghi").
		ToolName("reverse_transaction").
		CustomString("env", "staging").
		CustomString("secret_api_key", "sk-live-never-log-this"). // Must be redacted
		CustomString("jwt_token", "eyJhbGciOi...").               // Must be redacted
		CustomString("user_password", "pass123")                  // Must be redacted

	attrs := builder.Build()
	attrMap := make(map[string]string)
	for _, a := range attrs {
		attrMap[string(a.Key)] = a.Value.AsString()
	}

	assert.Equal(t, "tenant-123", attrMap["tenant.id"])
	assert.Equal(t, "agent-456", attrMap["agent.id"])
	assert.Equal(t, "ver-789", attrMap["agent.version_id"])
	assert.Equal(t, "exec-abc", attrMap["execution.id"])
	assert.Equal(t, "wf-def", attrMap["workflow.id"])
	assert.Equal(t, "act-ghi", attrMap["activity.name"])
	assert.Equal(t, "reverse_transaction", attrMap["tool.name"])
	assert.Equal(t, "staging", attrMap["env"])

	// Assert sensitive keys were NOT added
	assert.NotContains(t, attrMap, "secret_api_key")
	assert.NotContains(t, attrMap, "jwt_token")
	assert.NotContains(t, attrMap, "user_password")
}

func TestTelemetry_TemporalTracingInterceptor(t *testing.T) {
	interceptor, err := telemetry.NewTemporalTracingInterceptor()
	require.NoError(t, err)
	require.NotNil(t, interceptor)
}

func TestTelemetry_DistributedTracingEndToEnd(t *testing.T) {
	_, shutdown, err := telemetry.InitTracer(telemetry.Config{
		ServiceName: "arda-e2e-test",
		Environment: "test",
	})
	require.NoError(t, err)
	defer func() { _ = shutdown(context.Background()) }()

	// Step 1: Frontend sends request with W3C traceparent
	incomingTraceID := "4bf92f3577b34da6a3ce929d0e0e4736"
	incomingSpanID := "00f067aa0ba902b7"
	incomingTraceparent := "00-" + incomingTraceID + "-" + incomingSpanID + "-01"

	httpReq, _ := http.NewRequest(http.MethodGet, "/v1/agents", nil)
	httpReq.Header.Set("traceparent", incomingTraceparent)

	// Step 2: Gateway extracts HTTP context and starts Gateway span
	gatewayCtx := telemetry.ExtractHTTPHeaders(httpReq.Context(), httpReq.Header)
	gatewayCtx, gatewaySpan := telemetry.StartSpan(gatewayCtx, "arda-gateway", "HTTP GET /v1/agents")
	defer gatewaySpan.End()

	assert.Equal(t, incomingTraceID, gatewaySpan.SpanContext().TraceID().String())

	// Step 3: Gateway dispatches gRPC call to Registry Service
	grpcMD := metadata.New(nil)
	telemetry.InjectGRPCMetadata(gatewayCtx, &grpcMD)

	// Step 4: Registry Service receives gRPC call and extracts trace context
	registryCtx := telemetry.ExtractGRPCMetadata(context.Background(), grpcMD)
	registryCtx, registrySpan := telemetry.StartSpan(registryCtx, "arda-registry", "gRPC RegistryService.GetAgent")
	defer registrySpan.End()

	assert.Equal(t, incomingTraceID, registrySpan.SpanContext().TraceID().String())

	// Step 5: Asynchronous event published to Redpanda / Kafka
	var kafkaHeaders []kafka.Header
	telemetry.InjectKafkaHeaders(registryCtx, &kafkaHeaders)

	// Step 6: Consumer receives Kafka message and extracts trace context
	consumerCtx := telemetry.ExtractKafkaHeaders(context.Background(), kafkaHeaders)
	_, consumerSpan := telemetry.StartSpan(consumerCtx, "arda-consumer", "redpanda.consume")
	defer consumerSpan.End()

	assert.Equal(t, incomingTraceID, consumerSpan.SpanContext().TraceID().String(),
		"All asynchronous and synchronous distributed services must preserve the exact root TraceID")
}

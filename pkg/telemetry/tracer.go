package telemetry

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/segmentio/kafka-go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	"go.opentelemetry.io/otel/trace"
	temporalotel "go.temporal.io/sdk/contrib/opentelemetry"
	"go.temporal.io/sdk/interceptor"
	"google.golang.org/grpc/metadata"
)

const (
	// DefaultTracerName is the standard tracer scope for ARDA core packages.
	DefaultTracerName = "github.com/aswinsreeraj/arda"
)

var (
	// Propagator is the standard W3C TraceContext + Baggage composite propagator.
	Propagator = propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	)
)

func init() {
	// Register standard propagator as the global OpenTelemetry default
	otel.SetTextMapPropagator(Propagator)
}

// Config holds OpenTelemetry initialization parameters.
type Config struct {
	ServiceName string
	Environment string
	Version     string
	Endpoint    string // Optional OTLP exporter endpoint
}

// InitTracer initializes an in-memory/process-level OpenTelemetry TracerProvider with standard attributes.
// It returns a shutdown function that flushes pending telemetry buffers.
func InitTracer(cfg Config) (*sdktrace.TracerProvider, func(context.Context) error, error) {
	if cfg.ServiceName == "" {
		cfg.ServiceName = "arda-backend"
	}
	if cfg.Environment == "" {
		cfg.Environment = "development"
	}
	if cfg.Version == "" {
		cfg.Version = "0.1.0"
	}

	res, err := resource.Merge(
		resource.Default(),
		resource.NewSchemaless(
			semconv.ServiceNameKey.String(cfg.ServiceName),
			semconv.ServiceVersionKey.String(cfg.Version),
			attribute.String("environment", cfg.Environment),
		),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create otel resource: %w", err)
	}

	var tpOpts []sdktrace.TracerProviderOption
	tpOpts = append(tpOpts,
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
	)

	endpoint := cfg.Endpoint
	if endpoint == "" {
		endpoint = os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")
	}
	if endpoint != "" {
		cleanEndpoint := strings.TrimPrefix(strings.TrimPrefix(endpoint, "http://"), "https://")
		exporter, err := otlptracehttp.New(context.Background(),
			otlptracehttp.WithEndpoint(cleanEndpoint),
			otlptracehttp.WithInsecure(),
		)
		if err == nil && exporter != nil {
			tpOpts = append(tpOpts, sdktrace.WithBatcher(exporter))
		}
	}

	tp := sdktrace.NewTracerProvider(tpOpts...)

	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(Propagator)

	shutdown := func(ctx context.Context) error {
		return tp.Shutdown(ctx)
	}

	return tp, shutdown, nil
}

// Tracer returns a named OpenTelemetry tracer from the globally registered provider.
func Tracer(name string) trace.Tracer {
	if name == "" {
		name = DefaultTracerName
	}
	return otel.GetTracerProvider().Tracer(name)
}

// StartSpan is a convenience function that starts a span with standard error handling.
func StartSpan(ctx context.Context, tracerName, spanName string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	return Tracer(tracerName).Start(ctx, spanName, opts...)
}

// -----------------------------------------------------------------------------
// Temporal OpenTelemetry Interceptor Support
// -----------------------------------------------------------------------------

// NewTemporalTracingInterceptor returns an interceptor for Temporal client and worker
// instances to propagate trace context and generate workflow/activity spans.
func NewTemporalTracingInterceptor() (interceptor.Interceptor, error) {
	return temporalotel.NewTracingInterceptor(temporalotel.TracerOptions{
		Tracer: otel.GetTracerProvider().Tracer("temporal-sdk-go"),
	})
}

// -----------------------------------------------------------------------------
// W3C TraceContext Propagation: HTTP Headers
// -----------------------------------------------------------------------------

// InjectHTTPHeaders injects traceparent and baggage from context into HTTP request headers.
func InjectHTTPHeaders(ctx context.Context, header http.Header) {
	if header == nil {
		return
	}
	Propagator.Inject(ctx, propagation.HeaderCarrier(header))
}

// ExtractHTTPHeaders extracts traceparent and baggage from HTTP headers into context.
func ExtractHTTPHeaders(ctx context.Context, header http.Header) context.Context {
	if header == nil {
		return ctx
	}
	return Propagator.Extract(ctx, propagation.HeaderCarrier(header))
}

// -----------------------------------------------------------------------------
// W3C TraceContext Propagation: gRPC Metadata
// -----------------------------------------------------------------------------

type grpcMetadataCarrier metadata.MD

func (c grpcMetadataCarrier) Get(key string) string {
	values := metadata.MD(c).Get(key)
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func (c grpcMetadataCarrier) Set(key, value string) {
	metadata.MD(c).Set(key, value)
}

func (c grpcMetadataCarrier) Keys() []string {
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	return keys
}

// InjectGRPCMetadata injects trace context into gRPC metadata.
func InjectGRPCMetadata(ctx context.Context, md *metadata.MD) {
	if md == nil {
		return
	}
	if *md == nil {
		*md = metadata.New(nil)
	}
	Propagator.Inject(ctx, grpcMetadataCarrier(*md))
}

// ExtractGRPCMetadata extracts trace context from gRPC metadata.
func ExtractGRPCMetadata(ctx context.Context, md metadata.MD) context.Context {
	if md == nil {
		return ctx
	}
	return Propagator.Extract(ctx, grpcMetadataCarrier(md))
}

// -----------------------------------------------------------------------------
// W3C TraceContext Propagation: Kafka / Redpanda Message Headers
// -----------------------------------------------------------------------------

type kafkaHeaderCarrier struct {
	headers *[]kafka.Header
}

func (c kafkaHeaderCarrier) Get(key string) string {
	if c.headers == nil {
		return ""
	}
	keyLower := strings.ToLower(key)
	for _, h := range *c.headers {
		if strings.ToLower(h.Key) == keyLower {
			return string(h.Value)
		}
	}
	return ""
}

func (c kafkaHeaderCarrier) Set(key, value string) {
	if c.headers == nil {
		return
	}
	keyLower := strings.ToLower(key)
	for i, h := range *c.headers {
		if strings.ToLower(h.Key) == keyLower {
			(*c.headers)[i].Value = []byte(value)
			return
		}
	}
	*c.headers = append(*c.headers, kafka.Header{
		Key:   key,
		Value: []byte(value),
	})
}

func (c kafkaHeaderCarrier) Keys() []string {
	if c.headers == nil {
		return nil
	}
	keys := make([]string, len(*c.headers))
	for i, h := range *c.headers {
		keys[i] = h.Key
	}
	return keys
}

// InjectKafkaHeaders injects trace context into Kafka message headers.
func InjectKafkaHeaders(ctx context.Context, headers *[]kafka.Header) {
	if headers == nil {
		return
	}
	Propagator.Inject(ctx, kafkaHeaderCarrier{headers: headers})
}

// ExtractKafkaHeaders extracts trace context from Kafka message headers into context.
func ExtractKafkaHeaders(ctx context.Context, headers []kafka.Header) context.Context {
	copyHeaders := headers
	return Propagator.Extract(ctx, kafkaHeaderCarrier{headers: &copyHeaders})
}

// -----------------------------------------------------------------------------
// Safe Trace Attributes
// Excludes secrets, API keys, credentials, raw prompts, and sensitive tool parameters.
// -----------------------------------------------------------------------------

// SpanAttributesBuilder constructs sanitized trace attributes.
type SpanAttributesBuilder struct {
	attrs []attribute.KeyValue
}

// NewAttributesBuilder creates an attributes builder.
func NewAttributesBuilder() *SpanAttributesBuilder {
	return &SpanAttributesBuilder{
		attrs: make([]attribute.KeyValue, 0, 8),
	}
}

// TenantID sets the tenant identifier if non-empty.
func (b *SpanAttributesBuilder) TenantID(id string) *SpanAttributesBuilder {
	if id != "" && id != "00000000-0000-0000-0000-000000000000" {
		b.attrs = append(b.attrs, attribute.String("tenant.id", id))
	}
	return b
}

// AgentID sets the agent identifier if non-empty.
func (b *SpanAttributesBuilder) AgentID(id string) *SpanAttributesBuilder {
	if id != "" && id != "00000000-0000-0000-0000-000000000000" {
		b.attrs = append(b.attrs, attribute.String("agent.id", id))
	}
	return b
}

// AgentVersionID sets the agent version identifier if non-empty.
func (b *SpanAttributesBuilder) AgentVersionID(id string) *SpanAttributesBuilder {
	if id != "" && id != "00000000-0000-0000-0000-000000000000" {
		b.attrs = append(b.attrs, attribute.String("agent.version_id", id))
	}
	return b
}

// ExecutionID sets the execution identifier if non-empty.
func (b *SpanAttributesBuilder) ExecutionID(id string) *SpanAttributesBuilder {
	if id != "" {
		b.attrs = append(b.attrs, attribute.String("execution.id", id))
	}
	return b
}

// WorkflowID sets the Temporal workflow identifier if non-empty.
func (b *SpanAttributesBuilder) WorkflowID(id string) *SpanAttributesBuilder {
	if id != "" {
		b.attrs = append(b.attrs, attribute.String("workflow.id", id))
	}
	return b
}

// ActivityName sets the activity name if non-empty.
func (b *SpanAttributesBuilder) ActivityName(name string) *SpanAttributesBuilder {
	if name != "" {
		b.attrs = append(b.attrs, attribute.String("activity.name", name))
	}
	return b
}

// ToolName sets the tool name if non-empty.
func (b *SpanAttributesBuilder) ToolName(name string) *SpanAttributesBuilder {
	if name != "" {
		b.attrs = append(b.attrs, attribute.String("tool.name", name))
	}
	return b
}

// CustomString sets an arbitrary non-sensitive string attribute.
func (b *SpanAttributesBuilder) CustomString(key, val string) *SpanAttributesBuilder {
	keyLower := strings.ToLower(key)
	if strings.Contains(keyLower, "secret") || strings.Contains(keyLower, "token") || strings.Contains(keyLower, "key") || strings.Contains(keyLower, "password") {
		return b // Redact
	}
	if val != "" {
		b.attrs = append(b.attrs, attribute.String(key, val))
	}
	return b
}

// Build returns the list of attributes.
func (b *SpanAttributesBuilder) Build() []attribute.KeyValue {
	return b.attrs
}

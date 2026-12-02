package metrics

import (
	"database/sql"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	// Platform metrics

	// HTTPRequestsTotal counts all HTTP requests received across ARDA services.
	HTTPRequestsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "arda_http_requests_total",
			Help: "Total count of HTTP requests processed by ARDA services.",
		},
		[]string{"service", "method", "route", "status_code", "tenant_id"},
	)

	// HTTPRequestDurationSeconds observes HTTP request latency.
	HTTPRequestDurationSeconds = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "arda_http_request_duration_seconds",
			Help:    "Latency of HTTP requests in seconds.",
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
		},
		[]string{"service", "method", "route", "tenant_id"},
	)

	// GRPCRequestsTotal counts gRPC requests handled by ARDA services.
	GRPCRequestsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "arda_grpc_requests_total",
			Help: "Total count of gRPC requests handled by ARDA services.",
		},
		[]string{"service", "grpc_service", "grpc_method", "grpc_code"},
	)

	// GRPCRequestDurationSeconds observes gRPC request latency.
	GRPCRequestDurationSeconds = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "arda_grpc_request_duration_seconds",
			Help:    "Latency of gRPC requests in seconds.",
			Buckets: []float64{0.002, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2},
		},
		[]string{"service", "grpc_service", "grpc_method"},
	)

	// ServiceUp indicates health/availability of ARDA services (1 = healthy, 0 = down).
	ServiceUp = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "arda_service_up",
			Help: "Service availability indicator (1 = healthy/up, 0 = unhealthy/down).",
		},
		[]string{"service"},
	)

	// Agent execution metrics

	// AgentExecutionsTotal counts executions partitioned by tenant, agent, status, and mode.
	AgentExecutionsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "arda_agent_executions_total",
			Help: "Total number of agent executions partitioned by tenant, agent, status, and mode.",
		},
		[]string{"tenant_id", "agent_id", "status", "mode"},
	)

	// AgentExecutionDurationSeconds observes end-to-end agent execution duration.
	AgentExecutionDurationSeconds = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "arda_agent_execution_duration_seconds",
			Help:    "Duration of complete agent executions in seconds.",
			Buckets: []float64{0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60, 120},
		},
		[]string{"tenant_id", "agent_id", "mode"},
	)

	// WorkflowFailuresTotal tracks Temporal workflow failures and error classifications.
	WorkflowFailuresTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "arda_workflow_failures_total",
			Help: "Total workflow failures partitioned by workflow type and failure reason.",
		},
		[]string{"workflow_type", "failure_reason"},
	)

	// WorkflowRetriesTotal tracks activity and workflow retries.
	WorkflowRetriesTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "arda_workflow_retries_total",
			Help: "Total activity or workflow retry attempts.",
		},
		[]string{"workflow_type", "activity_type"},
	)

	// Reliability metrics

	// ReliabilityRequestsTotal counts reliability adjudications by decision.
	ReliabilityRequestsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "arda_reliability_requests_total",
			Help: "Total reliability evaluation requests by decision (PASS, ESCALATE, REJECT).",
		},
		[]string{"tenant_id", "agent_id", "decision"},
	)

	// ReliabilityScoringDurationSeconds observes reliability scoring latency.
	ReliabilityScoringDurationSeconds = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "arda_reliability_scoring_duration_seconds",
			Help:    "Reliability scoring pipeline duration in seconds.",
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2},
		},
		[]string{"tenant_id", "agent_id"},
	)

	// ReliabilityConfidenceScore observes confidence score distribution.
	ReliabilityConfidenceScore = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "arda_reliability_confidence_score",
			Help:    "Distribution of calibrated reliability confidence scores (0.0 to 1.0).",
			Buckets: []float64{0.1, 0.2, 0.3, 0.4, 0.5, 0.6, 0.7, 0.8, 0.85, 0.9, 0.95, 1.0},
		},
		[]string{"tenant_id", "agent_id"},
	)

	// ReliabilityEscalationsTotal counts escalations to human review.
	ReliabilityEscalationsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "arda_reliability_escalations_total",
			Help: "Total escalations to human review by reason code.",
		},
		[]string{"tenant_id", "agent_id", "reason_code"},
	)

	// ReliabilityRetrievalDurationSeconds tracks precedent vector retrieval latency.
	ReliabilityRetrievalDurationSeconds = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "arda_reliability_retrieval_duration_seconds",
			Help:    "Vector neighbor retrieval latency in seconds.",
			Buckets: []float64{0.002, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1},
		},
		[]string{"tenant_id", "retrieval_mode"},
	)

	// Tool Gateway metrics

	// ToolInvocationsTotal counts all tool invocations processed by the gateway.
	ToolInvocationsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "arda_tool_invocations_total",
			Help: "Total tool invocations processed by Tool Gateway.",
		},
		[]string{"tenant_id", "agent_id", "tool_name", "status"},
	)

	// ToolBlockedTotal counts tool calls denied by hard guardrails or policies.
	ToolBlockedTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "arda_tool_blocked_total",
			Help: "Count of tool calls blocked by guardrails or business rules.",
		},
		[]string{"tenant_id", "tool_name", "denial_code"},
	)

	// ToolAuthFailuresTotal counts tool authorization/tenant boundary rejections.
	ToolAuthFailuresTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "arda_tool_auth_failures_total",
			Help: "Count of tool authorization or tenant boundary failures.",
		},
		[]string{"tenant_id", "tool_name", "failure_type"},
	)

	// ToolInvocationDurationSeconds observes tool dispatch latency.
	ToolInvocationDurationSeconds = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "arda_tool_invocation_duration_seconds",
			Help:    "Latency of tool execution in seconds.",
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
		},
		[]string{"tenant_id", "tool_name"},
	)

	// Resource and tenant metrics

	// TenantTokensConsumedTotal tracks cumulative token usage per tenant.
	TenantTokensConsumedTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "arda_tenant_tokens_consumed_total",
			Help: "Total LLM tokens consumed partitioned by tenant, agent, model, and token type.",
		},
		[]string{"tenant_id", "agent_id", "model", "token_type"},
	)

	// WorkerActivityActive tracks active Temporal worker executions.
	WorkerActivityActive = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "arda_worker_activity_active",
			Help: "Current count of active Temporal worker activities.",
		},
		[]string{"task_queue", "activity_name"},
	)

	// QueueMessagesProcessedTotal tracks event consumption from Redpanda topics.
	QueueMessagesProcessedTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "arda_queue_messages_processed_total",
			Help: "Count of messages processed from Redpanda topics.",
		},
		[]string{"topic", "status"},
	)

	// Database health & latency metrics

	// DBPingDurationSeconds observes database connectivity check latency.
	DBPingDurationSeconds = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "arda_db_ping_duration_seconds",
			Help:    "Duration of database ping/health checks in seconds.",
			Buckets: []float64{0.002, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
		},
		[]string{"service"},
	)

	// DBPingFailuresTotal tracks failed database ping/health checks.
	DBPingFailuresTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "arda_db_ping_failures_total",
			Help: "Total failed database connectivity checks.",
		},
		[]string{"service"},
	)
)

// Helper functions

// SafeTenantID ensures empty tenant strings are recorded with a bounded label.
func SafeTenantID(tenantID string) string {
	if tenantID == "" {
		return "anonymous"
	}
	return tenantID
}

// RecordHTTPRequest records an HTTP request count and latency observation.
func RecordHTTPRequest(service, method, route string, statusCode int, tenantID string, duration time.Duration) {
	tID := SafeTenantID(tenantID)
	statusStr := strconv.Itoa(statusCode)
	HTTPRequestsTotal.WithLabelValues(service, method, route, statusStr, tID).Inc()
	HTTPRequestDurationSeconds.WithLabelValues(service, method, route, tID).Observe(duration.Seconds())
}

// RecordGRPCRequest records a gRPC request count and latency observation.
func RecordGRPCRequest(service, grpcService, grpcMethod, grpcCode string, duration time.Duration) {
	GRPCRequestsTotal.WithLabelValues(service, grpcService, grpcMethod, grpcCode).Inc()
	GRPCRequestDurationSeconds.WithLabelValues(service, grpcService, grpcMethod).Observe(duration.Seconds())
}

// RecordAgentExecution records execution completion and duration.
func RecordAgentExecution(tenantID, agentID, status, mode string, duration time.Duration) {
	tID := SafeTenantID(tenantID)
	AgentExecutionsTotal.WithLabelValues(tID, agentID, status, mode).Inc()
	AgentExecutionDurationSeconds.WithLabelValues(tID, agentID, mode).Observe(duration.Seconds())
}

// RecordToolInvocation records a tool invocation count and latency.
func RecordToolInvocation(tenantID, agentID, toolName, status string, duration time.Duration) {
	tID := SafeTenantID(tenantID)
	ToolInvocationsTotal.WithLabelValues(tID, agentID, toolName, status).Inc()
	ToolInvocationDurationSeconds.WithLabelValues(tID, toolName).Observe(duration.Seconds())
}

// RecordBlockedTool records a tool guardrail blockage.
func RecordBlockedTool(tenantID, toolName, denialCode string) {
	tID := SafeTenantID(tenantID)
	ToolBlockedTotal.WithLabelValues(tID, toolName, denialCode).Inc()
}

// RecordTokenUsage records token consumption per tenant, agent, and model.
func RecordTokenUsage(tenantID, agentID, model string, promptTokens, completionTokens int) {
	tID := SafeTenantID(tenantID)
	if promptTokens > 0 {
		TenantTokensConsumedTotal.WithLabelValues(tID, agentID, model, "prompt").Add(float64(promptTokens))
	}
	if completionTokens > 0 {
		TenantTokensConsumedTotal.WithLabelValues(tID, agentID, model, "completion").Add(float64(completionTokens))
	}
	total := promptTokens + completionTokens
	if total > 0 {
		TenantTokensConsumedTotal.WithLabelValues(tID, agentID, model, "total").Add(float64(total))
	}
}

// SetServiceUp updates the availability status of a service.
func SetServiceUp(service string, up bool) {
	val := 0.0
	if up {
		val = 1.0
	}
	ServiceUp.WithLabelValues(service).Set(val)
}

// ObserveDBPing records latency and failure counts for database readiness pings.
func ObserveDBPing(service string, duration time.Duration, err error) {
	if service == "" {
		service = "unknown"
	}
	DBPingDurationSeconds.WithLabelValues(service).Observe(duration.Seconds())
	if err != nil {
		DBPingFailuresTotal.WithLabelValues(service).Inc()
	}
}

type dbPoolCollector struct {
	service  string
	db       *sql.DB
	maxOpen  *prometheus.Desc
	open     *prometheus.Desc
	inUse    *prometheus.Desc
	idle     *prometheus.Desc
	waitCnt  *prometheus.Desc
	waitSecs *prometheus.Desc
}

func (c *dbPoolCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.maxOpen
	ch <- c.open
	ch <- c.inUse
	ch <- c.idle
	ch <- c.waitCnt
	ch <- c.waitSecs
}

func (c *dbPoolCollector) Collect(ch chan<- prometheus.Metric) {
	stats := c.db.Stats()
	ch <- prometheus.MustNewConstMetric(c.maxOpen, prometheus.GaugeValue, float64(stats.MaxOpenConnections), c.service)
	ch <- prometheus.MustNewConstMetric(c.open, prometheus.GaugeValue, float64(stats.OpenConnections), c.service)
	ch <- prometheus.MustNewConstMetric(c.inUse, prometheus.GaugeValue, float64(stats.InUse), c.service)
	ch <- prometheus.MustNewConstMetric(c.idle, prometheus.GaugeValue, float64(stats.Idle), c.service)
	ch <- prometheus.MustNewConstMetric(c.waitCnt, prometheus.CounterValue, float64(stats.WaitCount), c.service)
	ch <- prometheus.MustNewConstMetric(c.waitSecs, prometheus.CounterValue, stats.WaitDuration.Seconds(), c.service)
}

// RegisterDBPoolCollector registers a Prometheus collector exporting sql.DB pool statistics.
func RegisterDBPoolCollector(service string, db *sql.DB) {
	if db == nil {
		return
	}
	if service == "" {
		service = "unknown"
	}
	collector := &dbPoolCollector{
		service:  service,
		db:       db,
		maxOpen:  prometheus.NewDesc("arda_db_pool_max_open_connections", "Configured maximum open DB connections.", []string{"service"}, nil),
		open:     prometheus.NewDesc("arda_db_pool_open_connections", "Current number of established DB connections.", []string{"service"}, nil),
		inUse:    prometheus.NewDesc("arda_db_pool_in_use_connections", "Current number of in-use DB connections.", []string{"service"}, nil),
		idle:     prometheus.NewDesc("arda_db_pool_idle_connections", "Current number of idle DB connections.", []string{"service"}, nil),
		waitCnt:  prometheus.NewDesc("arda_db_pool_wait_count_total", "Total number of connections waited for.", []string{"service"}, nil),
		waitSecs: prometheus.NewDesc("arda_db_pool_wait_duration_seconds_total", "Total time blocked waiting for a DB connection in seconds.", []string{"service"}, nil),
	}
	_ = prometheus.Register(collector)
}

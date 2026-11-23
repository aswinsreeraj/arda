package metrics_test

import (
	"testing"
	"time"

	"github.com/aswinsreeraj/arda/pkg/metrics"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func getCounterValue(t *testing.T, collector prometheus.Collector) float64 {
	ch := make(chan prometheus.Metric, 1)
	collector.Collect(ch)
	select {
	case m := <-ch:
		var d dto.Metric
		require.NoError(t, m.Write(&d))
		return d.GetCounter().GetValue()
	default:
		return 0
	}
}

func getGaugeValue(t *testing.T, collector prometheus.Collector) float64 {
	ch := make(chan prometheus.Metric, 1)
	collector.Collect(ch)
	select {
	case m := <-ch:
		var d dto.Metric
		require.NoError(t, m.Write(&d))
		return d.GetGauge().GetValue()
	default:
		return 0
	}
}

func TestMetrics_RecordHTTPRequest(t *testing.T) {
	metrics.RecordHTTPRequest("gateway", "GET", "/v1/agents", 200, "tenant-alpha", 50*time.Millisecond)
	counter := metrics.HTTPRequestsTotal.WithLabelValues("gateway", "GET", "/v1/agents", "200", "tenant-alpha")
	val := getCounterValue(t, counter)
	assert.GreaterOrEqual(t, val, 1.0)
}

func TestMetrics_RecordAgentExecution(t *testing.T) {
	metrics.RecordAgentExecution("tenant-1", "agent-x", "success", "durable", 250*time.Millisecond)
	counter := metrics.AgentExecutionsTotal.WithLabelValues("tenant-1", "agent-x", "success", "durable")
	val := getCounterValue(t, counter)
	assert.GreaterOrEqual(t, val, 1.0)
}

func TestMetrics_RecordToolInvocation(t *testing.T) {
	metrics.RecordToolInvocation("tenant-1", "agent-x", "reverse_transaction", "success", 100*time.Millisecond)
	counter := metrics.ToolInvocationsTotal.WithLabelValues("tenant-1", "agent-x", "reverse_transaction", "success")
	val := getCounterValue(t, counter)
	assert.GreaterOrEqual(t, val, 1.0)

	metrics.RecordBlockedTool("tenant-1", "reverse_transaction", "MAX_LIMIT_EXCEEDED")
	blocked := metrics.ToolBlockedTotal.WithLabelValues("tenant-1", "reverse_transaction", "MAX_LIMIT_EXCEEDED")
	assert.GreaterOrEqual(t, getCounterValue(t, blocked), 1.0)
}

func TestMetrics_RecordTokenUsage(t *testing.T) {
	metrics.RecordTokenUsage("tenant-beta", "agent-y", "gpt-4o", 150, 50)
	totalCounter := metrics.TenantTokensConsumedTotal.WithLabelValues("tenant-beta", "agent-y", "gpt-4o", "total")
	assert.GreaterOrEqual(t, getCounterValue(t, totalCounter), 200.0)
}

func TestMetrics_ServiceUp(t *testing.T) {
	metrics.SetServiceUp("gateway", true)
	gauge := metrics.ServiceUp.WithLabelValues("gateway")
	assert.Equal(t, 1.0, getGaugeValue(t, gauge))

	metrics.SetServiceUp("gateway", false)
	assert.Equal(t, 0.0, getGaugeValue(t, gauge))
}

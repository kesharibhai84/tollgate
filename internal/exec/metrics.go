package exec

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/kesharibhai84/tollgate/internal/resilience"
)

// metrics are the executor's Prometheus metrics. Labels are provider IDs
// from the config only, never client input, so their number is bounded.
type metrics struct {
	attempts *prometheus.CounterVec // one per upstream call, by result
	retries  *prometheus.CounterVec
	skips    *prometheus.CounterVec // candidates skipped because their breaker refused
}

// newMetrics registers the metrics on reg; with a nil reg it returns a
// no-op value, so tests and tools need no registry.
func newMetrics(reg prometheus.Registerer, breakers map[string]*resilience.Breaker) *metrics {
	if reg == nil {
		return nil
	}
	m := &metrics{
		attempts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tollgate_upstream_attempts_total",
			Help: "Calls to providers, by provider and result (ok, an error kind, or canceled).",
		}, []string{"provider", "result"}),
		retries: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tollgate_upstream_retries_total",
			Help: "Retries of the same provider after a retryable failure.",
		}, []string{"provider"}),
		skips: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tollgate_breaker_skips_total",
			Help: "Times a provider was skipped because its circuit breaker refused the call.",
		}, []string{"provider"}),
	}
	reg.MustRegister(m.attempts, m.retries, m.skips)
	for id, b := range breakers {
		reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name:        "tollgate_breaker_state",
			Help:        "Circuit breaker state: 0 closed, 1 open, 2 half-open.",
			ConstLabels: prometheus.Labels{"provider": id},
		}, func() float64 { return float64(b.State()) }))
	}
	return m
}

func (m *metrics) attempt(provider, result string) {
	if m != nil {
		m.attempts.WithLabelValues(provider, result).Inc()
	}
}

func (m *metrics) retry(provider string) {
	if m != nil {
		m.retries.WithLabelValues(provider).Inc()
	}
}

func (m *metrics) skip(provider string) {
	if m != nil {
		m.skips.WithLabelValues(provider).Inc()
	}
}

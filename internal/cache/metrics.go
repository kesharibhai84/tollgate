package cache

import "github.com/prometheus/client_golang/prometheus"

// Metrics are the cache's metrics. A nil *Metrics records nothing.
type Metrics struct {
	results *prometheus.CounterVec
	errors  *prometheus.CounterVec
	skips   *prometheus.CounterVec
	sim     prometheus.Histogram
}

func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		results: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "tollgate_cache_lookups_total",
			Help: "Cache lookups by result: hit_exact, hit_semantic, miss, uncacheable, embedder_not_allowed."}, []string{"result"}),
		errors: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "tollgate_cache_errors_total",
			Help: "Cache operations that failed and were treated as a miss (decision 38)."}, []string{"op"}),
		skips: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "tollgate_cache_policy_skips_total",
			Help: "Cache entries not served because the policy no longer allows the provider that produced them."}, []string{"cache"}),
		sim: prometheus.NewHistogram(prometheus.HistogramOpts{Name: "tollgate_cache_semantic_best_similarity",
			Help:    "Cosine similarity of the best semantic candidate per lookup.",
			Buckets: []float64{0.5, 0.6, 0.7, 0.8, 0.85, 0.9, 0.92, 0.94, 0.96, 0.98, 0.99, 1}}),
	}
	reg.MustRegister(m.results, m.errors, m.skips, m.sim)
	return m
}

func (m *Metrics) result(r string) {
	if m != nil {
		m.results.WithLabelValues(r).Inc()
	}
}

func (m *Metrics) failed(op string) {
	if m != nil {
		m.errors.WithLabelValues(op).Inc()
	}
}

func (m *Metrics) policySkip(k Kind) {
	if m != nil {
		m.skips.WithLabelValues(string(k)).Inc()
	}
}

func (m *Metrics) similarity(s float64) {
	if m != nil {
		m.sim.Observe(s)
	}
}

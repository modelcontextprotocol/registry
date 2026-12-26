package aicatalog

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

type metrics struct {
	duration prometheus.Histogram
	failures prometheus.Counter
}

// New registers per-process metrics. Snapshot gauges observe the last
// successful generation, including when a later refresh has failed.
func New(reg prometheus.Registerer, mode string) *Catalog {
	const namespace = "mcp_registry_ai_catalog"
	r := prometheus.WrapRegistererWith(prometheus.Labels{"mode": mode}, reg)
	m := &metrics{
		duration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: namespace, Name: "refresh_duration_seconds",
			Help:    "Duration of local builds, publisher attempts or reader polls.",
			Buckets: []float64{.01, .05, .1, .5, 1, 2.5, 5, 10, 30, 60},
		}),
		failures: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace, Name: "refresh_failures_total", Help: "Failed catalog refresh attempts.",
		}),
	}
	c := &Catalog{metrics: m}
	r.MustRegister(m.duration, m.failures)
	gauge := func(name, help string, get func(*snapshot) float64) {
		r.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{Namespace: namespace, Name: name, Help: help}, func() float64 {
			if s := c.current.Load(); s != nil {
				return get(s)
			}
			return 0
		}))
	}
	gauge("snapshot_timestamp_seconds", "Snapshot creation time in Unix seconds, zero until available.", func(s *snapshot) float64 { return float64(s.builtAt.Unix()) })
	gauge("snapshot_age_seconds", "Age of the installed snapshot in seconds.", func(s *snapshot) float64 { return max(0, time.Since(s.builtAt).Seconds()) })
	gauge("entries", "Server cards in the installed snapshot.", func(s *snapshot) float64 { return float64(s.entries) })
	gauge("snapshot_bytes", "Uncompressed catalog bytes.", func(s *snapshot) float64 { return float64(len(s.plain.body)) })
	gauge("gzip_bytes", "Compressed catalog bytes.", func(s *snapshot) float64 { return float64(len(s.gzipped.body)) })
	return c
}

func (m *metrics) observe(elapsed time.Duration, err error) {
	m.duration.Observe(elapsed.Seconds())
	if err != nil {
		m.failures.Inc()
	}
}

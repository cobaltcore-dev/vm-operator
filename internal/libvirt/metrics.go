// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

const metricPrefix = "vm_operator_libvirt_"

// Reconcile outcome label values.
const (
	outcomeNoop   = "noop"
	outcomeSynced = "synced"
	outcomeError  = "error"
)

// Metrics bundles the Prometheus instruments for the libvirt controller.
// All recording methods are nil-safe so controllers can be constructed without
// metrics in unit tests.
type Metrics struct {
	reconcileTotal    *prometheus.CounterVec
	reconcileDuration *prometheus.HistogramVec
}

var _ prometheus.Collector = (*Metrics)(nil)

// NewMetrics constructs the libvirt controller instruments.
func NewMetrics() *Metrics {
	return &Metrics{
		reconcileTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: metricPrefix + "reconcile_total",
			Help: "Total number of LibvirtDomain reconciles by outcome.",
		}, []string{"outcome"}),
		reconcileDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    metricPrefix + "reconcile_duration_seconds",
			Help:    "Duration of LibvirtDomain reconciles in seconds, by outcome.",
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
		}, []string{"outcome"}),
	}
}

// Describe implements prometheus.Collector.
func (m *Metrics) Describe(ch chan<- *prometheus.Desc) {
	m.reconcileTotal.Describe(ch)
	m.reconcileDuration.Describe(ch)
}

// Collect implements prometheus.Collector.
func (m *Metrics) Collect(ch chan<- prometheus.Metric) {
	m.reconcileTotal.Collect(ch)
	m.reconcileDuration.Collect(ch)
}

func (m *Metrics) observeReconcile(outcome string, start time.Time) {
	if m == nil {
		return
	}
	m.reconcileTotal.WithLabelValues(outcome).Inc()
	m.reconcileDuration.WithLabelValues(outcome).Observe(time.Since(start).Seconds())
}

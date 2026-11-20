package controller

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	previewv1 "github.com/EsmeAbha/k8s-preview-environments-operator/api/v1alpha1"
)

// Custom metrics. controller-runtime already exports reconcile counts, errors, durations and
// work-queue depth (controller_runtime_*, workqueue_*) on the same endpoint.

// provisioningSeconds is the time from the operator first seeing a SHA to that SHA serving.
// It is the number a developer feels: "how long after I push is my preview up?"
var provisioningSeconds = prometheus.NewHistogram(prometheus.HistogramOpts{
	Name:    "preview_provisioning_duration_seconds",
	Help:    "Time from a new git SHA being seen to its Deployment being available.",
	Buckets: []float64{5, 15, 30, 60, 120, 300, 600, 1200},
})

func init() {
	metrics.Registry.MustRegister(provisioningSeconds)
}

// AllPhases is every phase, so the gauge reports zeros instead of missing series.
var AllPhases = []previewv1.Phase{
	previewv1.PhasePending, previewv1.PhaseProvisioning, previewv1.PhaseReady,
	previewv1.PhaseFailed, previewv1.PhaseExpired, previewv1.PhaseDeleting,
}

// PhaseCollector exports preview_environments{phase}. It counts at scrape time from the
// manager's cache instead of keeping a gauge up to date in Reconcile, so the number can't
// drift if a reconcile is missed or an object is deleted while the operator is down.
type PhaseCollector struct {
	Reader client.Reader // the manager's cached client: listing costs no API call
	desc   *prometheus.Desc
}

// NewPhaseCollector returns a collector that lists PreviewEnvironments with r.
func NewPhaseCollector(r client.Reader) *PhaseCollector {
	return &PhaseCollector{
		Reader: r,
		desc: prometheus.NewDesc("preview_environments",
			"Number of PreviewEnvironments by phase.", []string{"phase"}, nil),
	}
}

// Describe implements prometheus.Collector.
func (c *PhaseCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }

// Collect implements prometheus.Collector.
func (c *PhaseCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var list previewv1.PreviewEnvironmentList
	if err := c.Reader.List(ctx, &list); err != nil {
		ch <- prometheus.NewInvalidMetric(c.desc, err)
		return
	}
	for phase, n := range CountByPhase(list.Items) {
		ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, float64(n), string(phase))
	}
}

// CountByPhase counts environments per phase. An object with no status yet counts as Pending.
func CountByPhase(items []previewv1.PreviewEnvironment) map[previewv1.Phase]int {
	counts := make(map[previewv1.Phase]int, len(AllPhases))
	for _, p := range AllPhases {
		counts[p] = 0
	}
	for i := range items {
		p := items[i].Status.Phase
		if p == "" {
			p = previewv1.PhasePending
		}
		counts[p]++
	}
	return counts
}

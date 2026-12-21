// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package nova

import (
	"context"
	"time"

	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/flavors"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/migrations"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
	"github.com/prometheus/client_golang/prometheus"
)

// metricPrefix is the common prefix for every metric this package emits. It
// matches the prefix the rest of vm-operator uses (see the cortex
// multicluster monitor wired up in cmd/main.go) so all project metrics share a
// namespace.
const metricPrefix = "vm_operator_nova_"

// Reconcile outcome label values recorded on reconcile_total /
// reconcile_duration_seconds.
const (
	outcomeSynced  = "synced"  // existing resource synced to a live server
	outcomeCreated = "created" // resource created from a server Nova knows
	outcomeGone    = "gone"    // server gone from nova; last-known state retained
	outcomeNoop    = "noop"    // neither side had the server; nothing to do
	outcomeError   = "error"   // reconcile returned an error
)

// Nova API request label values recorded on api_requests_total /
// api_request_duration_seconds.
const (
	apiMethodFetchServers      = "fetch_servers"
	apiMethodFetchServer       = "fetch_server"
	apiMethodFetchFlavor       = "fetch_flavor"
	apiMethodFetchFlavorByName = "fetch_flavor_by_name"
	apiMethodFetchFlavors      = "fetch_flavors"

	apiMethodLiveMigrateServer = "live_migrate_server"
	apiMethodMigrateServer     = "migrate_server"
	apiMethodEvacuateServer    = "evacuate_server"
	apiMethodConfirmResize     = "confirm_resize"
	apiMethodListMigrations    = "list_migrations"

	apiOutcomeSuccess  = "success"
	apiOutcomeNotFound = "notfound" // FetchServer: Nova has no such server
	apiOutcomeError    = "error"
)

// Metrics bundles the Prometheus instruments the nova controllers and the
// metered OpenStack client record into. It is created once with NewMetrics,
// injected into the controllers (and the metered OpenStack client), and
// registered once with the controller-runtime metrics Registry from main.
//
// Metrics implements prometheus.Collector so the whole set registers with a
// single MustRegister call, mirroring the cortex multiclusterMonitor already
// wired up in cmd/main.go.
//
// Every recording method is nil-safe: a nil *Metrics records nothing, so the
// controllers (and the decorator) can be constructed without metrics, as the
// unit tests do.
type Metrics struct {
	reconcileTotal     *prometheus.CounterVec
	reconcileDuration  *prometheus.HistogramVec
	pollDuration       *prometheus.HistogramVec
	pollErrorsTotal    *prometheus.CounterVec
	servers            prometheus.Gauge
	managedVMs         prometheus.Gauge
	lastPollEnqueued   prometheus.Gauge
	apiRequestsTotal   *prometheus.CounterVec
	apiRequestDuration *prometheus.HistogramVec
	pruneTotal         *prometheus.CounterVec

	migrationReconcileTotal *prometheus.CounterVec
	migrationResultTotal    *prometheus.CounterVec
	migrationAdoptTotal     *prometheus.CounterVec
	migrationSyncDuration   *prometheus.HistogramVec
	migrationPruneTotal     *prometheus.CounterVec
}

// Compile-time assertion that *Metrics is a Collector.
var _ prometheus.Collector = (*Metrics)(nil)

// NewMetrics constructs the full set of nova instruments. The returned value is
// registered as a single Collector (see cmd/main.go); it does not self-register.
func NewMetrics() *Metrics {
	return &Metrics{
		reconcileTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: metricPrefix + "reconcile_total",
			Help: "Total number of nova VirtualMachine reconciles by outcome.",
		}, []string{"outcome"}),
		reconcileDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    metricPrefix + "reconcile_duration_seconds",
			Help:    "Duration of nova VirtualMachine reconciles in seconds, by outcome.",
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
		}, []string{"outcome"}),
		pollDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    metricPrefix + "poll_duration_seconds",
			Help:    "Duration of a nova poll loop iteration in seconds, by result.",
			Buckets: []float64{0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60},
		}, []string{"result"}),
		pollErrorsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: metricPrefix + "poll_errors_total",
			Help: "Total number of nova poll loop failures by stage.",
		}, []string{"stage"}),
		servers: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: metricPrefix + "servers",
			Help: "Number of nova servers returned by the most recent successful poll.",
		}),
		managedVMs: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: metricPrefix + "managed_vms",
			Help: "Number of VirtualMachine resources observed by the most recent successful poll.",
		}),
		lastPollEnqueued: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: metricPrefix + "last_poll_enqueued",
			Help: "Number of uuids the most recent successful poll enqueued for reconciliation.",
		}),
		apiRequestsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: metricPrefix + "api_requests_total",
			Help: "Total number of Nova API requests by method and outcome.",
		}, []string{"method", "outcome"}),
		apiRequestDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    metricPrefix + "api_request_duration_seconds",
			Help:    "Duration of Nova API requests in seconds, by method.",
			Buckets: []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
		}, []string{"method"}),
		pruneTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: metricPrefix + "prune_total",
			Help: "Total number of VirtualMachine prunes by the cleanup controller, by outcome.",
		}, []string{"outcome"}),
		migrationReconcileTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: metricPrefix + "migration_reconcile_total",
			Help: "Total number of VirtualMachineMigration reconciles by outcome.",
		}, []string{"outcome"}),
		migrationResultTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: metricPrefix + "migration_result_total",
			Help: "Total number of VirtualMachineMigrations reaching a terminal state, by type, result and reason.",
		}, []string{"type", "result", "reason"}),
		migrationAdoptTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: metricPrefix + "migration_adopt_total",
			Help: "Total number of Nova migrations adopted as VirtualMachineMigrations, by outcome.",
		}, []string{"outcome"}),
		migrationSyncDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    metricPrefix + "migration_sync_duration_seconds",
			Help:    "Duration of a Nova migration sync loop iteration in seconds, by result.",
			Buckets: []float64{0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60},
		}, []string{"result"}),
		migrationPruneTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: metricPrefix + "migration_prune_total",
			Help: "Total number of VirtualMachineMigration prunes by the migration garbage collector, by outcome.",
		}, []string{"outcome"}),
	}
}

// collectors returns every instrument so Describe/Collect can forward to them.
func (m *Metrics) collectors() []prometheus.Collector {
	return []prometheus.Collector{
		m.reconcileTotal, m.reconcileDuration,
		m.pollDuration, m.pollErrorsTotal,
		m.servers, m.managedVMs, m.lastPollEnqueued,
		m.apiRequestsTotal, m.apiRequestDuration,
		m.pruneTotal,
		m.migrationReconcileTotal, m.migrationResultTotal, m.migrationAdoptTotal,
		m.migrationSyncDuration, m.migrationPruneTotal,
	}
}

// Describe implements prometheus.Collector.
func (m *Metrics) Describe(ch chan<- *prometheus.Desc) {
	for _, c := range m.collectors() {
		c.Describe(ch)
	}
}

// Collect implements prometheus.Collector.
func (m *Metrics) Collect(ch chan<- prometheus.Metric) {
	for _, c := range m.collectors() {
		c.Collect(ch)
	}
}

// observeReconcile records the outcome and duration of a single reconcile.
func (m *Metrics) observeReconcile(outcome string, start time.Time) {
	if m == nil {
		return
	}
	m.reconcileTotal.WithLabelValues(outcome).Inc()
	m.reconcileDuration.WithLabelValues(outcome).Observe(time.Since(start).Seconds())
}

// observePoll records the duration of a poll iteration under the given result
// ("success" or "error").
func (m *Metrics) observePoll(result string, start time.Time) {
	if m == nil {
		return
	}
	m.pollDuration.WithLabelValues(result).Observe(time.Since(start).Seconds())
}

// recordPollError counts a poll failure at the given stage.
func (m *Metrics) recordPollError(stage string) {
	if m == nil {
		return
	}
	m.pollErrorsTotal.WithLabelValues(stage).Inc()
}

// setPollGauges records the fleet-size snapshot from a successful poll.
func (m *Metrics) setPollGauges(servers, managedVMs, enqueued int) {
	if m == nil {
		return
	}
	m.servers.Set(float64(servers))
	m.managedVMs.Set(float64(managedVMs))
	m.lastPollEnqueued.Set(float64(enqueued))
}

// observeAPIRequest records the outcome and duration of a single Nova API call.
func (m *Metrics) observeAPIRequest(method, outcome string, start time.Time) {
	if m == nil {
		return
	}
	m.apiRequestsTotal.WithLabelValues(method, outcome).Inc()
	m.apiRequestDuration.WithLabelValues(method).Observe(time.Since(start).Seconds())
}

// recordPrune counts a prune attempt by the cleanup controller.
func (m *Metrics) recordPrune(outcome string) {
	if m == nil {
		return
	}
	m.pruneTotal.WithLabelValues(outcome).Inc()
}

// observeMigrationReconcile counts a single migration reconcile by outcome.
func (m *Metrics) observeMigrationReconcile(outcome string) {
	if m == nil {
		return
	}
	m.migrationReconcileTotal.WithLabelValues(outcome).Inc()
}

// recordMigrationResult counts a migration reaching a terminal state.
func (m *Metrics) recordMigrationResult(migrationType, result, reason string) {
	if m == nil {
		return
	}
	m.migrationResultTotal.WithLabelValues(migrationType, result, reason).Inc()
}

// recordMigrationAdopt counts an adoption attempt by the migration sync loop.
func (m *Metrics) recordMigrationAdopt(outcome string) {
	if m == nil {
		return
	}
	m.migrationAdoptTotal.WithLabelValues(outcome).Inc()
}

// observeMigrationSync records the duration of a migration sync iteration.
func (m *Metrics) observeMigrationSync(result string, start time.Time) {
	if m == nil {
		return
	}
	m.migrationSyncDuration.WithLabelValues(result).Observe(time.Since(start).Seconds())
}

// recordMigrationPrune counts a prune attempt by the migration garbage collector.
func (m *Metrics) recordMigrationPrune(outcome string) {
	if m == nil {
		return
	}
	m.migrationPruneTotal.WithLabelValues(outcome).Inc()
}

// meteredOpenStackClient wraps an OpenStackClient and records request count,
// latency, and outcome around each Nova call. The gophercloud layer in
// client.go stays metrics-free; main wraps the real client with this so all
// Nova traffic is instrumented in one place.
type meteredOpenStackClient struct {
	delegate OpenStackClient
	metrics  *Metrics
}

// Compile-time assertion that the decorator satisfies the interface.
var _ OpenStackClient = (*meteredOpenStackClient)(nil)

// NewMeteredOpenStackClient wraps delegate so its calls are instrumented into
// m. A nil m yields a transparent (no-op metrics) wrapper.
func NewMeteredOpenStackClient(delegate OpenStackClient, m *Metrics) OpenStackClient {
	return &meteredOpenStackClient{delegate: delegate, metrics: m}
}

// FetchServers records the bulk-list call around the delegate.
func (c *meteredOpenStackClient) FetchServers(ctx context.Context) ([]servers.Server, error) {
	start := time.Now()
	out, err := c.delegate.FetchServers(ctx)
	outcome := apiOutcomeSuccess
	if err != nil {
		outcome = apiOutcomeError
	}
	c.metrics.observeAPIRequest(apiMethodFetchServers, outcome, start)
	return out, err
}

// FetchServer records the per-server get around the delegate, distinguishing a
// not-found (server gone) from a genuine error.
func (c *meteredOpenStackClient) FetchServer(ctx context.Context, uuid string) (*servers.Server, bool, error) {
	start := time.Now()
	server, found, err := c.delegate.FetchServer(ctx, uuid)
	outcome := apiOutcomeSuccess
	switch {
	case err != nil:
		outcome = apiOutcomeError
	case !found:
		outcome = apiOutcomeNotFound
	}
	c.metrics.observeAPIRequest(apiMethodFetchServer, outcome, start)
	return server, found, err
}

// FetchFlavor records the flavor get around the delegate.
func (c *meteredOpenStackClient) FetchFlavor(ctx context.Context, id string) (*flavors.Flavor, error) {
	start := time.Now()
	flavor, err := c.delegate.FetchFlavor(ctx, id)
	outcome := apiOutcomeSuccess
	if err != nil {
		outcome = apiOutcomeError
	}
	c.metrics.observeAPIRequest(apiMethodFetchFlavor, outcome, start)
	return flavor, err
}

// FetchFlavorByName records the flavor lookup by name around the delegate.
func (c *meteredOpenStackClient) FetchFlavorByName(ctx context.Context, name string) (*flavors.Flavor, error) {
	start := time.Now()
	flavor, err := c.delegate.FetchFlavorByName(ctx, name)
	outcome := apiOutcomeSuccess
	switch {
	case err != nil:
		outcome = apiOutcomeError
	case flavor == nil:
		outcome = apiOutcomeNotFound
	}
	c.metrics.observeAPIRequest(apiMethodFetchFlavorByName, outcome, start)
	return flavor, err
}

// FetchFlavors records the flavor list around the delegate.
func (c *meteredOpenStackClient) FetchFlavors(ctx context.Context) (map[string]*flavors.Flavor, error) {
	start := time.Now()
	out, err := c.delegate.FetchFlavors(ctx)
	outcome := apiOutcomeSuccess
	if err != nil {
		outcome = apiOutcomeError
	}
	c.metrics.observeAPIRequest(apiMethodFetchFlavors, outcome, start)
	return out, err
}

// observeAction records a call that only returns an error.
func (c *meteredOpenStackClient) observeAction(method string, start time.Time, err error) error {
	outcome := apiOutcomeSuccess
	if err != nil {
		outcome = apiOutcomeError
	}
	c.metrics.observeAPIRequest(method, outcome, start)
	return err
}

// LiveMigrateServer records the live migration request around the delegate.
func (c *meteredOpenStackClient) LiveMigrateServer(ctx context.Context, uuid string, host *string, blockMigration *bool) error {
	start := time.Now()
	return c.observeAction(apiMethodLiveMigrateServer, start, c.delegate.LiveMigrateServer(ctx, uuid, host, blockMigration))
}

// MigrateServer records the cold migration request around the delegate.
func (c *meteredOpenStackClient) MigrateServer(ctx context.Context, uuid string, host *string) error {
	start := time.Now()
	return c.observeAction(apiMethodMigrateServer, start, c.delegate.MigrateServer(ctx, uuid, host))
}

// EvacuateServer records the evacuation request around the delegate.
func (c *meteredOpenStackClient) EvacuateServer(ctx context.Context, uuid string, host *string) error {
	start := time.Now()
	return c.observeAction(apiMethodEvacuateServer, start, c.delegate.EvacuateServer(ctx, uuid, host))
}

// ConfirmResize records the resize confirmation around the delegate.
func (c *meteredOpenStackClient) ConfirmResize(ctx context.Context, uuid string) error {
	start := time.Now()
	return c.observeAction(apiMethodConfirmResize, start, c.delegate.ConfirmResize(ctx, uuid))
}

// ListMigrations records the migration listing around the delegate.
func (c *meteredOpenStackClient) ListMigrations(ctx context.Context, opts migrations.ListOpts) ([]migrations.Migration, error) {
	start := time.Now()
	out, err := c.delegate.ListMigrations(ctx, opts)
	return out, c.observeAction(apiMethodListMigrations, start, err)
}

// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package nova

import (
	"context"
	"errors"
	"time"

	mcl "github.com/cobaltcore-dev/cortex/pkg/multicluster"
	"github.com/go-logr/logr"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/migrations"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	v1alpha1 "github.com/cobaltcore-dev/vm-operator/api/v1alpha1"
)

// DefaultMigrationSyncInterval is how often MigrationSync lists Nova
// migrations; it is also the --vmm-sync-interval flag default.
const DefaultMigrationSyncInterval = time.Minute

// Default retention of terminal migrations. MigrationSync adopts terminal Nova
// migrations only within this window, and MigrationGarbageCollector prunes them
// once it has passed. They are also the --vmm-succeeded-ttl and
// --vmm-failed-ttl flag defaults.
const (
	DefaultMigrationSucceededTTL = time.Hour
	DefaultMigrationFailedTTL    = 24 * time.Hour
)

// migrationTriggerBuffer bounds the per-VM adoption requests waiting for the
// sync loop; further requests are dropped and left to the periodic sync.
const migrationTriggerBuffer = 128

// Adoption outcome label values recorded on migration_adopt_total.
const (
	adoptOutcomeCreated = "created"
	adoptOutcomeError   = "error"
)

// MigrationSync mirrors Nova migrations started outside this API into
// VirtualMachineMigration resources, so every migration of a VM is visible, the
// one-migration-per-VM rule covers them, and their outcome reaches the VM. It
// periodically lists the Nova migrations changed within the retention window and
// creates a resource (named after the Nova migration uuid, labelled origin=nova)
// for each one that:
//
//   - is a live migration, cold migration or evacuation (resizes are skipped),
//   - is not already tracked by a resource,
//   - belongs to a VM that has a VirtualMachine resource,
//   - belongs to a VM without a migration still waiting for Nova to record its
//     request (that migration will claim the record itself), and
//   - is still relevant: in flight and younger than the migration timeout, or
//     finished within the retention of its outcome (SucceededTTL or FailedTTL).
//     A finished migration therefore stays visible for the same time as one
//     requested through this API, and is never adopted again once the garbage
//     collector pruned it.
//
// TriggerVM requests an immediate adoption pass for a single VM, e.g. when the
// VM's Nova state indicates a migration that no resource tracks yet.
//
// It only creates resources; MigrationController fills in their status and
// tracks them like any other migration.
type MigrationSync struct {
	client.Client

	// OpenStack is the Nova API used to list migrations.
	OpenStack OpenStackClient

	// Interval is how often Nova is listed. Clamped to [MinInterval, ∞); a
	// non-positive value selects DefaultMigrationSyncInterval.
	Interval time.Duration

	// Timeout is the migration timeout; older in-flight Nova migrations are not
	// adopted. A non-positive value selects DefaultMigrationTimeout.
	Timeout time.Duration

	// SucceededTTL and FailedTTL are the retention of succeeded and failed
	// migrations; finished Nova migrations are only adopted within them.
	// Non-positive values select DefaultMigrationSucceededTTL and
	// DefaultMigrationFailedTTL.
	SucceededTTL time.Duration
	FailedTTL    time.Duration

	// Metrics records adoption instrumentation. May be nil (no-op).
	Metrics *Metrics

	// trigger carries VM names to adopt migrations for right away.
	trigger chan string

	// now returns the current time; overridable in tests.
	now func() time.Time
}

func (s *MigrationSync) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *MigrationSync) timeout() time.Duration {
	if s.Timeout <= 0 {
		return DefaultMigrationTimeout
	}
	return s.Timeout
}

func (s *MigrationSync) succeededTTL() time.Duration {
	if s.SucceededTTL <= 0 {
		return DefaultMigrationSucceededTTL
	}
	return s.SucceededTTL
}

func (s *MigrationSync) failedTTL() time.Duration {
	if s.FailedTTL <= 0 {
		return DefaultMigrationFailedTTL
	}
	return s.FailedTTL
}

// window is how far back Nova migrations are relevant for adoption.
func (s *MigrationSync) window() time.Duration {
	return max(s.timeout(), s.succeededTTL(), s.failedTTL())
}

// TriggerVM requests an adoption pass for the migrations of a single VM. It
// never blocks: if the sync loop is busy, the request is left to the next
// periodic sync. It is safe to call on a nil MigrationSync.
func (s *MigrationSync) TriggerVM(vmName string) {
	if s == nil || s.trigger == nil {
		return
	}
	select {
	case s.trigger <- vmName:
	default:
	}
}

// Start runs the sync loop until ctx is cancelled. It implements
// manager.Runnable and requires leader election like the controllers.
func (s *MigrationSync) Start(ctx context.Context) error {
	log := logf.FromContext(ctx).WithName("nova-migration-sync")

	interval := s.Interval
	if interval <= 0 {
		interval = DefaultMigrationSyncInterval
	}
	if interval < MinInterval {
		log.Info("migration sync interval too low, using minimum",
			"configuredInterval", s.Interval, "minInterval", MinInterval)
		interval = MinInterval
	}
	log.Info("starting nova migration sync loop", "interval", interval)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	s.sync(ctx, log, "")
	for {
		select {
		case <-ticker.C:
			s.sync(ctx, log, "")
		case vmName := <-s.trigger:
			s.sync(ctx, log, vmName)
		case <-ctx.Done():
			return nil
		}
	}
}

// sync runs one adoption pass, for all VMs or (if vmName is set) a single one.
// Errors are logged rather than returned so a transient failure does not tear
// down the loop.
func (s *MigrationSync) sync(ctx context.Context, log logr.Logger, vmName string) {
	start := time.Now()
	created, err := s.adopt(ctx, log, vmName)
	if err != nil {
		log.Error(err, "nova migration sync failed", "vm", vmName)
		s.Metrics.observeMigrationSync("error", start)
		return
	}
	s.Metrics.observeMigrationSync("success", start)
	log.V(1).Info("nova migration sync done", "vm", vmName, "adopted", created)
}

// relevant reports whether a Nova migration should be mirrored into a resource.
func (s *MigrationSync) relevant(m *migrations.Migration, t v1alpha1.MigrationType, now time.Time) bool {
	if !m.CreatedAt.IsZero() && now.Sub(m.CreatedAt) > s.window() {
		return false
	}
	completed := m.UpdatedAt
	if completed.IsZero() || completed.After(now) {
		completed = m.CreatedAt
	}
	switch classifyNovaMigration(t, m.Status) {
	case migrationPhaseInProgress, migrationPhaseNeedsConfirm:
		return m.CreatedAt.IsZero() || now.Sub(m.CreatedAt) <= s.timeout()
	case migrationPhaseSucceeded:
		return now.Sub(completed) < s.succeededTTL()
	default:
		return now.Sub(completed) < s.failedTTL()
	}
}

// adopt lists the Nova migrations changed within the retention window (of all
// VMs, or of vmName if set) and creates resources for the ones to adopt,
// returning how many were created.
func (s *MigrationSync) adopt(ctx context.Context, log logr.Logger, vmName string) (int, error) {
	now := s.clock()
	since := now.Add(-s.window())
	opts := migrations.ListOpts{ChangesSince: &since}
	if vmName != "" {
		opts.InstanceID = &vmName
	}
	records, err := s.OpenStack.ListMigrations(ctx, opts)
	if err != nil {
		return 0, err
	}
	if len(records) == 0 {
		log.V(1).Info("nova returned no migrations", "vm", vmName, "changesSince", since)
		return 0, nil
	}

	vmms, err := listMigrations(ctx, s.Client)
	if err != nil {
		return 0, err
	}
	claimed := make(map[string]struct{}, len(vmms))
	requesting := map[string]struct{}{}
	for i := range vmms {
		if uuid := migrationNovaUUID(&vmms[i]); uuid != "" {
			claimed[uuid] = struct{}{}
		}
		cond := meta.FindStatusCondition(vmms[i].Status.Conditions, v1alpha1.VMMConditionTypeInitiated)
		if cond != nil && cond.Status == metav1.ConditionUnknown && !vmms[i].IsTerminal() {
			requesting[vmms[i].Spec.VirtualMachineName] = struct{}{}
		}
	}

	created := 0
	// skipped counts the records not adopted, by reason, for the summary below.
	var unmanaged, alreadyClaimed, vmRequesting, irrelevant, noVM, createFailed int
	defer func() {
		log.V(1).Info("nova migration adoption summary", "vm", vmName, "changesSince", since,
			"records", len(records), "adopted", created, "unmanagedType", unmanaged,
			"alreadyClaimed", alreadyClaimed, "vmRequesting", vmRequesting,
			"notRelevant", irrelevant, "noVirtualMachine", noVM, "createFailed", createFailed)
	}()
	for i := range records {
		m := &records[i]
		t, managed := migrationTypeFromNova(m.MigrationType)
		if !managed || m.UUID == "" {
			unmanaged++
			continue
		}
		if _, ok := claimed[m.UUID]; ok {
			alreadyClaimed++
			continue
		}
		if _, ok := requesting[m.InstanceID]; ok {
			vmRequesting++
			continue
		}
		if !s.relevant(m, t, now) {
			irrelevant++
			continue
		}
		var vm v1alpha1.VirtualMachine
		if err := s.Get(ctx, client.ObjectKey{Name: m.InstanceID}, &vm); err != nil {
			if apierrors.IsNotFound(err) {
				noVM++
				continue // Not a VM managed by this operator (yet).
			}
			return created, err
		}
		vmm := adoptedMigration(m, t, &vm)
		if err := s.Create(ctx, vmm); err != nil {
			if apierrors.IsAlreadyExists(err) || mcl.IsDuplicateError(err) {
				alreadyClaimed++
				continue
			}
			createFailed++
			s.Metrics.recordMigrationAdopt(adoptOutcomeError)
			log.Error(err, "could not adopt nova migration", "uuid", m.UUID, "vm", m.InstanceID)
			continue
		}
		claimed[m.UUID] = struct{}{}
		s.Metrics.recordMigrationAdopt(adoptOutcomeCreated)
		log.Info("adopted nova migration", "uuid", m.UUID, "vm", m.InstanceID, "type", t, "status", m.Status)
		created++
	}
	return created, nil
}

// SetupWithManager registers the sync loop with the manager.
func (s *MigrationSync) SetupWithManager(mgr manager.Manager) error {
	if mgr == nil {
		return errors.New("nil manager")
	}
	if s.trigger == nil {
		s.trigger = make(chan string, migrationTriggerBuffer)
	}
	return mgr.Add(s)
}

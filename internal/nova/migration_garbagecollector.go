// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package nova

import (
	"context"
	"errors"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/source"

	v1alpha1 "github.com/cobaltcore-dev/vm-operator/api/v1alpha1"
)

// MigrationGarbageCollector prunes VirtualMachineMigrations that reached a
// terminal state. On the first observation of a terminal migration it sets
// Status.DeletionTime to the completion time plus the TTL for its outcome
// (SucceededTTL for succeeded and skipped migrations, FailedTTL for failed
// ones), and deletes the resource once that time passed. MigrationSync uses the
// same TTLs to decide which finished Nova migrations to adopt, so a pruned
// migration is never adopted again.
// Non-terminal migrations are never touched.
//
// Like GarbageCollector, a periodic re-enqueue loop (Start) is the durable
// backstop for deferred prunes whose in-memory RequeueAfter is lost on restart
// or leader-election failover.
type MigrationGarbageCollector struct {
	client.Client
	Scheme *runtime.Scheme

	// SucceededTTL is how long a succeeded or skipped migration is retained.
	// Zero selects DefaultMigrationSucceededTTL.
	SucceededTTL time.Duration

	// FailedTTL is how long a failed migration is retained. Zero selects
	// DefaultMigrationFailedTTL.
	FailedTTL time.Duration

	// Interval is how often the re-enqueue loop lists every migration. Clamped
	// to [MinInterval, ∞); a non-positive value selects DefaultGCInterval.
	Interval time.Duration

	// Metrics records prune instrumentation. May be nil (no-op).
	Metrics *Metrics

	// eventCh carries the names the re-enqueue loop emits; created in
	// SetupWithManager, closed by Start on shutdown.
	eventCh chan event.GenericEvent

	// now returns the current time; overridable in tests.
	now func() time.Time
}

// ttlFor returns the retention for a terminal migration. Skipped migrations
// are no error, so they are retained like succeeded ones.
func (c *MigrationGarbageCollector) ttlFor(vmm *v1alpha1.VirtualMachineMigration) time.Duration {
	if meta.IsStatusConditionTrue(vmm.Status.Conditions, v1alpha1.VMMConditionTypeSucceeded) ||
		meta.IsStatusConditionTrue(vmm.Status.Conditions, v1alpha1.VMMConditionTypeSkipped) {
		if c.SucceededTTL == 0 {
			return DefaultMigrationSucceededTTL
		}
		return c.SucceededTTL
	}
	if c.FailedTTL == 0 {
		return DefaultMigrationFailedTTL
	}
	return c.FailedTTL
}

// Reconcile schedules and performs the deletion of a terminal migration.
func (c *MigrationGarbageCollector) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var vmm v1alpha1.VirtualMachineMigration
	if err := c.Get(ctx, req.NamespacedName, &vmm); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !vmm.DeletionTimestamp.IsZero() || !vmm.IsTerminal() {
		return ctrl.Result{}, nil
	}

	now := time.Now()
	if c.now != nil {
		now = c.now()
	}

	if vmm.Status.DeletionTime == nil {
		completed := now
		if vmm.Status.CompletionTime != nil {
			completed = vmm.Status.CompletionTime.Time
		}
		deleteAt := metav1.NewTime(completed.Add(c.ttlFor(&vmm)))
		base := vmm.DeepCopy()
		vmm.Status.DeletionTime = &deleteAt
		if err := c.Status().Patch(ctx, &vmm, client.MergeFrom(base)); err != nil {
			c.Metrics.recordMigrationPrune(pruneOutcomeError)
			return ctrl.Result{}, err
		}
		log.V(1).Info("scheduled deletion of terminal VirtualMachineMigration", "deletionTime", deleteAt.Time)
		c.Metrics.recordMigrationPrune(pruneOutcomeMarked)
	}

	if remaining := vmm.Status.DeletionTime.Sub(now); remaining > 0 {
		return ctrl.Result{RequeueAfter: remaining}, nil
	}
	log.Info("pruning terminal VirtualMachineMigration: retention elapsed")
	if err := client.IgnoreNotFound(c.Delete(ctx, &vmm)); err != nil {
		c.Metrics.recordMigrationPrune(pruneOutcomeError)
		return ctrl.Result{}, err
	}
	c.Metrics.recordMigrationPrune(pruneOutcomePruned)
	return ctrl.Result{}, nil
}

// Start runs the periodic re-enqueue loop until ctx is cancelled. It
// implements manager.Runnable and is registered in SetupWithManager.
func (c *MigrationGarbageCollector) Start(ctx context.Context) error {
	log := logf.FromContext(ctx).WithName("nova-migration-gc-reenqueue")

	interval := c.Interval
	if interval <= 0 {
		interval = DefaultGCInterval
	}
	if interval < MinInterval {
		log.Info("gc interval too low, using minimum",
			"configuredInterval", c.Interval, "minInterval", MinInterval)
		interval = MinInterval
	}
	log.Info("starting migration garbage-collector re-enqueue loop", "interval", interval)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	defer close(c.eventCh)

	c.enqueueAll(ctx, log)
	for {
		select {
		case <-ticker.C:
			c.enqueueAll(ctx, log)
		case <-ctx.Done():
			return nil
		}
	}
}

// enqueueAll enqueues every terminal migration.
func (c *MigrationGarbageCollector) enqueueAll(ctx context.Context, log logr.Logger) {
	all, err := listMigrations(ctx, c.Client)
	if err != nil {
		log.Error(err, "re-enqueue loop: failed to list VirtualMachineMigrations")
		return
	}
	for i := range all {
		if !all[i].IsTerminal() {
			continue
		}
		evt := event.GenericEvent{Object: &v1alpha1.VirtualMachineMigration{
			ObjectMeta: metav1.ObjectMeta{Name: all[i].Name},
		}}
		select {
		case c.eventCh <- evt:
		case <-ctx.Done():
			return
		}
	}
}

// SetupWithManager wires the re-enqueue loop and a watch that fires when a
// migration is created terminal or becomes terminal. The collector's own
// DeletionTime writes do not change terminality, so they never re-trigger it.
func (c *MigrationGarbageCollector) SetupWithManager(mgr manager.Manager) error {
	if mgr == nil {
		return errors.New("nil manager")
	}
	c.eventCh = make(chan event.GenericEvent)
	if err := mgr.Add(c); err != nil {
		return err
	}
	b, err := watchMigrations(mgr, c.Client, &handler.EnqueueRequestForObject{}, predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return migrationTerminal(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			return !migrationTerminal(e.ObjectOld) && migrationTerminal(e.ObjectNew)
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	})
	if err != nil {
		return err
	}
	return b.
		Named("nova-migration-garbagecollector").
		WatchesRawSource(source.Channel(c.eventCh, &handler.EnqueueRequestForObject{})).
		Complete(c)
}

// migrationTerminal reports whether obj is a terminal VirtualMachineMigration.
func migrationTerminal(obj client.Object) bool {
	vmm, ok := obj.(*v1alpha1.VirtualMachineMigration)
	return ok && vmm.IsTerminal()
}

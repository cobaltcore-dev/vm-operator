// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package nova

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/go-logr/logr"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/flavors"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	v1alpha1 "github.com/cobaltcore-dev/vm-operator/api/v1alpha1"
)

// MinInterval clamps the poll interval to avoid a tight loop that hammers Nova.
const MinInterval = time.Second

// DefaultInterval is the poll interval used when none (or a non-positive one) is
// configured; it is also the --nova-sync-interval flag default (see cmd/main.go).
const DefaultInterval = 5 * time.Minute

// requeueBase and requeueCap bound the exponential backoff Reconcile uses when a
// server is gone from Nova (requeued via RequeueAfter so we notice if it returns,
// until GarbageCollector prunes it). The delay grows ~2x with how long the
// resource has existed, capped at requeueCap so the poll loop stays the backstop
// and the per-item workqueue never grows unbounded.
const (
	requeueBase = 5 * time.Second
	requeueCap  = DefaultInterval
)

// Controller keeps VirtualMachine resources in sync with the Nova servers they
// mirror. A periodic poll loop (Start) decides *which* resources are out of sync
// and enqueues their uuids; Reconcile does the per-resource work, fetching one
// server's state from Nova and writing it onto the resource. The poll loop makes
// no per-server Nova calls — it diffs a single bulk listing.
//
// Reconcile never deletes resources; pruning is GarbageCollector's job. It only
// records Nova's view, including marking the server gone (via the NovaSynced
// condition) while retaining the last-known Nova fields.
//
// RBAC (templated by hand in dist/templates/rbac.yaml):
//   - cobaltcore.cloud/virtualmachines: get;list;watch;create;update;patch;delete
//   - cobaltcore.cloud/virtualmachines/status: get;update;patch
//   - cobaltcore.cloud/virtualmachines/finalizers: update
type Controller struct {
	client.Client
	Scheme *runtime.Scheme

	// OpenStack is the Nova API the poll loop and Reconcile talk to.
	OpenStack OpenStackClient

	// Region (from OS_REGION_NAME) is written to Spec.Region of created VMs.
	Region string

	// Interval is how often the poll loop lists Nova. Clamped to [MinInterval, ∞);
	// a non-positive value falls back to DefaultInterval.
	Interval time.Duration

	// eventCh carries the uuids the poll loop decides to reconcile; created in
	// SetupWithManager, closed by Start on shutdown.
	eventCh chan event.GenericEvent

	// Metrics records reconcile and poll instrumentation. May be nil (no-op).
	Metrics *Metrics

	// WatchMigrations enables deriving the Migrating condition from the
	// VirtualMachineMigration resources of a VM, and reconciling the VM
	// whenever one of them changes its lifecycle state. It requires the
	// VirtualMachineMigration kinds to be served by the client.
	WatchMigrations bool
}

// Reconcile brings a single VirtualMachine in line with Nova's view of the
// server with the same uuid. It fetches the server (and its flavor), converts
// them, and dispatches on whether each side exists:
//
//	           │ in Nova              │ not in Nova
//	───────────┼──────────────────────┼─────────────────────
//	 in k8s    │ unchanged: noop      │ mark gone (retain fields),
//	           │ changed: patch       │ requeue with backoff
//	───────────┼──────────────────────┼─────────────────────
//	 not in k8s│ create (may skip)    │ noop
//
// On success it records NovaSynced=True. A fetch error (also records
// NovaSynced=False) is returned so controller-runtime requeues it with its
// default backoff. An existing resource whose server Nova no longer knows (gone)
// is requeued with exponential backoff via RequeueAfter rather than left to the
// next poll tick. The other outcomes (no managed flavor, no availability zone
// yet, neither side) are plain noops; the poll loop re-enqueues them when their
// state changes.
func (c *Controller) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	start := time.Now()

	// Load the resource (if any) up front: both the gone-server requeue backoff
	// (derived from its age) and the sync paths below need it.
	var vm v1alpha1.VirtualMachine
	getErr := c.Get(ctx, req.NamespacedName, &vm)
	inK8s := getErr == nil
	if getErr != nil && !apierrors.IsNotFound(getErr) {
		c.Metrics.observeReconcile(outcomeError, start)
		return ctrl.Result{}, fmt.Errorf("getting VirtualMachine %s: %w", req.Name, getErr)
	}

	// Exponential backoff for the gone-server requeue (the only RequeueAfter path):
	// the delay grows ~2x with how long the resource has existed, capped at
	// requeueCap so the poll loop stays the backstop and the per-item workqueue
	// never grows unbounded. A gone server is always in k8s, so CreationTimestamp
	// is populated here.
	backoff := requeueBase
	for age := time.Since(vm.CreationTimestamp.Time); backoff < requeueCap && backoff < age; {
		backoff *= 2
	}
	if backoff > requeueCap {
		backoff = requeueCap
	}

	// Fetch the server via GET /servers/{uuid}, not a filtered bulk listing.
	// A fetch error is recorded on the resource and returned so controller-runtime
	// requeues it with its default backoff; a gone server
	// (inNova == false) means Nova no longer knows it (requeued via RequeueAfter —
	// we expect Nova to catch up, or GarbageCollector to prune on its TTL).
	server, inNova, err := c.OpenStack.FetchServer(ctx, req.Name)
	if err != nil {
		err = fmt.Errorf("fetching nova server %s: %w", req.Name, err)
		// Best-effort: record NovaSynced=False on the resource if it exists.
		if inK8s {
			base := vm.DeepCopy()
			meta.SetStatusCondition(&vm.Status.Conditions, metav1.Condition{
				Type:    v1alpha1.ConditionTypeNovaSynced,
				Status:  metav1.ConditionFalse,
				Reason:  v1alpha1.ConditionReasonNovaSyncedFailed,
				Message: err.Error(),
			})
			if perr := c.Status().Patch(ctx, &vm, client.MergeFrom(base)); perr != nil {
				log.Error(perr, "could not record nova sync failure on resource", "name", req.Name)
			}
		}
		c.Metrics.observeReconcile(outcomeError, start)
		return ctrl.Result{}, err
	}

	log.V(1).Info("reconciling nova server", "name", req.Name, "inNova", inNova, "inK8s", inK8s)

	// Case: neither side has it — nothing to do.
	if !inK8s && !inNova {
		c.Metrics.observeReconcile(outcomeNoop, start)
		return ctrl.Result{}, nil
	}

	// Convert a server in Nova to the VirtualMachine it maps onto. Every server
	// must have a findable, managed flavor; if the id is absent or its hypervisor
	// type is unmanaged, the server is skipped (a noop, not an error — the next poll
	// re-enqueues if its state changes). A failed flavor fetch, by contrast, is
	// returned for retry (see below). A gone server needs no conversion.
	var conv ConvertedVirtualMachine
	if inNova {
		// Resolve the flavor. Below microversion 2.47 Nova references it by id; from
		// 2.47 on it embeds a copy, whose id (and extra specs, if hidden) are taken
		// from the Nova flavor of the same name. Neither leaves the flavor nil, which
		// convert rejects as unmanaged (an expected skip). A failed flavor fetch is
		// NOT swallowed: it is propagated for retry rather than silently dropped as
		// "no managed flavor".
		var listed *flavors.Flavor
		var ferr error
		switch {
		case serverFlavorID(server) != "":
			listed, ferr = c.OpenStack.FetchFlavor(ctx, serverFlavorID(server))
		case serverFlavorName(server) != "":
			listed, ferr = c.OpenStack.FetchFlavorByName(ctx, serverFlavorName(server))
		default:
			log.V(1).Info("nova server has no flavor id or embedded flavor", "name", req.Name)
		}
		if ferr != nil {
			c.Metrics.observeReconcile(outcomeError, start)
			return ctrl.Result{}, fmt.Errorf("fetching flavor for nova server %s: %w", req.Name, ferr)
		}
		flavor := ResolveFlavor(server, listed)
		// An unresolved flavor stays nil; ConvertToVirtualMachine then returns
		// ErrUnmanagedHypervisorType, skipped as a noop below.
		converted, convErr := ConvertToVirtualMachine(server, flavor, c.Region)
		switch {
		case errors.Is(convErr, ErrUnmanagedHypervisorType):
			log.V(1).Info("skipping: nova server has no managed flavor", "name", req.Name,
				"flavorID", serverFlavorID(server), "flavorName", serverFlavorName(server))
			c.Metrics.observeReconcile(outcomeNoop, start)
			return ctrl.Result{}, nil
		case convErr != nil:
			c.Metrics.observeReconcile(outcomeError, start)
			return ctrl.Result{}, fmt.Errorf("converting nova server %s: %w", req.Name, convErr)
		}
		conv = converted
	}

	// Case: Nova has the server but k8s does not — adopt it, unless it is not yet
	// schedulable (no availability zone), which is a noop rather than a create.
	if !inK8s {
		if conv.Spec.AZ == "" {
			log.V(1).Info("skipping create: nova server has no availability zone yet", "name", req.Name)
			c.Metrics.observeReconcile(outcomeNoop, start)
			return ctrl.Result{}, nil
		}
		created := conv.DeepCopy() // ObjectMeta.Name is already the server uuid.
		if err := c.Create(ctx, created); err != nil {
			if apierrors.IsAlreadyExists(err) {
				c.Metrics.observeReconcile(outcomeNoop, start) // Raced; the next reconcile syncs it.
				return ctrl.Result{}, nil
			}
			c.Metrics.observeReconcile(outcomeError, start)
			return ctrl.Result{}, fmt.Errorf("creating VirtualMachine %s: %w", req.Name, err)
		}
		// Create persists spec + metadata only and clears the status subresource, so
		// re-establish the Nova status (from the conversion) and record it separately.
		created.Status.Nova = &v1alpha1.NovaStatus{
			Status:       conv.Status.Nova.Status,
			Host:         conv.Status.Nova.Host,
			LastSyncTime: new(metav1.Now()),
		}
		meta.SetStatusCondition(&created.Status.Conditions, metav1.Condition{
			Type:    v1alpha1.ConditionTypeNovaSynced,
			Status:  metav1.ConditionTrue,
			Reason:  v1alpha1.ConditionReasonNovaSyncedOK,
			Message: "resource created from nova state",
		})
		if err := c.Status().Update(ctx, created); err != nil {
			c.Metrics.observeReconcile(outcomeError, start)
			return ctrl.Result{}, fmt.Errorf("updating created VirtualMachine %s status: %w", req.Name, err)
		}
		// Adoption is a meaningful, low-frequency transition; log at Info (syncs stay V(1)).
		log.Info("created VirtualMachine from nova", "name", req.Name)
		c.Metrics.observeReconcile(outcomeCreated, start)
		return ctrl.Result{}, nil
	}

	// Case: k8s has the resource — patch Nova's view onto it (inNova), or mark the
	// server gone when Nova no longer knows it. The last-known Nova spec/status is
	// retained in both cases (the gone transition is recorded only via the
	// NovaSynced condition, so operators can still see what the VM was). LastSyncTime,
	// conditions and Status.Host are preserved either way.
	base := vm.DeepCopy()
	reason, message := v1alpha1.ConditionReasonNovaSyncedOK, "resource reflects the current nova state"
	outcome := outcomeSynced
	var requeueAfter time.Duration
	var changed bool
	if inNova {
		changed = conv.HasChanged(&vm)
		conv.PatchInto(&vm)
	} else {
		// The server is gone from Nova. We keep the last-known Nova fields intact;
		// the transition is signalled purely by flipping the NovaSynced condition to
		// ServerGone. So there is no data change here — the write (if any) is driven
		// by the conditionChanged check below, making repeated reconciles of a
		// stably-gone server a no-op.
		changed = false
		reason, message = v1alpha1.ConditionReasonNovaSyncedGone, "nova no longer knows this server; last-known nova state retained"
		outcome = outcomeGone
		// Gone is an expected (non-error) state: requeue with backoff so we notice
		// if Nova brings the server back, until GarbageCollector prunes it.
		requeueAfter = backoff
		log.V(1).Info("requeueing gone server", "name", req.Name, "requeueAfter", requeueAfter)
	}
	meta.SetStatusCondition(&vm.Status.Conditions, metav1.Condition{
		Type:    v1alpha1.ConditionTypeNovaSynced,
		Status:  metav1.ConditionTrue,
		Reason:  reason,
		Message: message,
	})

	// Derive the Migrating condition from the VM's migration resources rather
	// than asking Nova again: Nova migrations reach them through MigrationSync.
	if c.WatchMigrations {
		vmms, err := c.migrationsOf(ctx, vm.Name)
		if err != nil {
			c.Metrics.observeReconcile(outcomeError, start)
			return ctrl.Result{}, err
		}
		current := meta.FindStatusCondition(vm.Status.Conditions, v1alpha1.ConditionTypeMigrating)
		if cond := migratingCondition(current, vmms); cond != nil {
			meta.SetStatusCondition(&vm.Status.Conditions, *cond)
		}
	}

	// Skip the write when nothing meaningful changed: neither the Nova fields nor
	// the conditions this controller owns (ignoring the timestamp
	// SetStatusCondition only bumps on a real change).
	conditionChanged := false
	for _, t := range []string{v1alpha1.ConditionTypeNovaSynced, v1alpha1.ConditionTypeMigrating} {
		oldCond := meta.FindStatusCondition(base.Status.Conditions, t)
		newCond := meta.FindStatusCondition(vm.Status.Conditions, t)
		conditionChanged = conditionChanged || (oldCond == nil) != (newCond == nil) ||
			(oldCond != nil && newCond != nil &&
				(oldCond.Status != newCond.Status || oldCond.Reason != newCond.Reason || oldCond.Message != newCond.Message))
	}
	if !changed && !conditionChanged {
		c.Metrics.observeReconcile(outcome, start)
		return ctrl.Result{RequeueAfter: requeueAfter}, nil
	}
	if vm.Status.Nova == nil {
		vm.Status.Nova = &v1alpha1.NovaStatus{}
	}
	vm.Status.Nova.LastSyncTime = new(metav1.Now())

	// Spec and status are separate subresources, patched independently; the spec
	// patch goes first because it advances the resourceVersion the status patch
	// then builds on.
	desiredStatus := vm.Status
	if !equality.Semantic.DeepEqual(base.Spec, vm.Spec) {
		if err := c.Patch(ctx, &vm, client.MergeFrom(base)); err != nil {
			c.Metrics.observeReconcile(outcomeError, start)
			return ctrl.Result{}, fmt.Errorf("patching VirtualMachine %s spec: %w", req.Name, err)
		}
		// The spec patch replaced vm (incl. status) with the stored object; restore ours.
		vm.Status = desiredStatus
	}
	statusBase := base.DeepCopy()
	statusBase.ObjectMeta = vm.ObjectMeta // match the current resourceVersion
	if err := c.Status().Patch(ctx, &vm, client.MergeFrom(statusBase)); err != nil {
		c.Metrics.observeReconcile(outcomeError, start)
		return ctrl.Result{}, fmt.Errorf("patching VirtualMachine %s status: %w", req.Name, err)
	}
	log.V(1).Info("synced VirtualMachine with nova", "name", req.Name, "serverFound", inNova)
	c.Metrics.observeReconcile(outcome, start)
	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

// migrationsOf returns the VirtualMachineMigrations of the named VM.
func (c *Controller) migrationsOf(ctx context.Context, vmName string) ([]v1alpha1.VirtualMachineMigration, error) {
	all, err := listMigrations(ctx, c.Client)
	if err != nil {
		return nil, err
	}
	var out []v1alpha1.VirtualMachineMigration
	for i := range all {
		if all[i].Spec.VirtualMachineName == vmName {
			out = append(out, all[i])
		}
	}
	return out, nil
}

// interval returns the poll interval: Interval clamped to [MinInterval, ∞), or
// DefaultInterval if it is not positive.
func (c *Controller) interval() time.Duration {
	switch {
	case c.Interval <= 0:
		return DefaultInterval
	case c.Interval < MinInterval:
		return MinInterval
	default:
		return c.Interval
	}
}

// Start runs the periodic poll loop until ctx is cancelled. It implements
// manager.Runnable so the manager owns its lifecycle; it is registered via
// mgr.Add in SetupWithManager.
func (c *Controller) Start(ctx context.Context) error {
	log := logf.FromContext(ctx).WithName("nova-poll")

	interval := c.interval()
	if interval != c.Interval && c.Interval > 0 {
		log.Info("poll interval too low, using minimum",
			"configuredInterval", c.Interval, "minInterval", MinInterval)
	}

	log.Info("starting nova poll loop", "interval", interval)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	defer close(c.eventCh)

	// Poll once immediately so we don't idle for a full interval on startup.
	c.poll(ctx, log)
	for {
		select {
		case <-ticker.C:
			c.poll(ctx, log)
		case <-ctx.Done():
			return nil
		}
	}
}

// poll converts every managed Nova server, diffs each against its k8s
// counterpart, and enqueues the uuids that need reconciling: a managed server
// with no CRD (create), a CRD whose fields differ (sync), or a CRD whose server
// is gone but still carries Nova fields (clear). It makes no per-server Nova
// calls — that is Reconcile's job — and logs errors rather than returning them so
// a transient failure does not tear down the loop.
func (c *Controller) poll(ctx context.Context, log logr.Logger) {
	start := time.Now()

	novaServers, err := c.OpenStack.FetchServers(ctx)
	if err != nil {
		log.Error(err, "failed to list servers from nova")
		c.Metrics.recordPollError("fetch_servers")
		c.Metrics.observePoll("error", start)
		return
	}
	flavorsByID, err := c.OpenStack.FetchFlavors(ctx)
	if err != nil {
		log.Error(err, "failed to list flavors from nova")
		c.Metrics.recordPollError("fetch_flavors")
		c.Metrics.observePoll("error", start)
		return
	}
	flavorIx := NewFlavorIndex(flavorsByID)
	var vmList v1alpha1.VirtualMachineList
	if err := c.List(ctx, &vmList); err != nil {
		log.Error(err, "failed to list VirtualMachines")
		c.Metrics.recordPollError("list_vms")
		c.Metrics.observePoll("error", start)
		return
	}

	// Convert every server, keeping the managed ones (qemu/ch) keyed by uuid. An
	// unmanaged hypervisor type is the expected skip; any other conversion error is
	// unexpected, so log it (the server is still skipped) rather than swallow it.
	managed := make(map[string]ConvertedVirtualMachine, len(novaServers))
	for i := range novaServers {
		conv, err := ConvertToVirtualMachine(&novaServers[i], ResolveFlavor(&novaServers[i], flavorIx.Lookup(&novaServers[i])), c.Region)
		switch {
		case errors.Is(err, ErrUnmanagedHypervisorType):
			continue
		case err != nil:
			log.Error(err, "skipping nova server: unexpected conversion error", "name", novaServers[i].ID)
			continue
		}
		managed[novaServers[i].ID] = conv
	}

	// A CRD with no managed server needs reconciling regardless (freshly created in
	// k8s, or vanished from Nova and awaiting a clear); otherwise enqueue only when
	// its server differs. Then add managed servers that have no CRD yet.
	hasVM := make(map[string]struct{}, len(vmList.Items))
	var uuids []string
	for i := range vmList.Items {
		vm := &vmList.Items[i]
		hasVM[vm.Name] = struct{}{}
		if conv, inNova := managed[vm.Name]; !inNova || conv.HasChanged(vm) {
			uuids = append(uuids, vm.Name)
		}
	}
	for uuid := range managed {
		if _, ok := hasVM[uuid]; !ok {
			uuids = append(uuids, uuid)
		}
	}
	sort.Strings(uuids)

	// Record gauges + duration now: the fallible work is done, and the enqueue
	// loop below can return early on ctx cancellation.
	c.Metrics.setPollGauges(len(managed), len(vmList.Items), len(uuids))
	c.Metrics.observePoll("success", start)
	log.V(1).Info("computed reconcile set",
		"servers", len(novaServers), "managedServers", len(managed),
		"vms", len(vmList.Items), "toReconcile", len(uuids))

	for _, uuid := range uuids {
		// The CRD is named after the server uuid, so EnqueueRequestForObject turns
		// this event into the right reconcile request.
		evt := event.GenericEvent{Object: &v1alpha1.VirtualMachine{
			ObjectMeta: metav1.ObjectMeta{Name: uuid},
		}}
		select {
		case c.eventCh <- evt:
		case <-ctx.Done():
			return
		}
	}
}

// SetupWithManager wires the periodic poll loop into the manager and registers
// the reconciler to consume the uuids it enqueues.
//
// Two event sources feed the one reconciler:
//   - the eventCh raw source fed by the poll loop (the bulk-diff driver);
//   - a watch on VirtualMachine objects (in every cluster serving them),
//     predicated to fire for resources without Nova information yet, newly
//     created resources, and Cortex spec changes (see vmPredicate). This picks
//     such resources up promptly instead of waiting for the next poll tick,
//     while the reconciler's own writes never re-trigger the watch.
//
// With WatchMigrations, a third source watches VirtualMachineMigrations (in
// every cluster serving them) and reconciles their VM whenever a migration is
// created, deleted, or changes its lifecycle state. The reconcile fetches the
// server fresh from Nova and derives the Migrating condition. Progress-only
// writes on migrations are ignored, and this controller never writes
// migrations, so the two controllers do not trigger each other in a loop.
//
// All sources enqueue the same request key per uuid, so the workqueue coalesces
// duplicates. Watch-driven pruning of the CRD is handled by GarbageCollector.
func (c *Controller) SetupWithManager(mgr manager.Manager) error {
	if mgr == nil {
		return errors.New("nil manager")
	}

	c.eventCh = make(chan event.GenericEvent)
	src := source.Channel(c.eventCh, &handler.EnqueueRequestForObject{})

	// Register the poll loop so the manager starts and stops it alongside the
	// controller.
	if err := mgr.Add(c); err != nil {
		return err
	}

	b := ctrl.NewControllerManagedBy(mgr)
	if c.WatchMigrations {
		var err error
		b, err = watchAcrossClusters(b, c.Client, &v1alpha1.VirtualMachineMigration{},
			handler.EnqueueRequestsFromMapFunc(migrationToVM), migrationLifecyclePredicate())
		if err != nil {
			return err
		}
	}
	b, err := watchAcrossClusters(b, c.Client, &v1alpha1.VirtualMachine{},
		&handler.EnqueueRequestForObject{}, c.vmPredicate())
	if err != nil {
		return err
	}
	return b.
		Named("nova").
		WatchesRawSource(src).
		Complete(c)
}

// vmPredicate selects the VirtualMachine events that warrant a fresh Nova fetch
// ahead of the next poll:
//
//   - a resource that has never recorded a NovaSynced condition (created or
//     updated without Nova information yet, e.g. a Cortex-created VM awaiting
//     its first sync),
//   - a newly created resource (created within the poll interval; the
//     informers' initial list after a restart reports every resource as
//     created, and refetching the whole fleet from Nova is left to the poll),
//   - a change of the Cortex spec (e.g. a new scheduling intent such as a
//     migration), which this controller never writes itself.
//
// The reconciler's own status and Nova spec writes therefore never re-trigger
// the watch. Delete is GarbageCollector's job; Generic arrives via the raw
// source. The checks are in-memory only, so they cannot block the workqueue.
func (c *Controller) vmPredicate() predicate.Predicate {
	unsynced := func(vm *v1alpha1.VirtualMachine) bool {
		return meta.FindStatusCondition(vm.Status.Conditions, v1alpha1.ConditionTypeNovaSynced) == nil
	}
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			vm, ok := e.Object.(*v1alpha1.VirtualMachine)
			return ok && (unsynced(vm) || time.Since(vm.CreationTimestamp.Time) < c.interval())
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldVM, ok1 := e.ObjectOld.(*v1alpha1.VirtualMachine)
			newVM, ok2 := e.ObjectNew.(*v1alpha1.VirtualMachine)
			return ok1 && ok2 && (unsynced(newVM) || !equality.Semantic.DeepEqual(oldVM.Spec.Cortex, newVM.Spec.Cortex))
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// migrationToVM maps a VirtualMachineMigration onto its VirtualMachine.
func migrationToVM(_ context.Context, obj client.Object) []reconcile.Request {
	vmm, ok := obj.(*v1alpha1.VirtualMachineMigration)
	if !ok || vmm.Spec.VirtualMachineName == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: vmm.Spec.VirtualMachineName}}}
}

// migrationLifecyclePredicate fires for created and deleted migrations and for
// changes of their lifecycle conditions.
func migrationLifecyclePredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldVMM, ok1 := e.ObjectOld.(*v1alpha1.VirtualMachineMigration)
			newVMM, ok2 := e.ObjectNew.(*v1alpha1.VirtualMachineMigration)
			return ok1 && ok2 && vmmLifecycleChanged(oldVMM, newVMM)
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

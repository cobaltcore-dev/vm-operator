// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package nova

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	mcl "github.com/cobaltcore-dev/cortex/pkg/multicluster"
	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/migrations"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	v1alpha1 "github.com/cobaltcore-dev/vm-operator/api/v1alpha1"
)

const (
	// DefaultMigrationPollInterval is how often an active migration is
	// re-evaluated; it is also the --vmm-poll-interval flag default.
	DefaultMigrationPollInterval = 10 * time.Second
	// DefaultMigrationTimeout is how long a migration may take, measured from
	// its start time, before it is marked failed; it is also the --vmm-timeout
	// flag default.
	DefaultMigrationTimeout = 2 * time.Hour

	// migrationAcceptGrace is how long the reconciler waits for Nova to record a
	// requested migration before it gives up on the request.
	migrationAcceptGrace = 5 * time.Minute
	// migrationClockSkew widens time-based Nova lookups to tolerate clock
	// differences between the operator and Nova.
	migrationClockSkew = 2 * time.Minute
	// migrationFastRequeue is used right after a state change that Nova should
	// reflect shortly (request sent, resize confirmed).
	migrationFastRequeue = 2 * time.Second
)

// Migration reconcile outcome label values.
const (
	migrationOutcomeNoop       = "noop"
	migrationOutcomeInitiated  = "initiated"
	migrationOutcomeInProgress = "in_progress"
	migrationOutcomeTerminal   = "terminal"
	migrationOutcomeError      = "error"
)

// MigrationController reconciles VirtualMachineMigration resources into Nova
// migrations. Its state machine is modelled exclusively through the status
// conditions (see v1alpha1.VMMConditionType*):
//
//	(none) ──admit──▶ Initiated=Unknown/Requesting ──record found──▶ Initiated=True
//	   │                     │                                          │
//	   └─▶ Skipped=True      └─ rejected/not recorded ─▶ Failed       Migrating=True
//	                                                                    │
//	                                              Succeeded=True ◀──────┴──────▶ Failed=True
//
// Only one migration per VirtualMachine runs at a time. A migration is skipped
// (terminal Skipped=True) instead of requested when another migration of the
// same VM is ongoing: an older or already initiated migration resource, or a
// migration or other task Nova reports for the server even if no resource
// tracks it (yet). Skipped migrations never contribute to the VM's state, so the
// ongoing migration stays authoritative for it.
//
// Before Nova is called, Initiated=Unknown is persisted; a restarted operator
// then looks the migration up in Nova instead of sending the request again, so a
// request is never sent twice. The controller runs a single worker so admission
// decisions never race.
//
// RBAC (templated by hand in dist/templates/rbac.yaml):
//   - cobaltcore.cloud/virtualmachinemigrations: get;list;watch;create;update;patch;delete
//   - cobaltcore.cloud/virtualmachinemigrations/status: get;update;patch
type MigrationController struct {
	client.Client
	Scheme *runtime.Scheme

	// OpenStack is the Nova API used to start and observe migrations.
	OpenStack OpenStackClient

	// PollInterval is how often active migrations are re-evaluated.
	// Clamped to [MinInterval, ∞); a non-positive value selects
	// DefaultMigrationPollInterval.
	PollInterval time.Duration

	// Timeout is how long a migration may take before it is marked failed. A
	// non-positive value selects DefaultMigrationTimeout.
	Timeout time.Duration

	// Metrics records migration instrumentation. May be nil (no-op).
	Metrics *Metrics

	// Sync, if set, is asked to adopt a Nova migration right away when a
	// migration is skipped because of it, so the ongoing migration reaches the
	// VM without waiting for the next periodic sync.
	Sync *MigrationSync

	// now returns the current time; overridable in tests.
	now func() time.Time
}

func (c *MigrationController) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *MigrationController) pollInterval() time.Duration {
	switch {
	case c.PollInterval <= 0:
		return DefaultMigrationPollInterval
	case c.PollInterval < MinInterval:
		return MinInterval
	default:
		return c.PollInterval
	}
}

func (c *MigrationController) timeout() time.Duration {
	if c.Timeout <= 0 {
		return DefaultMigrationTimeout
	}
	return c.Timeout
}

// migrationReconcile carries the state of a single reconcile pass.
type migrationReconcile struct {
	c    *MigrationController
	vmm  *v1alpha1.VirtualMachineMigration
	base *v1alpha1.VirtualMachineMigration // last persisted state
	now  metav1.Time
}

// persist writes the status if it changed since the last write. It uses an
// optimistic lock so a decision taken on a stale cache (e.g. a second request
// to Nova) is never persisted.
func (r *migrationReconcile) persist(ctx context.Context) error {
	if equality.Semantic.DeepEqual(r.base.Status, r.vmm.Status) {
		return nil
	}
	patch := client.MergeFromWithOptions(r.base, client.MergeFromWithOptimisticLock{})
	if err := r.c.Status().Patch(ctx, r.vmm, patch); err != nil {
		return fmt.Errorf("patching VirtualMachineMigration %s status: %w", r.vmm.Name, err)
	}
	r.base = r.vmm.DeepCopy()
	return nil
}

func (r *migrationReconcile) setCondition(condType string, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&r.vmm.Status.Conditions, metav1.Condition{
		Type:    condType,
		Status:  status,
		Reason:  reason,
		Message: message,
	})
}

// fail moves the migration into the terminal Failed state.
func (r *migrationReconcile) fail(reason, message string) {
	if meta.IsStatusConditionTrue(r.vmm.Status.Conditions, v1alpha1.VMMConditionTypeMigrating) {
		r.setCondition(v1alpha1.VMMConditionTypeMigrating, metav1.ConditionFalse,
			v1alpha1.VMMConditionReasonMigratingFinished, message)
	}
	r.setCondition(v1alpha1.VMMConditionTypeFailed, metav1.ConditionTrue, reason, message)
	r.vmm.Status.CompletionTime = &r.now
}

// skip moves the migration into the terminal Skipped state.
func (r *migrationReconcile) skip(reason, message string) {
	r.setCondition(v1alpha1.VMMConditionTypeSkipped, metav1.ConditionTrue, reason, message)
	r.vmm.Status.CompletionTime = &r.now
}

// succeed moves the migration into the terminal Succeeded state.
func (r *migrationReconcile) succeed(message string) {
	r.setCondition(v1alpha1.VMMConditionTypeMigrating, metav1.ConditionFalse,
		v1alpha1.VMMConditionReasonMigratingFinished, message)
	r.setCondition(v1alpha1.VMMConditionTypeSucceeded, metav1.ConditionTrue,
		v1alpha1.VMMConditionReasonSucceededCompleted, message)
	r.vmm.Status.CompletionTime = &r.now
}

// novaSyncFailed records a failed Nova call on the NovaSynced condition.
func (r *migrationReconcile) novaSyncFailed(err error) {
	r.setCondition(v1alpha1.ConditionTypeNovaSynced, metav1.ConditionFalse,
		v1alpha1.ConditionReasonNovaSyncedFailed, err.Error())
}

// novaSynced records a successful Nova call on the NovaSynced condition.
func (r *migrationReconcile) novaSynced(message string) {
	r.setCondition(v1alpha1.ConditionTypeNovaSynced, metav1.ConditionTrue,
		v1alpha1.ConditionReasonNovaSyncedOK, message)
}

// Reconcile advances a single VirtualMachineMigration through its lifecycle.
// Terminal and deleting migrations are left alone (pruning is
// MigrationGarbageCollector's job).
func (c *MigrationController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var vmm v1alpha1.VirtualMachineMigration
	if err := c.Get(ctx, req.NamespacedName, &vmm); err != nil {
		if apierrors.IsNotFound(err) {
			c.Metrics.observeMigrationReconcile(migrationOutcomeNoop)
			return ctrl.Result{}, nil
		}
		c.Metrics.observeMigrationReconcile(migrationOutcomeError)
		return ctrl.Result{}, fmt.Errorf("getting VirtualMachineMigration %s: %w", req.Name, err)
	}
	if !vmm.DeletionTimestamp.IsZero() || vmm.IsTerminal() {
		c.Metrics.observeMigrationReconcile(migrationOutcomeNoop)
		return ctrl.Result{}, nil
	}

	vm, err := c.getVM(ctx, vmm.Spec.VirtualMachineName)
	if err != nil {
		c.Metrics.observeMigrationReconcile(migrationOutcomeError)
		return ctrl.Result{}, err
	}
	if err := c.ensureLabels(ctx, &vmm, vm); err != nil {
		c.Metrics.observeMigrationReconcile(migrationOutcomeError)
		return ctrl.Result{}, err
	}

	r := &migrationReconcile{c: c, vmm: &vmm, base: vmm.DeepCopy(), now: metav1.NewTime(c.clock())}
	result, stepErr := r.step(ctx, vm)
	if err := r.persist(ctx); err != nil {
		c.Metrics.observeMigrationReconcile(migrationOutcomeError)
		return ctrl.Result{}, errors.Join(stepErr, err)
	}
	if stepErr != nil {
		c.Metrics.observeMigrationReconcile(migrationOutcomeError)
		return ctrl.Result{}, stepErr
	}

	switch {
	case vmm.IsTerminal():
		result = ctrl.Result{}
		c.recordResult(&vmm)
		log.Info("VirtualMachineMigration reached terminal state",
			"name", vmm.Name, "vm", vmm.Spec.VirtualMachineName, "result", migrationResult(&vmm))
		c.Metrics.observeMigrationReconcile(migrationOutcomeTerminal)
	case meta.IsStatusConditionTrue(vmm.Status.Conditions, v1alpha1.VMMConditionTypeMigrating):
		c.Metrics.observeMigrationReconcile(migrationOutcomeInProgress)
	default:
		c.Metrics.observeMigrationReconcile(migrationOutcomeInitiated)
	}
	return result, nil
}

// migrationResultConditions maps the terminal conditions to the result label.
var migrationResultConditions = []struct{ condType, result string }{
	{v1alpha1.VMMConditionTypeSucceeded, "succeeded"},
	{v1alpha1.VMMConditionTypeFailed, "failed"},
	{v1alpha1.VMMConditionTypeSkipped, "skipped"},
}

// migrationResult returns the result label of a terminal migration, or "" if
// it is not terminal.
func migrationResult(vmm *v1alpha1.VirtualMachineMigration) string {
	for _, rc := range migrationResultConditions {
		if meta.IsStatusConditionTrue(vmm.Status.Conditions, rc.condType) {
			return rc.result
		}
	}
	return ""
}

// recordResult counts a migration that just became terminal.
func (c *MigrationController) recordResult(vmm *v1alpha1.VirtualMachineMigration) {
	for _, rc := range migrationResultConditions {
		if cond := meta.FindStatusCondition(vmm.Status.Conditions, rc.condType); cond != nil && cond.Status == metav1.ConditionTrue {
			c.Metrics.recordMigrationResult(string(vmm.Spec.Type), rc.result, cond.Reason)
			return
		}
	}
}

// getVM returns the VirtualMachine with the given name, or nil if it does not
// exist.
func (c *MigrationController) getVM(ctx context.Context, name string) (*v1alpha1.VirtualMachine, error) {
	var vm v1alpha1.VirtualMachine
	if err := c.Get(ctx, client.ObjectKey{Name: name}, &vm); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("getting VirtualMachine %s: %w", name, err)
	}
	return &vm, nil
}

// ensureLabels sets the virtual machine, origin, region and availability zone
// labels so migrations can be listed per VM and routed like their VM.
func (c *MigrationController) ensureLabels(ctx context.Context, vmm *v1alpha1.VirtualMachineMigration, vm *v1alpha1.VirtualMachine) error {
	want := map[string]string{v1alpha1.LabelVirtualMachine: vmm.Spec.VirtualMachineName}
	if vmm.Labels[v1alpha1.LabelOrigin] == "" {
		want[v1alpha1.LabelOrigin] = v1alpha1.MigrationOriginUser
	}
	if vm != nil {
		if vmm.Labels[v1alpha1.LabelRegion] == "" && vm.Spec.Region != "" {
			want[v1alpha1.LabelRegion] = vm.Spec.Region
		}
		if vmm.Labels[v1alpha1.LabelAZ] == "" && vm.Spec.AZ != "" {
			want[v1alpha1.LabelAZ] = vm.Spec.AZ
		}
	}
	changed := false
	for k, v := range want {
		if vmm.Labels[k] != v {
			changed = true
			break
		}
	}
	if !changed {
		return nil
	}
	base := vmm.DeepCopy()
	if vmm.Labels == nil {
		vmm.Labels = map[string]string{}
	}
	for k, v := range want {
		vmm.Labels[k] = v
	}
	if err := c.Patch(ctx, vmm, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("patching VirtualMachineMigration %s labels: %w", vmm.Name, err)
	}
	return nil
}

// step dispatches on the Initiated condition, which records how far the
// migration got.
func (r *migrationReconcile) step(ctx context.Context, vm *v1alpha1.VirtualMachine) (ctrl.Result, error) {
	initiated := meta.FindStatusCondition(r.vmm.Status.Conditions, v1alpha1.VMMConditionTypeInitiated)
	switch {
	case initiated == nil && r.vmm.Labels[v1alpha1.LabelOrigin] == v1alpha1.MigrationOriginNova:
		// Created by the sync loop for a Nova migration started elsewhere: the
		// resource name is the Nova migration uuid. Never send a request.
		r.vmm.Status.Nova = &v1alpha1.NovaMigrationStatus{UUID: r.vmm.Name}
		r.setCondition(v1alpha1.VMMConditionTypeInitiated, metav1.ConditionTrue,
			v1alpha1.VMMConditionReasonInitiatedAdopted, "migration was started outside this api and adopted from nova")
		return r.track(ctx)
	case initiated == nil:
		return r.admit(ctx, vm)
	case initiated.Status == metav1.ConditionUnknown:
		return r.correlate(ctx)
	case initiated.Status == metav1.ConditionTrue:
		return r.track(ctx)
	default:
		r.fail(v1alpha1.VMMConditionReasonFailedNovaRejected, initiated.Message)
		return ctrl.Result{}, nil
	}
}

// admit decides whether the migration may start and, if so, requests it from
// Nova after persisting Initiated=Unknown. If another migration of the VM is
// ongoing, the migration is skipped instead.
func (r *migrationReconcile) admit(ctx context.Context, vm *v1alpha1.VirtualMachine) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	vmName := r.vmm.Spec.VirtualMachineName

	if vm == nil {
		r.fail(v1alpha1.VMMConditionReasonFailedVMGone, fmt.Sprintf("virtual machine %s not found", vmName))
		return ctrl.Result{}, nil
	}

	siblings, err := r.c.siblings(ctx, r.vmm)
	if err != nil {
		return ctrl.Result{}, err
	}
	if blocker := blockingSibling(r.vmm, siblings); blocker != nil {
		r.skip(v1alpha1.VMMConditionReasonSkippedAlreadyMigrating,
			fmt.Sprintf("migration %s of the same virtual machine is ongoing", blocker.Name))
		return ctrl.Result{}, nil
	}

	busy, err := r.c.novaBusy(ctx, vmName, r.now.Time)
	if err != nil {
		r.novaSyncFailed(err)
		return ctrl.Result{}, err
	}
	r.novaSynced("server and migration state fetched from nova")
	switch {
	case busy.gone:
		r.fail(v1alpha1.VMMConditionReasonFailedVMGone, fmt.Sprintf("nova server %s not found", vmName))
		return ctrl.Result{}, nil
	case busy.reason != "":
		r.skip(busy.reason, busy.message)
		r.c.Sync.TriggerVM(vmName)
		return ctrl.Result{}, nil
	}

	// Write-ahead: persist that a request is being made before making it.
	r.setCondition(v1alpha1.VMMConditionTypeInitiated, metav1.ConditionUnknown,
		v1alpha1.VMMConditionReasonInitiatedRequesting,
		fmt.Sprintf("requesting %s migration from nova", r.vmm.Spec.Type))
	r.vmm.Status.StartTime = &r.now
	if busy.host != "" {
		r.vmm.Status.SourceHost = &v1alpha1.HostRef{Name: busy.host}
	}
	if err := r.persist(ctx); err != nil {
		return ctrl.Result{}, err
	}

	err = r.c.request(ctx, r.vmm)
	switch {
	case err == nil:
		log.Info("requested migration from nova", "name", r.vmm.Name, "vm", vmName, "type", r.vmm.Spec.Type)
		r.setCondition(v1alpha1.VMMConditionTypeInitiated, metav1.ConditionUnknown,
			v1alpha1.VMMConditionReasonInitiatedRequesting,
			"nova accepted the request, waiting for the migration record")
		return ctrl.Result{RequeueAfter: migrationFastRequeue}, nil
	case IsNovaClientError(err):
		r.setCondition(v1alpha1.VMMConditionTypeInitiated, metav1.ConditionFalse,
			v1alpha1.VMMConditionReasonInitiatedRejected, err.Error())
		// A conflict may mean another migration started in Nova since the check
		// above; in that case the migration is skipped rather than failed.
		if gophercloud.ResponseCodeIs(err, http.StatusConflict) {
			if again, cerr := r.c.novaBusy(ctx, vmName, r.now.Time); cerr == nil && again.reason != "" {
				r.skip(again.reason, again.message)
				r.c.Sync.TriggerVM(vmName)
				return ctrl.Result{}, nil
			}
		}
		r.fail(v1alpha1.VMMConditionReasonFailedNovaRejected, err.Error())
		return ctrl.Result{}, nil
	default:
		// Nova may or may not have received the request: never repeat it, but
		// look for the migration record instead.
		log.Error(err, "migration request outcome unknown, looking for the nova migration record", "name", r.vmm.Name)
		r.novaSyncFailed(err)
		r.setCondition(v1alpha1.VMMConditionTypeInitiated, metav1.ConditionUnknown,
			v1alpha1.VMMConditionReasonInitiatedRequesting,
			"outcome of the nova request is unknown, looking for the migration record: "+err.Error())
		return ctrl.Result{RequeueAfter: r.c.pollInterval()}, nil
	}
}

// novaBusyResult is Nova's view on whether a VM can be migrated right now.
type novaBusyResult struct {
	gone    bool   // Nova does not know the server.
	host    string // the compute host of the server.
	reason  string // a Skipped reason if the VM is busy, "" otherwise.
	message string
}

// novaServerStatusesMigrating are Nova server statuses of a server that is
// being moved to another host.
var novaServerStatusesMigrating = map[string]bool{"MIGRATING": true}

// novaBusy asks Nova whether another migration or task is ongoing for the VM,
// regardless of whether a migration resource tracks it. Migration records that
// are older than the timeout are ignored so a stale record cannot block the VM
// forever.
func (c *MigrationController) novaBusy(ctx context.Context, vmName string, now time.Time) (novaBusyResult, error) {
	server, found, err := c.OpenStack.FetchServer(ctx, vmName)
	if err != nil {
		return novaBusyResult{}, fmt.Errorf("fetching nova server %s: %w", vmName, err)
	}
	if !found {
		return novaBusyResult{gone: true}, nil
	}
	res := novaBusyResult{host: server.Host}

	since := now.Add(-c.timeout())
	records, err := c.OpenStack.ListMigrations(ctx, migrations.ListOpts{InstanceID: &vmName, ChangesSince: &since})
	if err != nil {
		return novaBusyResult{}, fmt.Errorf("listing nova migrations of server %s: %w", vmName, err)
	}
	for i := range records {
		m := &records[i]
		if !m.CreatedAt.IsZero() && m.CreatedAt.Before(since) {
			continue
		}
		t, managed := migrationTypeFromNova(m.MigrationType)
		if !managed {
			// Resizes are not managed, but they occupy the server all the same.
			if strings.EqualFold(m.MigrationType, novaMigrationTypeResize) && novaMigrationInFlight(v1alpha1.MigrationTypeCold, m.Status) {
				res.reason = v1alpha1.VMMConditionReasonSkippedVMBusy
				res.message = fmt.Sprintf("nova resize %s is ongoing (status %q)", m.UUID, m.Status)
				return res, nil
			}
			continue
		}
		if novaMigrationInFlight(t, m.Status) {
			res.reason = v1alpha1.VMMConditionReasonSkippedAlreadyMigrating
			res.message = fmt.Sprintf("nova migration %s is ongoing (status %q)", m.UUID, m.Status)
			return res, nil
		}
	}

	switch {
	case novaServerStatusesMigrating[server.Status]:
		res.reason = v1alpha1.VMMConditionReasonSkippedAlreadyMigrating
		res.message = fmt.Sprintf("nova reports server status %q", server.Status)
	case server.TaskState != "":
		res.reason = v1alpha1.VMMConditionReasonSkippedVMBusy
		res.message = fmt.Sprintf("nova reports task state %q on the server", server.TaskState)
	case server.Status == "VERIFY_RESIZE":
		res.reason = v1alpha1.VMMConditionReasonSkippedVMBusy
		res.message = "nova reports a resize waiting for confirmation"
	}
	return res, nil
}

// request sends the Nova call for the migration's type.
func (c *MigrationController) request(ctx context.Context, vmm *v1alpha1.VirtualMachineMigration) error {
	var host *string
	if vmm.Spec.TargetHost != nil && vmm.Spec.TargetHost.Name != "" {
		host = &vmm.Spec.TargetHost.Name
	}
	uuid := vmm.Spec.VirtualMachineName
	switch vmm.Spec.Type {
	case v1alpha1.MigrationTypeLive:
		var block *bool
		if vmm.Spec.Live != nil {
			block = vmm.Spec.Live.BlockMigration
		}
		return c.OpenStack.LiveMigrateServer(ctx, uuid, host, block)
	case v1alpha1.MigrationTypeCold:
		return c.OpenStack.MigrateServer(ctx, uuid, host)
	case v1alpha1.MigrationTypeEvacuate:
		return c.OpenStack.EvacuateServer(ctx, uuid, host)
	default:
		return fmt.Errorf("unsupported migration type %q", vmm.Spec.Type)
	}
}

// timedOut fails the migration if it exceeded the timeout.
func (r *migrationReconcile) timedOut() bool {
	start := r.vmm.Status.StartTime
	if start == nil || r.now.Sub(start.Time) <= r.c.timeout() {
		return false
	}
	r.fail(v1alpha1.VMMConditionReasonFailedTimeout,
		fmt.Sprintf("migration did not complete within %s", r.c.timeout()))
	return true
}

// correlate finds the Nova migration record created by the operator's request.
func (r *migrationReconcile) correlate(ctx context.Context) (ctrl.Result, error) {
	if r.vmm.Status.StartTime == nil {
		r.vmm.Status.StartTime = &r.now
	}
	since := r.vmm.Status.StartTime.Add(-migrationClockSkew)
	records, err := r.c.OpenStack.ListMigrations(ctx, migrations.ListOpts{
		InstanceID:   &r.vmm.Spec.VirtualMachineName,
		ChangesSince: &since,
	})
	if err != nil {
		err = fmt.Errorf("listing nova migrations of server %s: %w", r.vmm.Spec.VirtualMachineName, err)
		r.novaSyncFailed(err)
		return ctrl.Result{}, err
	}
	claimed, err := r.c.claimedUUIDs(ctx, r.vmm.Name)
	if err != nil {
		return ctrl.Result{}, err
	}

	wantType := novaMigrationType(r.vmm.Spec.Type)
	var pick *migrations.Migration
	for i := range records {
		m := &records[i]
		if m.MigrationType != wantType || m.UUID == "" || m.CreatedAt.Before(since) {
			continue
		}
		if _, ok := claimed[m.UUID]; ok {
			continue
		}
		if pick == nil || m.CreatedAt.After(pick.CreatedAt) || (m.CreatedAt.Equal(pick.CreatedAt) && m.ID > pick.ID) {
			pick = m
		}
	}
	if pick != nil {
		r.setCondition(v1alpha1.VMMConditionTypeInitiated, metav1.ConditionTrue,
			v1alpha1.VMMConditionReasonInitiatedAccepted,
			"nova recorded migration "+pick.UUID)
		return r.apply(ctx, pick)
	}

	r.novaSynced("no nova migration record found yet")
	if r.timedOut() {
		return ctrl.Result{}, nil
	}
	if r.now.Sub(r.vmm.Status.StartTime.Time) < migrationAcceptGrace {
		return ctrl.Result{RequeueAfter: r.c.pollInterval()}, nil
	}
	// Nothing recorded within the grace window. If Nova is still busy with the
	// server, keep looking; otherwise the request never took effect.
	server, found, err := r.c.OpenStack.FetchServer(ctx, r.vmm.Spec.VirtualMachineName)
	if err != nil {
		err = fmt.Errorf("fetching nova server %s: %w", r.vmm.Spec.VirtualMachineName, err)
		r.novaSyncFailed(err)
		return ctrl.Result{}, err
	}
	if !found {
		r.fail(v1alpha1.VMMConditionReasonFailedVMGone,
			fmt.Sprintf("nova server %s not found", r.vmm.Spec.VirtualMachineName))
		return ctrl.Result{}, nil
	}
	if server.TaskState != "" {
		return ctrl.Result{RequeueAfter: r.c.pollInterval()}, nil
	}
	msg := fmt.Sprintf("nova did not record the requested migration within %s", migrationAcceptGrace)
	r.setCondition(v1alpha1.VMMConditionTypeInitiated, metav1.ConditionFalse,
		v1alpha1.VMMConditionReasonInitiatedRejected, msg)
	r.fail(v1alpha1.VMMConditionReasonFailedNovaError, msg)
	return ctrl.Result{}, nil
}

// track follows the Nova migration record until it reaches a terminal state.
func (r *migrationReconcile) track(ctx context.Context) (ctrl.Result, error) {
	if r.vmm.Status.Nova == nil || r.vmm.Status.Nova.UUID == "" {
		r.fail(v1alpha1.VMMConditionReasonFailedNovaError, "nova migration uuid is unknown")
		return ctrl.Result{}, nil
	}
	opts := migrations.ListOpts{InstanceID: &r.vmm.Spec.VirtualMachineName}
	if r.vmm.Status.StartTime != nil {
		since := r.vmm.Status.StartTime.Add(-migrationClockSkew)
		opts.ChangesSince = &since
	}
	records, err := r.c.OpenStack.ListMigrations(ctx, opts)
	if err != nil {
		err = fmt.Errorf("listing nova migrations of server %s: %w", r.vmm.Spec.VirtualMachineName, err)
		r.novaSyncFailed(err)
		return ctrl.Result{}, err
	}
	for i := range records {
		if records[i].UUID == r.vmm.Status.Nova.UUID {
			return r.apply(ctx, &records[i])
		}
	}

	// The record is missing: either the server is gone, or Nova has not exposed
	// it yet. Keep looking until the timeout.
	_, found, err := r.c.OpenStack.FetchServer(ctx, r.vmm.Spec.VirtualMachineName)
	if err != nil {
		err = fmt.Errorf("fetching nova server %s: %w", r.vmm.Spec.VirtualMachineName, err)
		r.novaSyncFailed(err)
		return ctrl.Result{}, err
	}
	if !found {
		r.fail(v1alpha1.VMMConditionReasonFailedVMGone,
			fmt.Sprintf("nova server %s not found", r.vmm.Spec.VirtualMachineName))
		return ctrl.Result{}, nil
	}
	r.setCondition(v1alpha1.ConditionTypeNovaSynced, metav1.ConditionFalse,
		v1alpha1.ConditionReasonNovaSyncedFailed,
		fmt.Sprintf("nova migration %s not found", r.vmm.Status.Nova.UUID))
	if r.timedOut() {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{RequeueAfter: r.c.pollInterval()}, nil
}

// completedAt records when Nova finished the migration, so the retention of an
// adopted migration that ended a while ago is not extended.
func (r *migrationReconcile) completedAt(m *migrations.Migration) {
	completed := novaCompletionTime(m, r.now)
	r.vmm.Status.CompletionTime = &completed
}

// apply records the Nova migration record and acts on its status.
func (r *migrationReconcile) apply(ctx context.Context, m *migrations.Migration) (ctrl.Result, error) {
	r.vmm.Status.Nova = novaMigrationStatus(m, r.now)
	if r.vmm.Status.StartTime == nil {
		start := r.now
		if !m.CreatedAt.IsZero() {
			start = metav1.NewTime(m.CreatedAt)
		}
		r.vmm.Status.StartTime = &start
	}
	if r.vmm.Status.SourceHost == nil && m.SourceCompute != "" {
		r.vmm.Status.SourceHost = &v1alpha1.HostRef{Name: m.SourceCompute}
	}
	r.novaSynced("migration state fetched from nova")

	status := fmt.Sprintf("nova reports migration status %q", m.Status)
	switch classifyNovaMigration(r.vmm.Spec.Type, m.Status) {
	case migrationPhaseSucceeded:
		if m.DestCompute != "" {
			r.vmm.Status.TargetHost = &v1alpha1.HostRef{Name: m.DestCompute}
		}
		r.succeed(status)
		r.completedAt(m)
		return ctrl.Result{}, nil
	case migrationPhaseFailed:
		r.fail(v1alpha1.VMMConditionReasonFailedNovaError, status)
		r.completedAt(m)
		return ctrl.Result{}, nil
	case migrationPhaseCancelled:
		r.fail(v1alpha1.VMMConditionReasonFailedCancelled, status)
		r.completedAt(m)
		return ctrl.Result{}, nil
	case migrationPhaseNeedsConfirm:
		if r.timedOut() {
			return ctrl.Result{}, nil
		}
		if err := r.c.OpenStack.ConfirmResize(ctx, r.vmm.Spec.VirtualMachineName); err != nil {
			if !IsNovaClientError(err) {
				r.novaSyncFailed(err)
				return ctrl.Result{}, err
			}
			// E.g. the server is not (yet/anymore) in VERIFY_RESIZE; re-check.
			r.setCondition(v1alpha1.VMMConditionTypeMigrating, metav1.ConditionTrue,
				v1alpha1.VMMConditionReasonMigratingConfirming, "confirming the resize failed: "+err.Error())
			return ctrl.Result{RequeueAfter: r.c.pollInterval()}, nil
		}
		logf.FromContext(ctx).Info("confirmed cold migration", "name", r.vmm.Name, "vm", r.vmm.Spec.VirtualMachineName)
		r.setCondition(v1alpha1.VMMConditionTypeMigrating, metav1.ConditionTrue,
			v1alpha1.VMMConditionReasonMigratingConfirming, "confirmed the resize, waiting for nova")
		return ctrl.Result{RequeueAfter: migrationFastRequeue}, nil
	default:
		r.setCondition(v1alpha1.VMMConditionTypeMigrating, metav1.ConditionTrue,
			v1alpha1.VMMConditionReasonMigratingInProgress, status)
		if r.timedOut() {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{RequeueAfter: r.c.pollInterval()}, nil
	}
}

// listMigrations lists every VirtualMachineMigration. A cross-cluster duplicate
// is tolerated: the combined list is still usable.
func listMigrations(ctx context.Context, c client.Client) ([]v1alpha1.VirtualMachineMigration, error) {
	var list v1alpha1.VirtualMachineMigrationList
	if err := c.List(ctx, &list); err != nil && !mcl.IsDuplicateError(err) {
		return nil, fmt.Errorf("listing VirtualMachineMigrations: %w", err)
	}
	return list.Items, nil
}

// siblings returns the other non-terminal, non-deleting migrations of the same
// VirtualMachine. It filters in memory rather than by label so a migration
// whose labels have not been set yet is still taken into account.
func (c *MigrationController) siblings(ctx context.Context, vmm *v1alpha1.VirtualMachineMigration) ([]v1alpha1.VirtualMachineMigration, error) {
	all, err := listMigrations(ctx, c.Client)
	if err != nil {
		return nil, err
	}
	var out []v1alpha1.VirtualMachineMigration
	for i := range all {
		other := &all[i]
		if other.Name == vmm.Name || other.Spec.VirtualMachineName != vmm.Spec.VirtualMachineName {
			continue
		}
		if other.IsTerminal() || !other.DeletionTimestamp.IsZero() {
			continue
		}
		out = append(out, *other)
	}
	return out, nil
}

// blockingSibling returns the sibling that makes vmm skip, if any: one that is
// already being processed (initiated, or adopted from Nova), or failing that the
// oldest sibling older than vmm (by creation time, then name), which takes
// precedence.
func blockingSibling(vmm *v1alpha1.VirtualMachineMigration, siblings []v1alpha1.VirtualMachineMigration) *v1alpha1.VirtualMachineMigration {
	sort.Slice(siblings, func(i, j int) bool { return migrationOlder(&siblings[i], &siblings[j]) })
	for i := range siblings {
		s := &siblings[i]
		if meta.FindStatusCondition(s.Status.Conditions, v1alpha1.VMMConditionTypeInitiated) != nil ||
			s.Labels[v1alpha1.LabelOrigin] == v1alpha1.MigrationOriginNova {
			return s
		}
	}
	for i := range siblings {
		if migrationOlder(&siblings[i], vmm) {
			return &siblings[i]
		}
	}
	return nil
}

// migrationOlder orders migrations by creation time, then name.
func migrationOlder(a, b *v1alpha1.VirtualMachineMigration) bool {
	if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return a.CreationTimestamp.Before(&b.CreationTimestamp)
	}
	return a.Name < b.Name
}

// claimedUUIDs returns the Nova migration uuids already tracked by migrations
// other than the named one, including terminal ones.
func (c *MigrationController) claimedUUIDs(ctx context.Context, except string) (map[string]struct{}, error) {
	all, err := listMigrations(ctx, c.Client)
	if err != nil {
		return nil, err
	}
	out := make(map[string]struct{}, len(all))
	for i := range all {
		if all[i].Name == except {
			continue
		}
		out[migrationNovaUUID(&all[i])] = struct{}{}
	}
	delete(out, "")
	return out, nil
}

// migrationNovaUUID returns the Nova migration uuid a resource tracks, or "" if
// it is not known yet. Adopted migrations are named after their Nova uuid.
func migrationNovaUUID(vmm *v1alpha1.VirtualMachineMigration) string {
	if vmm.Status.Nova != nil && vmm.Status.Nova.UUID != "" {
		return vmm.Status.Nova.UUID
	}
	if vmm.Labels[v1alpha1.LabelOrigin] == v1alpha1.MigrationOriginNova {
		return vmm.Name
	}
	return ""
}

// migrationEventHandler enqueues a migration when it is created (including the
// informers' initial list after a restart). Progress is driven by RequeueAfter,
// so the controller's own status writes do not re-trigger it.
func migrationEventHandler() (h handler.EventHandler, pred predicate.Predicate) {
	return &handler.EnqueueRequestForObject{}, predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return true },
		UpdateFunc:  func(event.UpdateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return true },
	}
}

// novaServerStatusesMoving are Nova server statuses that indicate a migration
// or resize of the server.
var novaServerStatusesMoving = map[string]bool{"MIGRATING": true, "RESIZE": true, "VERIFY_RESIZE": true}

// vmMigrationSignals compares two revisions of a VirtualMachine and reports
// whether its migrations should be re-evaluated (Nova state or Cortex intent
// changed) and whether a new migration may have started that no resource
// tracks yet (Cortex intent changed, or Nova reports the server moving).
func vmMigrationSignals(oldVM, newVM *v1alpha1.VirtualMachine) (changed, mayHaveStarted bool) {
	novaStatus := func(vm *v1alpha1.VirtualMachine) (status, host string) {
		if vm.Status.Nova == nil {
			return "", ""
		}
		return vm.Status.Nova.Status, vm.Status.Nova.Host
	}
	intent := func(vm *v1alpha1.VirtualMachine) (string, *metav1.Time) {
		if vm.Spec.Cortex == nil {
			return "", nil
		}
		return vm.Spec.Cortex.SchedulingIntent, vm.Spec.Cortex.SchedulingTime
	}
	oldStatus, oldHost := novaStatus(oldVM)
	newStatus, newHost := novaStatus(newVM)
	oldIntent, oldTime := intent(oldVM)
	newIntent, newTime := intent(newVM)

	intentChanged := oldIntent != newIntent || !oldTime.Equal(newTime)
	novaChanged := oldStatus != newStatus || oldHost != newHost
	startedMoving := oldStatus != newStatus && novaServerStatusesMoving[newStatus]
	return intentChanged || novaChanged, intentChanged || startedMoving
}

// vmEventHandler reacts to VirtualMachine updates: when the VM's Nova state or
// Cortex intent changes, its non-terminal migrations are re-evaluated right
// away (e.g. Nova finished moving the server), and if a new migration may have
// started outside this API, MigrationSync is asked to adopt it. Only Nova
// state and Cortex intent are compared, never conditions, so the VM
// controller's condition writes do not trigger the two controllers in a loop.
func (c *MigrationController) vmEventHandler() handler.EventHandler {
	return handler.Funcs{
		UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			oldVM, ok1 := e.ObjectOld.(*v1alpha1.VirtualMachine)
			newVM, ok2 := e.ObjectNew.(*v1alpha1.VirtualMachine)
			if !ok1 || !ok2 {
				return
			}
			changed, mayHaveStarted := vmMigrationSignals(oldVM, newVM)
			if !changed {
				return
			}
			if mayHaveStarted {
				c.Sync.TriggerVM(newVM.Name)
			}
			all, err := listMigrations(ctx, c.Client)
			if err != nil {
				logf.FromContext(ctx).Error(err, "could not enqueue migrations of virtual machine", "vm", newVM.Name)
				return
			}
			for i := range all {
				if all[i].Spec.VirtualMachineName == newVM.Name && !all[i].IsTerminal() {
					q.Add(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&all[i])})
				}
			}
		},
	}
}

// watchMigrations returns a controller builder watching VirtualMachineMigrations
// in every cluster serving them when c is a multicluster client, or in the
// manager's cluster otherwise.
func watchMigrations(mgr manager.Manager, c client.Client, h handler.EventHandler, preds ...predicate.Predicate) (*builder.Builder, error) {
	return watchAcrossClusters(ctrl.NewControllerManagedBy(mgr), c, &v1alpha1.VirtualMachineMigration{}, h, preds...)
}

// watchAcrossClusters adds a watch on obj to b: in every cluster serving obj
// when c is a multicluster client, or in the manager's cluster otherwise.
func watchAcrossClusters(b *builder.Builder, c client.Client, obj client.Object, h handler.EventHandler, preds ...predicate.Predicate) (*builder.Builder, error) {
	mc, ok := c.(*mcl.Client)
	if !ok {
		return b.Watches(obj, h, builder.WithPredicates(preds...)), nil
	}
	gvk, err := mc.GVKFromHomeScheme(obj)
	if err != nil {
		return nil, fmt.Errorf("resolving GVK for %T: %w", obj, err)
	}
	clusters, err := mc.ClustersForGVK(gvk)
	if err != nil {
		return nil, fmt.Errorf("no clusters configured for GVK %s: %w", gvk, err)
	}
	for _, cl := range clusters {
		b = b.WatchesRawSource(source.Kind(cl.GetCache(), obj, h, preds...))
	}
	return b, nil
}

// SetupWithManager registers the reconciler with a single worker, so admission
// decisions (one active migration per VM) never race.
func (c *MigrationController) SetupWithManager(mgr manager.Manager) error {
	if mgr == nil {
		return errors.New("nil manager")
	}
	h, pred := migrationEventHandler()
	b, err := watchMigrations(mgr, c.Client, h, pred)
	if err != nil {
		return err
	}
	if b, err = watchAcrossClusters(b, c.Client, &v1alpha1.VirtualMachine{}, c.vmEventHandler()); err != nil {
		return err
	}
	return b.
		Named("nova-migration").
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(c)
}

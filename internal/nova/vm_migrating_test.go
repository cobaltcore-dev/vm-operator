// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package nova

import (
	"context"
	"testing"
	"time"

	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/flavors"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/cobaltcore-dev/vm-operator/api/v1alpha1"
)

// withCondition returns vmm with the given condition set.
func withCondition(vmm *v1alpha1.VirtualMachineMigration, condType string, status metav1.ConditionStatus, reason string) *v1alpha1.VirtualMachineMigration {
	meta.SetStatusCondition(&vmm.Status.Conditions, metav1.Condition{Type: condType, Status: status, Reason: reason})
	return vmm
}

// activeVMM returns an initiated, in-progress migration created a minute ago.
func activeVMM(name string, t v1alpha1.MigrationType) *v1alpha1.VirtualMachineMigration {
	vmm := withCondition(testVMM(name, t, time.Minute), v1alpha1.VMMConditionTypeInitiated, metav1.ConditionTrue, v1alpha1.VMMConditionReasonInitiatedAccepted)
	return withCondition(vmm, v1alpha1.VMMConditionTypeMigrating, metav1.ConditionTrue, v1alpha1.VMMConditionReasonMigratingInProgress)
}

// finishedVMM returns a terminal migration that finished completedAgo before
// testMigrationNow.
func finishedVMM(name, condType, reason string, completedAgo time.Duration) *v1alpha1.VirtualMachineMigration {
	vmm := withCondition(testVMM(name, v1alpha1.MigrationTypeLive, completedAgo+time.Hour), condType, metav1.ConditionTrue, reason)
	vmm.Status.CompletionTime = &metav1.Time{Time: testMigrationNow.Add(-completedAgo)}
	return vmm
}

func vmms(items ...*v1alpha1.VirtualMachineMigration) []v1alpha1.VirtualMachineMigration {
	out := make([]v1alpha1.VirtualMachineMigration, 0, len(items))
	for _, item := range items {
		out = append(out, *item)
	}
	return out
}

func TestMigratingCondition(t *testing.T) {
	succeeded := v1alpha1.VMMConditionTypeSucceeded
	failed := v1alpha1.VMMConditionTypeFailed
	skipped := v1alpha1.VMMConditionTypeSkipped
	migratingFalse := &metav1.Condition{Type: v1alpha1.ConditionTypeMigrating, Status: metav1.ConditionFalse, Reason: v1alpha1.ConditionReasonMigratingCompleted}
	migratingTrue := &metav1.Condition{Type: v1alpha1.ConditionTypeMigrating, Status: metav1.ConditionTrue, Reason: v1alpha1.ConditionReasonMigratingLiveInProgress}
	deleting := activeVMM("deleting", v1alpha1.MigrationTypeLive)
	deleting.DeletionTimestamp = &metav1.Time{Time: testMigrationNow}

	tests := []struct {
		name       string
		current    *metav1.Condition
		vmms       []v1alpha1.VirtualMachineMigration
		wantNil    bool
		wantStatus metav1.ConditionStatus
		wantReason string
	}{
		{
			name:       "live migration in progress",
			vmms:       vmms(activeVMM("a", v1alpha1.MigrationTypeLive)),
			wantStatus: metav1.ConditionTrue, wantReason: v1alpha1.ConditionReasonMigratingLiveInProgress,
		},
		{
			name:       "cold migration in progress",
			vmms:       vmms(activeVMM("a", v1alpha1.MigrationTypeCold)),
			wantStatus: metav1.ConditionTrue, wantReason: v1alpha1.ConditionReasonMigratingColdInProgress,
		},
		{
			name:       "evacuation in progress",
			vmms:       vmms(activeVMM("a", v1alpha1.MigrationTypeEvacuate)),
			wantStatus: metav1.ConditionTrue, wantReason: v1alpha1.ConditionReasonMigratingEvacuateInProgress,
		},
		{
			name: "requesting counts as in progress",
			vmms: vmms(withCondition(testVMM("a", v1alpha1.MigrationTypeLive, time.Minute),
				v1alpha1.VMMConditionTypeInitiated, metav1.ConditionUnknown, v1alpha1.VMMConditionReasonInitiatedRequesting)),
			wantStatus: metav1.ConditionTrue, wantReason: v1alpha1.ConditionReasonMigratingLiveInProgress,
		},
		{
			name: "active migration wins over skipped and finished ones",
			vmms: vmms(
				finishedVMM("done", succeeded, v1alpha1.VMMConditionReasonSucceededCompleted, time.Minute),
				activeVMM("a", v1alpha1.MigrationTypeCold),
				finishedVMM("skipped", skipped, v1alpha1.VMMConditionReasonSkippedAlreadyMigrating, 0),
			),
			wantStatus: metav1.ConditionTrue, wantReason: v1alpha1.ConditionReasonMigratingColdInProgress,
		},
		{
			name: "most recent finished migration decides",
			vmms: vmms(
				finishedVMM("old", failed, v1alpha1.VMMConditionReasonFailedNovaError, time.Hour),
				finishedVMM("new", succeeded, v1alpha1.VMMConditionReasonSucceededCompleted, time.Minute),
			),
			wantStatus: metav1.ConditionFalse, wantReason: v1alpha1.ConditionReasonMigratingCompleted,
		},
		{
			name: "failed migration",
			vmms: vmms(
				finishedVMM("old", succeeded, v1alpha1.VMMConditionReasonSucceededCompleted, time.Hour),
				finishedVMM("new", failed, v1alpha1.VMMConditionReasonFailedTimeout, time.Minute),
			),
			wantStatus: metav1.ConditionFalse, wantReason: v1alpha1.ConditionReasonMigratingNovaError,
		},
		{
			name:    "skipped migrations are ignored",
			current: migratingFalse,
			vmms:    vmms(finishedVMM("skipped", skipped, v1alpha1.VMMConditionReasonSkippedVMBusy, 0)),
			wantNil: true,
		},
		{
			name:    "deleting migrations are ignored",
			current: migratingFalse,
			vmms:    vmms(deleting),
			wantNil: true,
		},
		{
			name:    "not yet processed migrations are ignored",
			current: migratingFalse,
			vmms:    vmms(testVMM("new", v1alpha1.MigrationTypeLive, 0)),
			wantNil: true,
		},
		{
			name:    "last outcome survives garbage collection",
			current: migratingFalse,
			wantNil: true,
		},
		{
			name:       "vanished active migration clears migrating",
			current:    migratingTrue,
			wantStatus: metav1.ConditionFalse, wantReason: v1alpha1.ConditionReasonMigratingNotMigrating,
		},
		{
			name:       "missing condition is initialized",
			wantStatus: metav1.ConditionFalse, wantReason: v1alpha1.ConditionReasonMigratingNotMigrating,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := migratingCondition(tt.current, tt.vmms)
			if tt.wantNil {
				if got != nil {
					t.Fatalf("got %+v, want the current condition kept", got)
				}
				return
			}
			if got == nil || got.Type != v1alpha1.ConditionTypeMigrating || got.Status != tt.wantStatus || got.Reason != tt.wantReason {
				t.Fatalf("got %+v, want %s/%s", got, tt.wantStatus, tt.wantReason)
			}
		})
	}
}

func TestVMMLifecycleChanged(t *testing.T) {
	base := activeVMM("a", v1alpha1.MigrationTypeLive)

	progress := base.DeepCopy()
	progress.Status.Nova = &v1alpha1.NovaMigrationStatus{Status: "running", LastSyncTime: &metav1.Time{Time: testMigrationNow}}
	progress.Status.DeletionTime = &metav1.Time{Time: testMigrationNow}
	progress.Status.Conditions[1].Message = "nova reports migration status \"running\""
	if vmmLifecycleChanged(base, progress) {
		t.Error("progress-only update counted as lifecycle change")
	}

	done := withCondition(base.DeepCopy(), v1alpha1.VMMConditionTypeSucceeded, metav1.ConditionTrue, v1alpha1.VMMConditionReasonSucceededCompleted)
	if !vmmLifecycleChanged(base, done) {
		t.Error("new terminal condition not detected")
	}
	confirming := withCondition(base.DeepCopy(), v1alpha1.VMMConditionTypeMigrating, metav1.ConditionTrue, v1alpha1.VMMConditionReasonMigratingConfirming)
	if !vmmLifecycleChanged(base, confirming) {
		t.Error("reason change not detected")
	}
}

// newMigratingController returns a VM controller with migration watching
// enabled, seeded with a VM, its active server and the given migrations
// (including their status).
func newMigratingController(t *testing.T, objs ...v1alpha1.VirtualMachineMigration) *Controller {
	t.Helper()
	scheme := newTestScheme(t)
	cl := newTestClient(t, scheme, &v1alpha1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: testVMUUID}})
	for i := range objs {
		obj := objs[i].DeepCopy()
		status := obj.Status
		if err := cl.Create(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
		obj.Status = status
		if err := cl.Status().Update(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
	}
	return &Controller{
		Client: cl,
		Scheme: scheme,
		OpenStack: &fakeOpenStackClient{
			result:  []servers.Server{{ID: testVMUUID, Status: "ACTIVE", Host: "compute-1", Flavor: map[string]any{"id": "f"}}},
			flavors: map[string]*flavors.Flavor{"f": qemuFlavor("f", 2, 2048)},
		},
		WatchMigrations: true,
	}
}

func TestController_Reconcile_propagatesMigrating(t *testing.T) {
	c := newMigratingController(t, *activeVMM("live", v1alpha1.MigrationTypeLive))

	if _, err := c.Reconcile(context.Background(), request()); err != nil {
		t.Fatal(err)
	}
	got := getVM(t, c)
	cond := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionTypeMigrating)
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != v1alpha1.ConditionReasonMigratingLiveInProgress {
		t.Fatalf("migrating condition = %+v, want True/LiveInProgress", cond)
	}

	// The migration finishes: the VM reflects the outcome on the next reconcile.
	var vmm v1alpha1.VirtualMachineMigration
	if err := c.Get(context.Background(), reconcileRequest("live").NamespacedName, &vmm); err != nil {
		t.Fatal(err)
	}
	withCondition(&vmm, v1alpha1.VMMConditionTypeMigrating, metav1.ConditionFalse, v1alpha1.VMMConditionReasonMigratingFinished)
	withCondition(&vmm, v1alpha1.VMMConditionTypeSucceeded, metav1.ConditionTrue, v1alpha1.VMMConditionReasonSucceededCompleted)
	if err := c.Status().Update(context.Background(), &vmm); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Reconcile(context.Background(), request()); err != nil {
		t.Fatal(err)
	}
	got = getVM(t, c)
	cond = meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionTypeMigrating)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != v1alpha1.ConditionReasonMigratingCompleted {
		t.Fatalf("migrating condition = %+v, want False/Completed", cond)
	}
}

func TestController_Reconcile_noMigratingWithoutWatch(t *testing.T) {
	c := newMigratingController(t, *activeVMM("live", v1alpha1.MigrationTypeLive))
	c.WatchMigrations = false
	if _, err := c.Reconcile(context.Background(), request()); err != nil {
		t.Fatal(err)
	}
	got := getVM(t, c)
	if cond := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionTypeMigrating); cond != nil {
		t.Fatalf("migrating condition set without migration watching: %+v", cond)
	}
}

func TestMigrationToVM(t *testing.T) {
	got := migrationToVM(context.Background(), testVMM("a", v1alpha1.MigrationTypeLive, 0))
	if len(got) != 1 || got[0].Name != testVMUUID {
		t.Fatalf("requests = %+v", got)
	}
	if got := migrationToVM(context.Background(), testVM()); got != nil {
		t.Fatalf("non-migration mapped to %+v", got)
	}
}

func TestMigrationLifecyclePredicate(t *testing.T) {
	p := migrationLifecyclePredicate()
	base := activeVMM("a", v1alpha1.MigrationTypeLive)
	progress := base.DeepCopy()
	progress.Status.Nova = &v1alpha1.NovaMigrationStatus{Status: "running"}
	done := withCondition(base.DeepCopy(), v1alpha1.VMMConditionTypeSucceeded, metav1.ConditionTrue, v1alpha1.VMMConditionReasonSucceededCompleted)

	if !p.Create(event.CreateEvent{Object: base}) || !p.Delete(event.DeleteEvent{Object: base}) {
		t.Error("create/delete must fire")
	}
	if p.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: progress}) {
		t.Error("progress-only update fired")
	}
	if !p.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: done}) {
		t.Error("terminal transition did not fire")
	}
}

func TestVMMigrationSignals(t *testing.T) {
	vm := func(status, host, intent string) *v1alpha1.VirtualMachine {
		v := testVM()
		v.Status.Nova = &v1alpha1.NovaStatus{Status: status, Host: host}
		if intent != "" {
			v.Spec.Cortex = &v1alpha1.CortexSpec{SchedulingIntent: intent}
		}
		return v
	}
	tests := []struct {
		name                    string
		oldVM, newVM            *v1alpha1.VirtualMachine
		wantChanged, wantStarts bool
	}{
		{"nothing relevant", vm("ACTIVE", "a", ""), vm("ACTIVE", "a", ""), false, false},
		{"host changed", vm("ACTIVE", "a", ""), vm("ACTIVE", "b", ""), true, false},
		{"started migrating", vm("ACTIVE", "a", ""), vm("MIGRATING", "a", ""), true, true},
		{"finished migrating", vm("MIGRATING", "a", ""), vm("ACTIVE", "b", ""), true, false},
		{"cortex intent changed", vm("ACTIVE", "a", ""), vm("ACTIVE", "a", "live-migration"), true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			changed, starts := vmMigrationSignals(tt.oldVM, tt.newVM)
			if changed != tt.wantChanged || starts != tt.wantStarts {
				t.Fatalf("got (%v, %v), want (%v, %v)", changed, starts, tt.wantChanged, tt.wantStarts)
			}
		})
	}

	// Condition-only writes by the VM controller never count.
	withConds := vm("ACTIVE", "a", "")
	meta.SetStatusCondition(&withConds.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionTypeMigrating, Status: metav1.ConditionTrue, Reason: "x"})
	if changed, _ := vmMigrationSignals(vm("ACTIVE", "a", ""), withConds); changed {
		t.Error("condition-only update counted")
	}
}

func TestMigrationController_vmEventHandler(t *testing.T) {
	active := activeVMM("active", v1alpha1.MigrationTypeLive)
	done := finishedVMM("done", v1alpha1.VMMConditionTypeSucceeded, v1alpha1.VMMConditionReasonSucceededCompleted, time.Minute)
	c := newMigrationController(t, &fakeOpenStackClient{}, testVM(), active, done)
	c.Sync = &MigrationSync{trigger: make(chan string, 1)}
	q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	defer q.ShutDown()

	oldVM, newVM := testVM(), testVM()
	newVM.Status.Nova = &v1alpha1.NovaStatus{Status: "MIGRATING"}
	c.vmEventHandler().Update(context.Background(), event.UpdateEvent{ObjectOld: oldVM, ObjectNew: newVM}, q)

	if q.Len() != 1 {
		t.Fatalf("enqueued %d migrations, want only the non-terminal one", q.Len())
	}
	if item, _ := q.Get(); item.Name != "active" {
		t.Errorf("enqueued %q, want active", item.Name)
	}
	select {
	case vm := <-c.Sync.trigger:
		if vm != testVMUUID {
			t.Errorf("triggered adoption for %q", vm)
		}
	default:
		t.Error("no adoption triggered although nova reports the server migrating")
	}
}

// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package nova

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/flavors"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/migrations"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/cobaltcore-dev/vm-operator/api/v1alpha1"
)

// testMigrationNow is the fixed clock used by the migration tests.
var testMigrationNow = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

// testVM returns a VirtualMachine fixture named testVMUUID.
func testVM() *v1alpha1.VirtualMachine {
	return &v1alpha1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: testVMUUID},
		Spec:       v1alpha1.VMSpec{Region: "qa-de-1", AZ: "qa-de-1a"},
	}
}

// testVMM returns a migration of testVMUUID created age before
// testMigrationNow.
func testVMM(name string, t v1alpha1.MigrationType, age time.Duration) *v1alpha1.VirtualMachineMigration {
	return &v1alpha1.VirtualMachineMigration{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			CreationTimestamp: metav1.NewTime(testMigrationNow.Add(-age)),
		},
		Spec: v1alpha1.VMMSpec{VirtualMachineName: testVMUUID, Type: t},
	}
}

// novaRecord returns a Nova migration record of testVMUUID.
func novaRecord(uuid, novaType, status string, created time.Time) migrations.Migration {
	return migrations.Migration{
		ID:            created.Unix(),
		UUID:          uuid,
		InstanceID:    testVMUUID,
		MigrationType: novaType,
		Status:        status,
		SourceCompute: "node001",
		DestCompute:   "node002",
		CreatedAt:     created,
		UpdatedAt:     created,
	}
}

// newMigrationController builds a controller with a fixed clock.
func newMigrationController(t *testing.T, os *fakeOpenStackClient, objs ...client.Object) *MigrationController {
	t.Helper()
	scheme := newTestScheme(t)
	return &MigrationController{
		Client:    newTestClient(t, scheme, objs...),
		Scheme:    scheme,
		OpenStack: os,
		now:       func() time.Time { return testMigrationNow },
	}
}

// reconcileVMM reconciles the named migration and returns its stored state.
func reconcileVMM(t *testing.T, c *MigrationController, name string) (ctrl.Result, *v1alpha1.VirtualMachineMigration) {
	t.Helper()
	res, err := c.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
	if err != nil {
		t.Fatalf("Reconcile(%s) returned error: %v", name, err)
	}
	return res, getVMM(t, c.Client, name)
}

func getVMM(t *testing.T, c client.Client, name string) *v1alpha1.VirtualMachineMigration {
	t.Helper()
	var vmm v1alpha1.VirtualMachineMigration
	if err := c.Get(context.Background(), types.NamespacedName{Name: name}, &vmm); err != nil {
		t.Fatalf("getting VirtualMachineMigration %s: %v", name, err)
	}
	return &vmm
}

// wantCondition fails the test unless vmm carries the condition with the given
// status and reason.
func wantCondition(t *testing.T, vmm *v1alpha1.VirtualMachineMigration, condType string, status metav1.ConditionStatus, reason string) {
	t.Helper()
	cond := meta.FindStatusCondition(vmm.Status.Conditions, condType)
	if cond == nil {
		t.Fatalf("condition %s missing, conditions: %+v", condType, vmm.Status.Conditions)
	}
	if cond.Status != status || cond.Reason != reason {
		t.Fatalf("condition %s = %s/%s (%s), want %s/%s", condType, cond.Status, cond.Reason, cond.Message, status, reason)
	}
}

// recordOnAction makes the fake Nova record a migration for every request.
func recordOnAction(uuid, novaType string) func(f *fakeOpenStackClient, a fakeMigrationAction) {
	return func(f *fakeOpenStackClient, _ fakeMigrationAction) {
		f.migrations = append(f.migrations, novaRecord(uuid, novaType, "queued", testMigrationNow))
	}
}

func idleServer() []servers.Server {
	return []servers.Server{{ID: testVMUUID, Host: "node001"}}
}

func TestMigrationController_LiveMigrationLifecycle(t *testing.T) {
	os := &fakeOpenStackClient{result: idleServer(), onAction: recordOnAction("m-1", novaMigrationTypeLive)}
	vmm := testVMM("live", v1alpha1.MigrationTypeLive, time.Minute)
	vmm.Spec.TargetHost = &v1alpha1.HostRef{Name: "node002"}
	c := newMigrationController(t, os, testVM(), vmm)

	// Admission: the request is sent once and Requesting is persisted.
	_, got := reconcileVMM(t, c, "live")
	if len(os.actions) != 1 || os.actions[0].method != apiMethodLiveMigrateServer {
		t.Fatalf("actions = %+v, want one live migration", os.actions)
	}
	if os.actions[0].host == nil || *os.actions[0].host != "node002" {
		t.Errorf("target host = %v, want node002", os.actions[0].host)
	}
	wantCondition(t, got, v1alpha1.VMMConditionTypeInitiated, metav1.ConditionUnknown, v1alpha1.VMMConditionReasonInitiatedRequesting)
	if got.Status.StartTime == nil || got.Status.SourceHost == nil || got.Status.SourceHost.Name != "node001" {
		t.Errorf("start time / source host not recorded: %+v", got.Status)
	}
	if got.Labels[v1alpha1.LabelVirtualMachine] != testVMUUID || got.Labels[v1alpha1.LabelOrigin] != v1alpha1.MigrationOriginUser ||
		got.Labels[v1alpha1.LabelAZ] != "qa-de-1a" || got.Labels[v1alpha1.LabelRegion] != "qa-de-1" {
		t.Errorf("labels = %v", got.Labels)
	}

	// Correlation: the Nova record is claimed, the request is not repeated.
	res, got := reconcileVMM(t, c, "live")
	if len(os.actions) != 1 {
		t.Fatalf("request repeated: %+v", os.actions)
	}
	wantCondition(t, got, v1alpha1.VMMConditionTypeInitiated, metav1.ConditionTrue, v1alpha1.VMMConditionReasonInitiatedAccepted)
	wantCondition(t, got, v1alpha1.VMMConditionTypeMigrating, metav1.ConditionTrue, v1alpha1.VMMConditionReasonMigratingInProgress)
	if got.Status.Nova == nil || got.Status.Nova.UUID != "m-1" || got.Status.Nova.Status != "queued" {
		t.Errorf("nova status = %+v", got.Status.Nova)
	}
	if res.RequeueAfter != DefaultMigrationPollInterval {
		t.Errorf("RequeueAfter = %v, want poll interval", res.RequeueAfter)
	}

	// Completion: the completion time is taken from Nova.
	finished := testMigrationNow.Add(-30 * time.Second)
	os.migrations[0].Status = "completed"
	os.migrations[0].UpdatedAt = finished
	res, got = reconcileVMM(t, c, "live")
	if got.Status.CompletionTime == nil || !got.Status.CompletionTime.Time.Equal(finished) {
		t.Errorf("completion time = %v, want nova update time %v", got.Status.CompletionTime, finished)
	}
	wantCondition(t, got, v1alpha1.VMMConditionTypeSucceeded, metav1.ConditionTrue, v1alpha1.VMMConditionReasonSucceededCompleted)
	wantCondition(t, got, v1alpha1.VMMConditionTypeMigrating, metav1.ConditionFalse, v1alpha1.VMMConditionReasonMigratingFinished)
	if got.Status.TargetHost == nil || got.Status.TargetHost.Name != "node002" || got.Status.CompletionTime == nil {
		t.Errorf("target host / completion time not recorded: %+v", got.Status)
	}
	if res != (ctrl.Result{}) {
		t.Errorf("terminal migration requeued: %+v", res)
	}

	// Terminal migrations are left alone.
	reconcileVMM(t, c, "live")
	if len(os.actions) != 1 {
		t.Fatalf("terminal migration sent another request")
	}
}

func TestMigrationController_ConcurrentMigrationIsSkipped(t *testing.T) {
	os := &fakeOpenStackClient{result: idleServer(), onAction: recordOnAction("m-1", novaMigrationTypeLive)}
	older := testVMM("older", v1alpha1.MigrationTypeLive, 2*time.Minute)
	newer := testVMM("newer", v1alpha1.MigrationTypeLive, time.Minute)
	c := newMigrationController(t, os, testVM(), older, newer)

	// The newer migration is skipped in favour of the older one, even before
	// the older one started.
	_, got := reconcileVMM(t, c, "newer")
	wantCondition(t, got, v1alpha1.VMMConditionTypeSkipped, metav1.ConditionTrue, v1alpha1.VMMConditionReasonSkippedAlreadyMigrating)
	if !got.IsTerminal() || got.Status.CompletionTime == nil {
		t.Fatalf("skipped migration is not terminal: %+v", got.Status)
	}
	if len(os.actions) != 0 {
		t.Fatalf("skipped migration sent a request: %+v", os.actions)
	}

	reconcileVMM(t, c, "older")
	if len(os.actions) != 1 {
		t.Fatalf("older migration not started: %+v", os.actions)
	}

	// A migration requested while the older one is in flight is skipped too.
	if err := c.Create(context.Background(), testVMM("latest", v1alpha1.MigrationTypeLive, 0)); err != nil {
		t.Fatal(err)
	}
	_, got = reconcileVMM(t, c, "latest")
	wantCondition(t, got, v1alpha1.VMMConditionTypeSkipped, metav1.ConditionTrue, v1alpha1.VMMConditionReasonSkippedAlreadyMigrating)
	if len(os.actions) != 1 {
		t.Fatalf("skipped migration sent a request: %+v", os.actions)
	}
}

func TestMigrationController_SkippedForUntrackedNovaMigration(t *testing.T) {
	// The migration only exists in Nova, no resource tracks it (yet).
	os := &fakeOpenStackClient{
		result:     idleServer(),
		migrations: []migrations.Migration{novaRecord("m-ext", novaMigrationTypeLive, "running", testMigrationNow.Add(-time.Minute))},
	}
	c := newMigrationController(t, os, testVM(), testVMM("mine", v1alpha1.MigrationTypeLive, time.Minute))

	c.Sync = &MigrationSync{trigger: make(chan string, 1)}

	_, got := reconcileVMM(t, c, "mine")
	wantCondition(t, got, v1alpha1.VMMConditionTypeSkipped, metav1.ConditionTrue, v1alpha1.VMMConditionReasonSkippedAlreadyMigrating)
	if len(os.actions) != 0 {
		t.Fatalf("request sent despite ongoing nova migration: %+v", os.actions)
	}
	// The ongoing nova migration is adopted right away.
	select {
	case vm := <-c.Sync.trigger:
		if vm != testVMUUID {
			t.Errorf("triggered adoption for %q", vm)
		}
	default:
		t.Error("no adoption triggered for the ongoing nova migration")
	}
}

func TestMigrationController_SkippedForColdMigrationAwaitingConfirm(t *testing.T) {
	// VERIFY_RESIZE has no task state; only the migration record reveals it.
	os := &fakeOpenStackClient{
		result:     []servers.Server{{ID: testVMUUID, Status: "VERIFY_RESIZE"}},
		migrations: []migrations.Migration{novaRecord("m-ext", novaMigrationTypeCold, "finished", testMigrationNow.Add(-time.Minute))},
	}
	c := newMigrationController(t, os, testVM(), testVMM("mine", v1alpha1.MigrationTypeLive, time.Minute))

	_, got := reconcileVMM(t, c, "mine")
	wantCondition(t, got, v1alpha1.VMMConditionTypeSkipped, metav1.ConditionTrue, v1alpha1.VMMConditionReasonSkippedAlreadyMigrating)
}

func TestMigrationController_SkippedForResize(t *testing.T) {
	os := &fakeOpenStackClient{
		result:     idleServer(),
		migrations: []migrations.Migration{novaRecord("m-resize", novaMigrationTypeResize, "migrating", testMigrationNow.Add(-time.Minute))},
	}
	c := newMigrationController(t, os, testVM(), testVMM("mine", v1alpha1.MigrationTypeLive, time.Minute))

	_, got := reconcileVMM(t, c, "mine")
	wantCondition(t, got, v1alpha1.VMMConditionTypeSkipped, metav1.ConditionTrue, v1alpha1.VMMConditionReasonSkippedVMBusy)
}

func TestMigrationController_StaleNovaRecordDoesNotBlock(t *testing.T) {
	stale := testMigrationNow.Add(-DefaultMigrationTimeout - time.Hour)
	os := &fakeOpenStackClient{
		result:     idleServer(),
		migrations: []migrations.Migration{novaRecord("m-stale", novaMigrationTypeLive, "running", stale)},
		onAction:   recordOnAction("m-1", novaMigrationTypeLive),
	}
	os.migrations[0].UpdatedAt = testMigrationNow // still listed by changes-since
	c := newMigrationController(t, os, testVM(), testVMM("mine", v1alpha1.MigrationTypeLive, time.Minute))

	_, got := reconcileVMM(t, c, "mine")
	wantCondition(t, got, v1alpha1.VMMConditionTypeInitiated, metav1.ConditionUnknown, v1alpha1.VMMConditionReasonInitiatedRequesting)
}

// racingOpenStackClient simulates a migration started in Nova between the
// pre-call check and the request, which Nova then rejects with a conflict.
type racingOpenStackClient struct {
	*fakeOpenStackClient
	raceRecord *migrations.Migration
}

func (f *racingOpenStackClient) LiveMigrateServer(context.Context, string, *string, *bool) error {
	if f.raceRecord != nil {
		f.migrations = append(f.migrations, *f.raceRecord)
	}
	return gophercloud.ErrUnexpectedResponseCode{Actual: http.StatusConflict}
}

func TestMigrationController_ConflictWithRacingMigration(t *testing.T) {
	t.Run("racing migration skips", func(t *testing.T) {
		race := novaRecord("m-race", novaMigrationTypeLive, "queued", testMigrationNow)
		os := &racingOpenStackClient{fakeOpenStackClient: &fakeOpenStackClient{result: idleServer()}, raceRecord: &race}
		c := newMigrationController(t, os.fakeOpenStackClient, testVM(), testVMM("mine", v1alpha1.MigrationTypeLive, time.Minute))
		c.OpenStack = os
		_, got := reconcileVMM(t, c, "mine")
		wantCondition(t, got, v1alpha1.VMMConditionTypeSkipped, metav1.ConditionTrue, v1alpha1.VMMConditionReasonSkippedAlreadyMigrating)
		wantCondition(t, got, v1alpha1.VMMConditionTypeInitiated, metav1.ConditionFalse, v1alpha1.VMMConditionReasonInitiatedRejected)
	})
	t.Run("plain conflict fails", func(t *testing.T) {
		os := &racingOpenStackClient{fakeOpenStackClient: &fakeOpenStackClient{result: idleServer()}}
		c := newMigrationController(t, os.fakeOpenStackClient, testVM(), testVMM("mine", v1alpha1.MigrationTypeLive, time.Minute))
		c.OpenStack = os
		_, got := reconcileVMM(t, c, "mine")
		wantCondition(t, got, v1alpha1.VMMConditionTypeFailed, metav1.ConditionTrue, v1alpha1.VMMConditionReasonFailedNovaRejected)
	})
}

func TestMigrationController_OtherVMsAreIndependent(t *testing.T) {
	os := &fakeOpenStackClient{result: idleServer()}
	other := testVMM("other-vm", v1alpha1.MigrationTypeLive, time.Hour)
	other.Spec.VirtualMachineName = "00000000-0000-0000-0000-000000000099"
	c := newMigrationController(t, os, testVM(), other, testVMM("mine", v1alpha1.MigrationTypeLive, time.Minute))

	_, got := reconcileVMM(t, c, "mine")
	wantCondition(t, got, v1alpha1.VMMConditionTypeInitiated, metav1.ConditionUnknown, v1alpha1.VMMConditionReasonInitiatedRequesting)
}

func TestMigrationController_ResumeDoesNotRepeatRequest(t *testing.T) {
	os := &fakeOpenStackClient{
		result: idleServer(),
		migrations: []migrations.Migration{
			// A record of an earlier migration that another resource tracks.
			novaRecord("m-old", novaMigrationTypeLive, "completed", testMigrationNow.Add(-30*time.Second)),
			novaRecord("m-new", novaMigrationTypeLive, "running", testMigrationNow.Add(-10*time.Second)),
		},
	}
	vmm := testVMM("resume", v1alpha1.MigrationTypeLive, time.Minute)
	vmm.Status.StartTime = &metav1.Time{Time: testMigrationNow.Add(-20 * time.Second)}
	vmm.Status.Conditions = []metav1.Condition{{
		Type: v1alpha1.VMMConditionTypeInitiated, Status: metav1.ConditionUnknown,
		Reason: v1alpha1.VMMConditionReasonInitiatedRequesting, LastTransitionTime: metav1.Now(),
	}}
	claimer := testVMM("claimer", v1alpha1.MigrationTypeLive, time.Hour)
	claimer.Status.Nova = &v1alpha1.NovaMigrationStatus{UUID: "m-old"}
	claimer.Status.Conditions = []metav1.Condition{{
		Type: v1alpha1.VMMConditionTypeSucceeded, Status: metav1.ConditionTrue,
		Reason: v1alpha1.VMMConditionReasonSucceededCompleted, LastTransitionTime: metav1.Now(),
	}}
	c := newMigrationController(t, os, testVM(), vmm, claimer)

	_, got := reconcileVMM(t, c, "resume")
	if len(os.actions) != 0 {
		t.Fatalf("request repeated on resume: %+v", os.actions)
	}
	wantCondition(t, got, v1alpha1.VMMConditionTypeInitiated, metav1.ConditionTrue, v1alpha1.VMMConditionReasonInitiatedAccepted)
	if got.Status.Nova.UUID != "m-new" {
		t.Errorf("claimed %q, want m-new", got.Status.Nova.UUID)
	}
}

func TestMigrationController_RequestNeverRecorded(t *testing.T) {
	os := &fakeOpenStackClient{result: idleServer()}
	vmm := testVMM("lost", v1alpha1.MigrationTypeLive, time.Hour)
	vmm.Status.StartTime = &metav1.Time{Time: testMigrationNow.Add(-migrationAcceptGrace - time.Second)}
	vmm.Status.Conditions = []metav1.Condition{{
		Type: v1alpha1.VMMConditionTypeInitiated, Status: metav1.ConditionUnknown,
		Reason: v1alpha1.VMMConditionReasonInitiatedRequesting, LastTransitionTime: metav1.Now(),
	}}
	c := newMigrationController(t, os, testVM(), vmm)

	_, got := reconcileVMM(t, c, "lost")
	wantCondition(t, got, v1alpha1.VMMConditionTypeFailed, metav1.ConditionTrue, v1alpha1.VMMConditionReasonFailedNovaError)
	if len(os.actions) != 0 {
		t.Fatalf("request repeated: %+v", os.actions)
	}
}

func TestMigrationController_RequestNotRecordedYetWhileServerBusy(t *testing.T) {
	os := &fakeOpenStackClient{result: []servers.Server{{ID: testVMUUID, TaskState: "migrating"}}}
	vmm := testVMM("slow", v1alpha1.MigrationTypeLive, time.Hour)
	vmm.Status.StartTime = &metav1.Time{Time: testMigrationNow.Add(-migrationAcceptGrace - time.Second)}
	vmm.Status.Conditions = []metav1.Condition{{
		Type: v1alpha1.VMMConditionTypeInitiated, Status: metav1.ConditionUnknown,
		Reason: v1alpha1.VMMConditionReasonInitiatedRequesting, LastTransitionTime: metav1.Now(),
	}}
	c := newMigrationController(t, os, testVM(), vmm)

	res, got := reconcileVMM(t, c, "slow")
	if got.IsTerminal() || res.RequeueAfter == 0 {
		t.Fatalf("busy server should keep the migration requesting: %+v", got.Status.Conditions)
	}
}

func TestMigrationController_Rejected(t *testing.T) {
	os := &fakeOpenStackClient{
		result:    idleServer(),
		actionErr: gophercloud.ErrUnexpectedResponseCode{Actual: http.StatusBadRequest},
	}
	c := newMigrationController(t, os, testVM(), testVMM("rejected", v1alpha1.MigrationTypeLive, time.Minute))

	_, got := reconcileVMM(t, c, "rejected")
	wantCondition(t, got, v1alpha1.VMMConditionTypeInitiated, metav1.ConditionFalse, v1alpha1.VMMConditionReasonInitiatedRejected)
	wantCondition(t, got, v1alpha1.VMMConditionTypeFailed, metav1.ConditionTrue, v1alpha1.VMMConditionReasonFailedNovaRejected)
}

func TestMigrationController_UnknownOutcomeKeepsLooking(t *testing.T) {
	os := &fakeOpenStackClient{result: idleServer(), actionErr: errors.New("connection reset")}
	c := newMigrationController(t, os, testVM(), testVMM("unknown", v1alpha1.MigrationTypeLive, time.Minute))

	_, got := reconcileVMM(t, c, "unknown")
	wantCondition(t, got, v1alpha1.VMMConditionTypeInitiated, metav1.ConditionUnknown, v1alpha1.VMMConditionReasonInitiatedRequesting)
	if got.IsTerminal() {
		t.Fatalf("unknown outcome must not fail the migration")
	}

	// The next pass looks for the record instead of sending another request.
	os.actionErr = nil
	reconcileVMM(t, c, "unknown")
	if len(os.actions) != 1 {
		t.Fatalf("request repeated: %+v", os.actions)
	}
}

func TestMigrationController_SkippedWhileServerBusy(t *testing.T) {
	os := &fakeOpenStackClient{result: []servers.Server{{ID: testVMUUID, TaskState: "resize_migrating"}}}
	c := newMigrationController(t, os, testVM(), testVMM("busy", v1alpha1.MigrationTypeLive, time.Minute))

	_, got := reconcileVMM(t, c, "busy")
	wantCondition(t, got, v1alpha1.VMMConditionTypeSkipped, metav1.ConditionTrue, v1alpha1.VMMConditionReasonSkippedVMBusy)
	if len(os.actions) != 0 {
		t.Fatalf("busy server got a request: %+v", os.actions)
	}
}

func TestMigrationController_VMGone(t *testing.T) {
	t.Run("no VirtualMachine", func(t *testing.T) {
		c := newMigrationController(t, &fakeOpenStackClient{}, testVMM("gone", v1alpha1.MigrationTypeLive, time.Minute))
		_, got := reconcileVMM(t, c, "gone")
		wantCondition(t, got, v1alpha1.VMMConditionTypeFailed, metav1.ConditionTrue, v1alpha1.VMMConditionReasonFailedVMGone)
	})
	t.Run("no nova server", func(t *testing.T) {
		c := newMigrationController(t, &fakeOpenStackClient{}, testVM(), testVMM("gone", v1alpha1.MigrationTypeLive, time.Minute))
		_, got := reconcileVMM(t, c, "gone")
		wantCondition(t, got, v1alpha1.VMMConditionTypeFailed, metav1.ConditionTrue, v1alpha1.VMMConditionReasonFailedVMGone)
	})
}

func TestMigrationController_ColdMigrationIsConfirmed(t *testing.T) {
	os := &fakeOpenStackClient{result: idleServer(), onAction: recordOnAction("m-cold", novaMigrationTypeCold)}
	c := newMigrationController(t, os, testVM(), testVMM("cold", v1alpha1.MigrationTypeCold, time.Minute))

	reconcileVMM(t, c, "cold")
	if len(os.actions) != 1 || os.actions[0].method != apiMethodMigrateServer || os.actions[0].host != nil {
		t.Fatalf("actions = %+v, want one migrate without host", os.actions)
	}
	os.migrations[0].Status = "finished"
	_, got := reconcileVMM(t, c, "cold")
	wantCondition(t, got, v1alpha1.VMMConditionTypeMigrating, metav1.ConditionTrue, v1alpha1.VMMConditionReasonMigratingConfirming)
	if os.confirms != 1 {
		t.Fatalf("confirms = %d, want 1", os.confirms)
	}
	os.migrations[0].Status = "confirmed"
	_, got = reconcileVMM(t, c, "cold")
	wantCondition(t, got, v1alpha1.VMMConditionTypeSucceeded, metav1.ConditionTrue, v1alpha1.VMMConditionReasonSucceededCompleted)
}

func TestMigrationController_ShutoffColdMigration(t *testing.T) {
	os := &fakeOpenStackClient{
		result:   []servers.Server{{ID: testVMUUID, Status: "SHUTOFF", Host: "node001", AvailabilityZone: "qa-de-1a", Flavor: map[string]any{"id": "f"}}},
		flavors:  map[string]*flavors.Flavor{"f": qemuFlavor("f", 4, 8192)},
		onAction: recordOnAction("m-cold", novaMigrationTypeCold),
	}
	conv := mustConvert(t, &os.result[0], os.flavors["f"])
	vm := conv.DeepCopy()
	vmm := testVMM("cold", v1alpha1.MigrationTypeCold, time.Minute)
	vmm.Spec.TargetHost = &v1alpha1.HostRef{Name: "node002"}
	c := newMigrationController(t, os, vm, vmm)

	_, got := reconcileVMM(t, c, "cold")
	wantCondition(t, got, v1alpha1.VMMConditionTypeInitiated, metav1.ConditionUnknown, v1alpha1.VMMConditionReasonInitiatedRequesting)
	if len(os.actions) != 1 || os.actions[0].method != apiMethodMigrateServer || os.actions[0].host == nil || *os.actions[0].host != "node002" {
		t.Fatalf("actions = %+v, want one cold migration to node002", os.actions)
	}
	if got.Status.SourceHost == nil || got.Status.SourceHost.Name != "node001" {
		t.Errorf("source host = %v, want node001", got.Status.SourceHost)
	}
	os.migrations[0].Status = "finished"
	_, got = reconcileVMM(t, c, "cold")
	wantCondition(t, got, v1alpha1.VMMConditionTypeMigrating, metav1.ConditionTrue, v1alpha1.VMMConditionReasonMigratingConfirming)
	if os.confirms != 1 {
		t.Fatalf("resize confirmations = %d, want 1", os.confirms)
	}
	os.migrations[0].Status = "confirmed"
	_, got = reconcileVMM(t, c, "cold")
	wantCondition(t, got, v1alpha1.VMMConditionTypeSucceeded, metav1.ConditionTrue, v1alpha1.VMMConditionReasonSucceededCompleted)
	if len(os.actions) != 1 {
		t.Error("cold migration request was repeated")
	}

	os.result[0].Host = "node002"
	syncer := &Controller{Client: c.Client, OpenStack: os, WatchMigrations: true}
	if _, err := syncer.Reconcile(context.Background(), request()); err != nil {
		t.Fatalf("sync migrated VM: %v", err)
	}
	moved := getVM(t, syncer)
	if moved.Status.Nova.Status != "SHUTOFF" || moved.Status.Nova.Host != "node002" || !equality.Semantic.DeepEqual(moved.Spec.Resources, vm.Spec.Resources) {
		t.Errorf("migrated shutoff VM lost state, host or resources: %+v", moved)
	}
	if cond := meta.FindStatusCondition(moved.Status.Conditions, v1alpha1.ConditionTypeMigrating); cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != v1alpha1.ConditionReasonMigratingCompleted {
		t.Errorf("VM migration condition = %+v, want False/Completed", cond)
	}
}

func TestMigrationController_Evacuation(t *testing.T) {
	os := &fakeOpenStackClient{result: idleServer(), onAction: recordOnAction("m-evac", novaMigrationTypeEvacuate)}
	vmm := testVMM("evac", v1alpha1.MigrationTypeEvacuate, time.Minute)
	vmm.Spec.TargetHost = &v1alpha1.HostRef{Name: "node003"}
	c := newMigrationController(t, os, testVM(), vmm)

	reconcileVMM(t, c, "evac")
	if len(os.actions) != 1 || os.actions[0].method != apiMethodEvacuateServer || *os.actions[0].host != "node003" {
		t.Fatalf("actions = %+v, want one evacuation to node003", os.actions)
	}
	os.migrations[0].Status = "done"
	reconcileVMM(t, c, "evac")
	_, got := reconcileVMM(t, c, "evac")
	wantCondition(t, got, v1alpha1.VMMConditionTypeSucceeded, metav1.ConditionTrue, v1alpha1.VMMConditionReasonSucceededCompleted)
}

func TestMigrationController_NovaFailures(t *testing.T) {
	for status, reason := range map[string]string{
		"error":     v1alpha1.VMMConditionReasonFailedNovaError,
		"failed":    v1alpha1.VMMConditionReasonFailedNovaError,
		"cancelled": v1alpha1.VMMConditionReasonFailedCancelled,
	} {
		t.Run(status, func(t *testing.T) {
			os := &fakeOpenStackClient{
				result:     idleServer(),
				migrations: []migrations.Migration{novaRecord("m-1", novaMigrationTypeLive, status, testMigrationNow)},
			}
			vmm := testVMM("vmm", v1alpha1.MigrationTypeLive, time.Minute)
			vmm.Status.StartTime = &metav1.Time{Time: testMigrationNow}
			vmm.Status.Nova = &v1alpha1.NovaMigrationStatus{UUID: "m-1"}
			vmm.Status.Conditions = []metav1.Condition{{
				Type: v1alpha1.VMMConditionTypeInitiated, Status: metav1.ConditionTrue,
				Reason: v1alpha1.VMMConditionReasonInitiatedAccepted, LastTransitionTime: metav1.Now(),
			}}
			c := newMigrationController(t, os, testVM(), vmm)
			_, got := reconcileVMM(t, c, "vmm")
			wantCondition(t, got, v1alpha1.VMMConditionTypeFailed, metav1.ConditionTrue, reason)
		})
	}
}

func TestMigrationController_Timeout(t *testing.T) {
	start := testMigrationNow.Add(-DefaultMigrationTimeout - time.Minute)
	os := &fakeOpenStackClient{
		result:     idleServer(),
		migrations: []migrations.Migration{novaRecord("m-1", novaMigrationTypeLive, "running", start)},
	}
	vmm := testVMM("slow", v1alpha1.MigrationTypeLive, 3*time.Hour)
	vmm.Status.StartTime = &metav1.Time{Time: start}
	vmm.Status.Nova = &v1alpha1.NovaMigrationStatus{UUID: "m-1"}
	vmm.Status.Conditions = []metav1.Condition{{
		Type: v1alpha1.VMMConditionTypeInitiated, Status: metav1.ConditionTrue,
		Reason: v1alpha1.VMMConditionReasonInitiatedAccepted, LastTransitionTime: metav1.Now(),
	}}
	c := newMigrationController(t, os, testVM(), vmm)

	_, got := reconcileVMM(t, c, "slow")
	wantCondition(t, got, v1alpha1.VMMConditionTypeFailed, metav1.ConditionTrue, v1alpha1.VMMConditionReasonFailedTimeout)
}

func TestMigrationController_TerminalStatusWinsOverTimeout(t *testing.T) {
	start := testMigrationNow.Add(-DefaultMigrationTimeout - time.Minute)
	os := &fakeOpenStackClient{
		result:     idleServer(),
		migrations: []migrations.Migration{novaRecord("m-1", novaMigrationTypeLive, "completed", start)},
	}
	vmm := testVMM("late", v1alpha1.MigrationTypeLive, 3*time.Hour)
	vmm.Status.StartTime = &metav1.Time{Time: start}
	vmm.Status.Nova = &v1alpha1.NovaMigrationStatus{UUID: "m-1"}
	vmm.Status.Conditions = []metav1.Condition{{
		Type: v1alpha1.VMMConditionTypeInitiated, Status: metav1.ConditionTrue,
		Reason: v1alpha1.VMMConditionReasonInitiatedAccepted, LastTransitionTime: metav1.Now(),
	}}
	c := newMigrationController(t, os, testVM(), vmm)

	_, got := reconcileVMM(t, c, "late")
	wantCondition(t, got, v1alpha1.VMMConditionTypeSucceeded, metav1.ConditionTrue, v1alpha1.VMMConditionReasonSucceededCompleted)
}

func TestMigrationController_AdoptedMigrationIsTracked(t *testing.T) {
	created := testMigrationNow.Add(-time.Minute)
	os := &fakeOpenStackClient{
		result:     idleServer(),
		migrations: []migrations.Migration{novaRecord("m-ext", novaMigrationTypeLive, "running", created)},
	}
	vmm := testVMM("m-ext", v1alpha1.MigrationTypeLive, 0)
	vmm.Labels = map[string]string{v1alpha1.LabelOrigin: v1alpha1.MigrationOriginNova}
	user := testVMM("user", v1alpha1.MigrationTypeLive, time.Hour) // older, but the adopted one is ongoing
	c := newMigrationController(t, os, testVM(), vmm, user)

	_, got := reconcileVMM(t, c, "m-ext")
	if len(os.actions) != 0 {
		t.Fatalf("adopted migration sent a request: %+v", os.actions)
	}
	wantCondition(t, got, v1alpha1.VMMConditionTypeInitiated, metav1.ConditionTrue, v1alpha1.VMMConditionReasonInitiatedAdopted)
	wantCondition(t, got, v1alpha1.VMMConditionTypeMigrating, metav1.ConditionTrue, v1alpha1.VMMConditionReasonMigratingInProgress)
	if got.Status.StartTime == nil || !got.Status.StartTime.Time.Equal(created) {
		t.Errorf("start time = %v, want nova creation time %v", got.Status.StartTime, created)
	}

	_, gotUser := reconcileVMM(t, c, "user")
	wantCondition(t, gotUser, v1alpha1.VMMConditionTypeSkipped, metav1.ConditionTrue, v1alpha1.VMMConditionReasonSkippedAlreadyMigrating)
}

func TestMigrationController_StatusWriteRequiresFreshState(t *testing.T) {
	// A stale read must never lead to a second request: the write-ahead status
	// patch is guarded by an optimistic lock.
	os := &fakeOpenStackClient{result: idleServer()}
	vmm := testVMM("stale", v1alpha1.MigrationTypeLive, time.Minute)
	c := newMigrationController(t, os, testVM(), vmm)

	var stale v1alpha1.VirtualMachineMigration
	if err := c.Get(context.Background(), types.NamespacedName{Name: "stale"}, &stale); err != nil {
		t.Fatal(err)
	}
	reconcileVMM(t, c, "stale") // bumps the resourceVersion.

	r := &migrationReconcile{c: c, vmm: stale.DeepCopy(), base: stale.DeepCopy(), now: metav1.NewTime(testMigrationNow)}
	r.vmm.Status.StartTime = &r.now
	if err := r.persist(context.Background()); err == nil {
		t.Fatalf("persisting on a stale resourceVersion succeeded")
	}
}

func TestBlockingSibling(t *testing.T) {
	self := testVMM("b", v1alpha1.MigrationTypeLive, time.Minute)
	sameAge := testVMM("a", v1alpha1.MigrationTypeLive, time.Minute)
	younger := testVMM("c", v1alpha1.MigrationTypeLive, 0)

	if got := blockingSibling(self, []v1alpha1.VirtualMachineMigration{*younger}); got != nil {
		t.Errorf("younger sibling blocks: %s", got.Name)
	}
	if got := blockingSibling(self, []v1alpha1.VirtualMachineMigration{*younger, *sameAge}); got == nil || got.Name != "a" {
		t.Errorf("same-age sibling with smaller name should block, got %v", got)
	}
	younger.Status.Conditions = []metav1.Condition{{Type: v1alpha1.VMMConditionTypeInitiated, Status: metav1.ConditionTrue}}
	if got := blockingSibling(self, []v1alpha1.VirtualMachineMigration{*younger}); got == nil || got.Name != "c" {
		t.Errorf("initiated sibling should block, got %v", got)
	}
}

func TestClassifyNovaMigration(t *testing.T) {
	tests := []struct {
		t      v1alpha1.MigrationType
		status string
		want   migrationPhase
	}{
		{v1alpha1.MigrationTypeLive, "running", migrationPhaseInProgress},
		{v1alpha1.MigrationTypeLive, "completed", migrationPhaseSucceeded},
		{v1alpha1.MigrationTypeLive, "error", migrationPhaseFailed},
		{v1alpha1.MigrationTypeLive, "cancelled", migrationPhaseCancelled},
		{v1alpha1.MigrationTypeCold, "finished", migrationPhaseNeedsConfirm},
		{v1alpha1.MigrationTypeCold, "confirming", migrationPhaseInProgress},
		{v1alpha1.MigrationTypeCold, "confirmed", migrationPhaseSucceeded},
		{v1alpha1.MigrationTypeCold, "reverted", migrationPhaseCancelled},
		{v1alpha1.MigrationTypeCold, "completed", migrationPhaseInProgress},
		{v1alpha1.MigrationTypeEvacuate, "done", migrationPhaseSucceeded},
		{v1alpha1.MigrationTypeEvacuate, "failed", migrationPhaseFailed},
		{v1alpha1.MigrationTypeEvacuate, "pre-migrating", migrationPhaseInProgress},
	}
	for _, tt := range tests {
		if got := classifyNovaMigration(tt.t, tt.status); got != tt.want {
			t.Errorf("classify(%s, %s) = %d, want %d", tt.t, tt.status, got, tt.want)
		}
	}
}

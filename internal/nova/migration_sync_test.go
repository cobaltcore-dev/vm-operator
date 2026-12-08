// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package nova

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/migrations"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/cobaltcore-dev/vm-operator/api/v1alpha1"
)

func newMigrationSync(t *testing.T, os *fakeOpenStackClient, objs ...client.Object) *MigrationSync {
	t.Helper()
	return &MigrationSync{
		Client:    newTestClient(t, newTestScheme(t), objs...),
		OpenStack: os,
		now:       func() time.Time { return testMigrationNow },
	}
}

func listTestMigrations(t *testing.T, c client.Client) map[string]v1alpha1.VirtualMachineMigration {
	t.Helper()
	var list v1alpha1.VirtualMachineMigrationList
	if err := c.List(context.Background(), &list); err != nil {
		t.Fatal(err)
	}
	out := map[string]v1alpha1.VirtualMachineMigration{}
	for _, item := range list.Items {
		out[item.Name] = item
	}
	return out
}

func TestMigrationSync_AdoptsWithinRetentionWindow(t *testing.T) {
	ago := func(d time.Duration) time.Time { return testMigrationNow.Add(-d) }
	stale := novaRecord("m-stale", novaMigrationTypeLive, "running", ago(DefaultMigrationTimeout+time.Minute))
	stale.UpdatedAt = ago(time.Minute) // still changing, but older than the timeout
	doneOld := novaRecord("m-done-old", novaMigrationTypeLive, "completed", ago(2*time.Hour))
	unknownVM := novaRecord("m-unknown", novaMigrationTypeCold, "migrating", ago(time.Minute))
	unknownVM.InstanceID = "00000000-0000-0000-0000-000000000099"
	os := &fakeOpenStackClient{migrations: []migrations.Migration{
		novaRecord("m-live", novaMigrationTypeLive, "running", ago(time.Minute)),
		novaRecord("m-done", novaMigrationTypeLive, "completed", ago(10*time.Minute)),
		novaRecord("m-failed", novaMigrationTypeEvacuate, "error", ago(5*time.Hour)),
		novaRecord("m-resize", novaMigrationTypeResize, "migrating", ago(time.Minute)),
		stale, doneOld, unknownVM,
	}}
	s := newMigrationSync(t, os, testVM())

	created, err := s.adopt(context.Background(), logr.Discard(), "")
	if err != nil {
		t.Fatal(err)
	}
	got := listTestMigrations(t, s.Client)
	want := []string{"m-live", "m-done", "m-failed"}
	if created != len(want) || len(got) != len(want) {
		t.Fatalf("adopted %d (%v), want %v", created, got, want)
	}
	for _, name := range want {
		if _, ok := got[name]; !ok {
			t.Errorf("%s not adopted", name)
		}
	}
	vmm := got["m-live"]
	if vmm.Spec.VirtualMachineName != testVMUUID || vmm.Spec.Type != v1alpha1.MigrationTypeLive {
		t.Errorf("spec = %+v", vmm.Spec)
	}
	if vmm.Labels[v1alpha1.LabelOrigin] != v1alpha1.MigrationOriginNova || vmm.Labels[v1alpha1.LabelAZ] != "qa-de-1a" {
		t.Errorf("labels = %v", vmm.Labels)
	}
	if got["m-failed"].Spec.Type != v1alpha1.MigrationTypeEvacuate {
		t.Errorf("m-failed type = %s", got["m-failed"].Spec.Type)
	}

	// A second pass does not adopt again.
	if created, err := s.adopt(context.Background(), logr.Discard(), ""); err != nil || created != 0 {
		t.Fatalf("second pass adopted %d (err %v)", created, err)
	}
}

func TestMigrationSync_CustomTTLs(t *testing.T) {
	os := &fakeOpenStackClient{migrations: []migrations.Migration{
		novaRecord("m-done", novaMigrationTypeLive, "completed", testMigrationNow.Add(-10*time.Minute)),
	}}
	s := newMigrationSync(t, os, testVM())
	s.SucceededTTL = 5 * time.Minute
	if created, err := s.adopt(context.Background(), logr.Discard(), ""); err != nil || created != 0 {
		t.Fatalf("migration past the succeeded ttl adopted: %d (err %v)", created, err)
	}
}

func TestMigrationSync_SingleVM(t *testing.T) {
	other := novaRecord("m-other", novaMigrationTypeLive, "running", testMigrationNow)
	other.InstanceID = "00000000-0000-0000-0000-000000000099"
	otherVM := testVM()
	otherVM.Name = other.InstanceID
	os := &fakeOpenStackClient{migrations: []migrations.Migration{
		novaRecord("m-mine", novaMigrationTypeLive, "running", testMigrationNow), other,
	}}
	s := newMigrationSync(t, os, testVM(), otherVM)

	if created, err := s.adopt(context.Background(), logr.Discard(), testVMUUID); err != nil || created != 1 {
		t.Fatalf("adopted %d (err %v), want 1", created, err)
	}
	if _, ok := listTestMigrations(t, s.Client)["m-mine"]; !ok {
		t.Fatal("migration of the triggered VM not adopted")
	}
}

func TestMigrationSync_TriggerVM(t *testing.T) {
	var nilSync *MigrationSync
	nilSync.TriggerVM(testVMUUID) // must not panic

	s := &MigrationSync{trigger: make(chan string, 1)}
	s.TriggerVM("a")
	s.TriggerVM("b") // buffer full: dropped, must not block
	if got := <-s.trigger; got != "a" {
		t.Fatalf("triggered %q, want a", got)
	}
}

func TestMigrationSync_SkipsClaimedAndRequesting(t *testing.T) {
	recent := testMigrationNow.Add(-time.Minute)
	os := &fakeOpenStackClient{migrations: []migrations.Migration{
		novaRecord("m-claimed", novaMigrationTypeLive, "running", recent),
	}}
	claimer := testVMM("user", v1alpha1.MigrationTypeLive, time.Minute)
	claimer.Status.Nova = &v1alpha1.NovaMigrationStatus{UUID: "m-claimed"}
	s := newMigrationSync(t, os, testVM(), claimer)
	if created, err := s.adopt(context.Background(), logr.Discard(), ""); err != nil || created != 0 {
		t.Fatalf("claimed migration adopted: %d (err %v)", created, err)
	}

	// A migration waiting for its record will claim it itself.
	requesting := testVMM("requesting", v1alpha1.MigrationTypeLive, time.Minute)
	requesting.Status.Conditions = []metav1.Condition{{
		Type: v1alpha1.VMMConditionTypeInitiated, Status: metav1.ConditionUnknown,
		Reason: v1alpha1.VMMConditionReasonInitiatedRequesting, LastTransitionTime: metav1.Now(),
	}}
	os.migrations = []migrations.Migration{novaRecord("m-new", novaMigrationTypeLive, "queued", recent)}
	s = newMigrationSync(t, os, testVM(), requesting)
	if created, err := s.adopt(context.Background(), logr.Discard(), ""); err != nil || created != 0 {
		t.Fatalf("migration of a requesting VM adopted: %d (err %v)", created, err)
	}
}

func TestMigrationSync_ListError(t *testing.T) {
	s := newMigrationSync(t, &fakeOpenStackClient{listErr: errors.New("nova down")}, testVM())
	if _, err := s.adopt(context.Background(), logr.Discard(), ""); err == nil {
		t.Fatal("expected error")
	}
}

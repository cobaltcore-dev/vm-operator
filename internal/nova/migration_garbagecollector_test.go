// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package nova

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/cobaltcore-dev/vm-operator/api/v1alpha1"
)

func reconcileRequest(name string) ctrl.Request {
	return ctrl.Request{NamespacedName: types.NamespacedName{Name: name}}
}

// terminalVMM returns a migration named "vmm" that reached a terminal state
// completedAgo before testMigrationNow.
func terminalVMM(condType, reason string, completedAgo time.Duration) *v1alpha1.VirtualMachineMigration {
	vmm := testVMM("vmm", v1alpha1.MigrationTypeLive, completedAgo+time.Hour)
	vmm.Status.CompletionTime = &metav1.Time{Time: testMigrationNow.Add(-completedAgo)}
	vmm.Status.Conditions = []metav1.Condition{{
		Type: condType, Status: metav1.ConditionTrue, Reason: reason, LastTransitionTime: metav1.Now(),
	}}
	return vmm
}

func newMigrationGC(t *testing.T, objs ...client.Object) *MigrationGarbageCollector {
	t.Helper()
	scheme := newTestScheme(t)
	return &MigrationGarbageCollector{
		Client: newTestClient(t, scheme, objs...),
		Scheme: scheme,
		now:    func() time.Time { return testMigrationNow },
	}
}

func TestMigrationGarbageCollector(t *testing.T) {
	succeeded := v1alpha1.VMMConditionTypeSucceeded
	failed := v1alpha1.VMMConditionTypeFailed
	tests := []struct {
		name        string
		vmm         *v1alpha1.VirtualMachineMigration
		wantDeleted bool
		wantRequeue time.Duration
	}{
		{
			name:        "succeeded within ttl",
			vmm:         terminalVMM(succeeded, v1alpha1.VMMConditionReasonSucceededCompleted, 10*time.Minute),
			wantRequeue: DefaultMigrationSucceededTTL - 10*time.Minute,
		},
		{
			name:        "succeeded past ttl",
			vmm:         terminalVMM(succeeded, v1alpha1.VMMConditionReasonSucceededCompleted, 2*time.Hour),
			wantDeleted: true,
		},
		{
			name:        "failed is kept longer",
			vmm:         terminalVMM(failed, v1alpha1.VMMConditionReasonFailedTimeout, 2*time.Hour),
			wantRequeue: DefaultMigrationFailedTTL - 2*time.Hour,
		},
		{
			name:        "failed past ttl",
			vmm:         terminalVMM(failed, v1alpha1.VMMConditionReasonFailedTimeout, 25*time.Hour),
			wantDeleted: true,
		},
		{
			name:        "skipped is retained like succeeded",
			vmm:         terminalVMM(v1alpha1.VMMConditionTypeSkipped, v1alpha1.VMMConditionReasonSkippedAlreadyMigrating, 2*time.Hour),
			wantDeleted: true,
		},
		{
			name: "not terminal",
			vmm:  testVMM("vmm", v1alpha1.MigrationTypeLive, 48*time.Hour),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gc := newMigrationGC(t, tt.vmm)
			res, err := gc.Reconcile(context.Background(), reconcileRequest("vmm"))
			if err != nil {
				t.Fatal(err)
			}
			if res.RequeueAfter != tt.wantRequeue {
				t.Errorf("RequeueAfter = %v, want %v", res.RequeueAfter, tt.wantRequeue)
			}
			items := listTestMigrations(t, gc.Client)
			if _, exists := items["vmm"]; exists == tt.wantDeleted {
				t.Fatalf("exists = %v, want deleted = %v", exists, tt.wantDeleted)
			}
			if !tt.wantDeleted && tt.vmm.IsTerminal() {
				if got := items["vmm"]; got.Status.DeletionTime == nil {
					t.Errorf("deletion time not scheduled")
				}
			}
		})
	}
}

func TestMigrationGarbageCollector_CustomTTL(t *testing.T) {
	gc := newMigrationGC(t, terminalVMM(v1alpha1.VMMConditionTypeSucceeded,
		v1alpha1.VMMConditionReasonSucceededCompleted, 10*time.Minute))
	gc.SucceededTTL = 5 * time.Minute
	if _, err := gc.Reconcile(context.Background(), reconcileRequest("vmm")); err != nil {
		t.Fatal(err)
	}
	if _, exists := listTestMigrations(t, gc.Client)["vmm"]; exists {
		t.Fatal("migration past custom ttl not pruned")
	}
}

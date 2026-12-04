// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"context"
	"testing"

	lveapi "github.com/cobaltcore-dev/libvirt-kubernetes-exporter/api/v1alpha1"
	"github.com/cobaltcore-dev/libvirt-kubernetes-exporter/pkg/crdmeta"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1alpha1 "github.com/cobaltcore-dev/vm-operator/api/v1alpha1"
)

const testUUID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	s.AddKnownTypes(schema.GroupVersion{Group: crdmeta.Group, Version: crdmeta.Version},
		&lveapi.LibvirtDomain{},
		&lveapi.LibvirtDomainList{},
	)
	return s
}

func makeVM(uuid string) *v1alpha1.VirtualMachine {
	return &v1alpha1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: uuid},
		Spec: v1alpha1.VMSpec{
			Region: "test-region",
			AZ:     "test-az",
			Resources: map[v1alpha1.ResourceName]resource.Quantity{
				v1alpha1.ResourceCPU:    resource.MustParse("2"),
				v1alpha1.ResourceMemory: resource.MustParse("4Gi"),
			},
			Nova: v1alpha1.NovaSpec{
				Ownership: v1alpha1.Ownership{Project: "proj"},
				Flavor:    v1alpha1.Flavor{Name: "m1.small"},
				Image:     v1alpha1.Image{UUID: "img-uuid"},
			},
		},
	}
}

func makeDomain(host, uuid, state string) *lveapi.LibvirtDomain {
	return &lveapi.LibvirtDomain{
		ObjectMeta: metav1.ObjectMeta{
			Name: host + "-" + uuid,
			Labels: map[string]string{
				crdmeta.LabelUUID(): uuid,
				crdmeta.LabelHost(): host,
			},
		},
		Status: lveapi.LibvirtDomainStatus{
			UUID:  uuid,
			Name:  "instance-" + uuid[:8],
			Host:  host,
			State: state,
		},
	}
}

func reconcileOnce(t *testing.T, c client.Client, uuid string) ctrl.Result {
	t.Helper()
	ctrl := &Controller{Client: c, Scheme: c.Scheme()}
	result, err := ctrl.Reconcile(context.Background(), reconcileRequest(uuid))
	if err != nil {
		t.Fatalf("Reconcile returned error: %v", err)
	}
	return result
}

func reconcileRequest(uuid string) ctrl.Request {
	return ctrl.Request{NamespacedName: types.NamespacedName{Name: uuid}}
}

func TestReconcile_VMNotFound(t *testing.T) {
	s := testScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).Build()
	// No VM in the store — should noop without error.
	reconcileOnce(t, c, testUUID)
}

func TestReconcile_NoDomains(t *testing.T) {
	s := testScheme(t)
	vm := makeVM(testUUID)
	c := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(vm).WithObjects(vm).Build()

	reconcileOnce(t, c, testUUID)

	var got v1alpha1.VirtualMachine
	if err := c.Get(context.Background(), types.NamespacedName{Name: testUUID}, &got); err != nil {
		t.Fatal(err)
	}

	cond := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionTypeLibvirtRunning)
	if cond == nil {
		t.Fatal("LibvirtRunning condition not set")
	}
	if cond.Status != metav1.ConditionFalse || cond.Reason != v1alpha1.ConditionReasonLibvirtRunningNotFound {
		t.Errorf("LibvirtRunning = %s/%s, want False/NotFound", cond.Status, cond.Reason)
	}
}

func TestReconcile_OneDomainRunning(t *testing.T) {
	s := testScheme(t)
	vm := makeVM(testUUID)
	dom := makeDomain("host1", testUUID, "running")
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(vm).
		WithObjects(vm, dom).
		Build()

	reconcileOnce(t, c, testUUID)

	var got v1alpha1.VirtualMachine
	if err := c.Get(context.Background(), types.NamespacedName{Name: testUUID}, &got); err != nil {
		t.Fatal(err)
	}

	cond := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionTypeLibvirtRunning)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		t.Errorf("LibvirtRunning = %v, want True", cond)
	}
	if got.Status.Libvirt == nil || got.Status.Libvirt.ObservedHosts["host1"].State != "running" {
		t.Errorf("ObservedHosts not populated correctly: %+v", got.Status.Libvirt)
	}
}

func TestReconcile_MultiHostNoJob(t *testing.T) {
	s := testScheme(t)
	vm := makeVM(testUUID)
	dom1 := makeDomain("host1", testUUID, "running")
	dom2 := makeDomain("host2", testUUID, "running")
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(vm).
		WithObjects(vm, dom1, dom2).
		Build()

	reconcileOnce(t, c, testUUID)

	var got v1alpha1.VirtualMachine
	if err := c.Get(context.Background(), types.NamespacedName{Name: testUUID}, &got); err != nil {
		t.Fatal(err)
	}

	runCond := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionTypeLibvirtRunning)
	if runCond == nil || runCond.Status != metav1.ConditionUnknown || runCond.Reason != v1alpha1.ConditionReasonLibvirtRunningMultiHost {
		t.Errorf("LibvirtRunning = %v, want Unknown/MultiHost", runCond)
	}
	migCond := meta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionTypeLibvirtMigrating)
	if migCond == nil || migCond.Status != metav1.ConditionUnknown || migCond.Reason != v1alpha1.ConditionReasonLibvirtMigratingMultiHostNoJob {
		t.Errorf("LibvirtMigrating = %v, want Unknown/MultiHostNoJob", migCond)
	}
}

func TestReconcile_Idempotent(t *testing.T) {
	s := testScheme(t)
	vm := makeVM(testUUID)
	dom := makeDomain("host1", testUUID, "shutoff")
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(vm).
		WithObjects(vm, dom).
		Build()

	// First reconcile.
	reconcileOnce(t, c, testUUID)
	var after1 v1alpha1.VirtualMachine
	if err := c.Get(context.Background(), types.NamespacedName{Name: testUUID}, &after1); err != nil {
		t.Fatal(err)
	}

	// Second reconcile — same state, should be a noop (no patch error).
	reconcileOnce(t, c, testUUID)
	var after2 v1alpha1.VirtualMachine
	if err := c.Get(context.Background(), types.NamespacedName{Name: testUUID}, &after2); err != nil {
		t.Fatal(err)
	}

	// ResourceVersion should not change on a noop (fake client increments on write).
	if after1.ResourceVersion != after2.ResourceVersion {
		t.Errorf("ResourceVersion changed on second reconcile: %s → %s (should be noop)",
			after1.ResourceVersion, after2.ResourceVersion)
	}
}

// Ensure reconcileRequest is exercised even without a full manager in tests.
var _ = reconcileRequest

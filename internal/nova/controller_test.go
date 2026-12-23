// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package nova

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/flavors"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/migrations"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	v1alpha1 "github.com/cobaltcore-dev/vm-operator/api/v1alpha1"
)

// testVMUUID is the Nova server uuid / VirtualMachine name used across the
// controller and cleanup tests.
const testVMUUID = "63ed64e2-27a2-4b70-9b5c-833c2a285d66"

// seedVM builds a VirtualMachine the way the controller's sync path would, by
// converting server with a managed flavor and patching the Nova fields in. Tests
// use it to construct the expected in-sync state for a given server.
func seedVM(name string, server *servers.Server) *v1alpha1.VirtualMachine {
	conv, err := ConvertToVirtualMachine(server, qemuFlavor("f", 1, 1), "")
	if err != nil {
		panic(err) // qemuFlavor is always managed.
	}
	vm := &v1alpha1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: name}}
	conv.PatchInto(vm)
	return vm
}

// fakeOpenStackClient is a stub OpenStackClient. FetchServers returns the bulk
// listing; FetchServer looks a single server up in the same slice (or honours a
// per-uuid override), so tests can drive the poll loop and Reconcile from one
// fixture.
type fakeOpenStackClient struct {
	result []servers.Server // bulk listing and single-get source
	err    error            // error returned by both methods
	calls  int              // FetchServers call count

	getErr map[string]error // optional per-uuid FetchServer errors

	flavors   map[string]*flavors.Flavor // flavors keyed by id, for FetchFlavor/FetchFlavors
	flavorErr error                      // optional FetchFlavor/FetchFlavors error

	migrations    []migrations.Migration // os-migrations records, filtered by ListMigrations
	listErr       error                  // optional ListMigrations error
	actionErr     error                  // optional error returned by migration actions
	confirmErr    error                  // optional ConfirmResize error
	actions       []fakeMigrationAction  // migration actions received, in order
	confirms      int                    // ConfirmResize call count
	onAction      func(f *fakeOpenStackClient, a fakeMigrationAction)
	statusQueries []string // statuses queried via ListMigrations
}

// fakeMigrationAction records a migration request sent to the fake.
type fakeMigrationAction struct {
	method         string
	uuid           string
	host           *string
	blockMigration *bool
}

func (f *fakeOpenStackClient) recordAction(a fakeMigrationAction) error {
	f.actions = append(f.actions, a)
	if f.actionErr != nil {
		return f.actionErr
	}
	if f.onAction != nil {
		f.onAction(f, a)
	}
	return nil
}

func (f *fakeOpenStackClient) LiveMigrateServer(_ context.Context, uuid string, host *string, block *bool) error {
	return f.recordAction(fakeMigrationAction{method: apiMethodLiveMigrateServer, uuid: uuid, host: host, blockMigration: block})
}

func (f *fakeOpenStackClient) MigrateServer(_ context.Context, uuid string, host *string) error {
	return f.recordAction(fakeMigrationAction{method: apiMethodMigrateServer, uuid: uuid, host: host})
}

func (f *fakeOpenStackClient) EvacuateServer(_ context.Context, uuid string, host *string) error {
	return f.recordAction(fakeMigrationAction{method: apiMethodEvacuateServer, uuid: uuid, host: host})
}

func (f *fakeOpenStackClient) ConfirmResize(context.Context, string) error {
	f.confirms++
	return f.confirmErr
}

func (f *fakeOpenStackClient) ListMigrations(_ context.Context, opts migrations.ListOpts) ([]migrations.Migration, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	if opts.Status != nil {
		f.statusQueries = append(f.statusQueries, *opts.Status)
	}
	var out []migrations.Migration
	for _, m := range f.migrations {
		if opts.InstanceID != nil && m.InstanceID != *opts.InstanceID {
			continue
		}
		if opts.Status != nil && m.Status != *opts.Status {
			continue
		}
		if opts.ChangesSince != nil && m.UpdatedAt.Before(*opts.ChangesSince) {
			continue
		}
		out = append(out, m)
	}
	return out, nil
}

func (f *fakeOpenStackClient) FetchServers(context.Context) ([]servers.Server, error) {
	f.calls++
	return f.result, f.err
}

func (f *fakeOpenStackClient) FetchServer(_ context.Context, uuid string) (*servers.Server, bool, error) {
	if f.err != nil {
		return nil, false, f.err
	}
	if err := f.getErr[uuid]; err != nil {
		return nil, false, err
	}
	for i := range f.result {
		if f.result[i].ID == uuid {
			return &f.result[i], true, nil
		}
	}
	return nil, false, nil
}

func (f *fakeOpenStackClient) FetchFlavor(_ context.Context, id string) (*flavors.Flavor, error) {
	if f.flavorErr != nil {
		return nil, f.flavorErr
	}
	return f.flavors[id], nil
}

func (f *fakeOpenStackClient) FetchFlavorByName(_ context.Context, name string) (*flavors.Flavor, error) {
	if f.flavorErr != nil {
		return nil, f.flavorErr
	}
	for _, fl := range f.flavors {
		if fl.Name == name {
			return fl, nil
		}
	}
	return nil, nil
}

func (f *fakeOpenStackClient) FetchFlavors(context.Context) (map[string]*flavors.Flavor, error) {
	if f.flavorErr != nil {
		return nil, f.flavorErr
	}
	return f.flavors, nil
}

// qemuFlavor is a flavor fixture whose extra specs mark it as a managed (qemu)
// hypervisor type, with the given id (also used as its name), vCPUs, and RAM (MB).
func qemuFlavor(id string, vcpus, ramMB int) *flavors.Flavor {
	return &flavors.Flavor{
		ID:         id,
		Name:       id,
		VCPUs:      vcpus,
		RAM:        ramMB,
		ExtraSpecs: map[string]string{hypervisorTypeExtraSpec: "qemu"},
	}
}

// newTestScheme builds a runtime scheme with the VM CRD registered.
func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add v1alpha1 to scheme: %v", err)
	}
	return scheme
}

// newTestClient builds a fake client seeded with the given objects, with the
// VirtualMachine status subresource enabled so Status().Patch/Update works.
func newTestClient(t *testing.T, scheme *runtime.Scheme, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&v1alpha1.VirtualMachine{}, &v1alpha1.VirtualMachineMigration{}).
		Build()
}

// drainEvents reads every uuid currently buffered on the channel.
func drainEvents(ch chan event.GenericEvent) map[string]bool {
	got := map[string]bool{}
	for {
		select {
		case evt := <-ch:
			got[evt.Object.GetName()] = true
		default:
			return got
		}
	}
}

func TestController_SetupWithManager_NilManager(t *testing.T) {
	// SetupWithManager must fail rather than panic when given no manager.
	if err := (&Controller{}).SetupWithManager(nil); err == nil {
		t.Fatal("expected SetupWithManager(nil) to return an error, got nil")
	}
}

func TestController_poll_enqueuesOutOfSyncUUIDs(t *testing.T) {
	const (
		inSync    = "11111111-1111-1111-1111-111111111111"
		outOfSync = "22222222-2222-2222-2222-222222222222"
		novaOnly  = "33333333-3333-3333-3333-333333333333"
		orphan    = "44444444-4444-4444-4444-444444444444"
	)

	scheme := newTestScheme(t)

	flavorRef := map[string]any{"id": "f"}
	// inSync: CRD already reflects the server.
	inSyncVM := seedVM(inSync, &servers.Server{ID: inSync, Status: "ACTIVE", Host: "compute-1", Flavor: flavorRef})
	// outOfSync: CRD status differs from the server.
	outVM := seedVM(outOfSync, &servers.Server{ID: outOfSync, Status: "ACTIVE", Host: "compute-1", Flavor: flavorRef})
	// orphan: CRD carries Nova fields but the server is gone.
	orphanVM := seedVM(orphan, &servers.Server{ID: orphan, Status: "ACTIVE", Host: "compute-9", Flavor: flavorRef})

	c := &Controller{
		Client: newTestClient(t, scheme, inSyncVM, outVM, orphanVM),
		OpenStack: &fakeOpenStackClient{
			result: []servers.Server{
				{ID: inSync, Status: "ACTIVE", Host: "compute-1", Flavor: flavorRef},     // unchanged
				{ID: outOfSync, Status: "SHUTOFF", Host: "compute-1", Flavor: flavorRef}, // status changed
				{ID: novaOnly, Status: "ACTIVE", Host: "compute-2", Flavor: flavorRef},   // no CRD yet
				// orphan absent from Nova
			},
			flavors: map[string]*flavors.Flavor{"f": qemuFlavor("f", 2, 2048)},
		},
		eventCh: make(chan event.GenericEvent, 8),
	}

	c.poll(context.Background(), logr.Discard())
	got := drainEvents(c.eventCh)

	for _, want := range []string{outOfSync, novaOnly, orphan} {
		if !got[want] {
			t.Errorf("expected %q to be enqueued, got %v", want, got)
		}
	}
	if got[inSync] {
		t.Errorf("in-sync uuid should not be enqueued, got %v", got)
	}
	if len(got) != 3 {
		t.Errorf("expected exactly 3 enqueued uuids, got %d: %v", len(got), got)
	}
}

func TestController_poll_toleratesFetchError(t *testing.T) {
	stub := &fakeOpenStackClient{err: errors.New("nova unreachable")}
	c := &Controller{
		Client:    newTestClient(t, newTestScheme(t)),
		OpenStack: stub,
		eventCh:   make(chan event.GenericEvent, 1),
	}

	c.poll(context.Background(), logr.Discard())

	if stub.calls != 1 {
		t.Errorf("FetchServers called %d times, want 1", stub.calls)
	}
	if got := drainEvents(c.eventCh); len(got) != 0 {
		t.Errorf("expected no events on fetch error, got %v", got)
	}
}

func TestController_poll_respectsContextCancellation(t *testing.T) {
	// With an unbuffered channel and no reader, poll must unblock when the
	// context is cancelled rather than deadlocking on the channel send.
	c := &Controller{
		Client: newTestClient(t, newTestScheme(t)),
		OpenStack: &fakeOpenStackClient{
			result:  []servers.Server{{ID: "stuck-uuid", Status: "ACTIVE", Flavor: map[string]any{"id": "f"}}},
			flavors: map[string]*flavors.Flavor{"f": qemuFlavor("f", 2, 2048)},
		},
		eventCh: make(chan event.GenericEvent),
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	done := make(chan struct{})
	go func() {
		c.poll(ctx, logr.Discard())
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("poll did not return after context cancellation")
	}
}

func TestController_Reconcile_usesServerGet(t *testing.T) {
	var serverGets int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.RawQuery != "" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		switch r.URL.Path {
		case "/servers/" + testVMUUID:
			serverGets++
			writeJSON(t, w, `{"server":{"id":"`+testVMUUID+`","status":"ACTIVE","flavor":{"id":"f"},"OS-EXT-SRV-ATTR:host":"compute-1"}}`)
		case "/flavors/f":
			writeJSON(t, w, `{"flavor":{"id":"f","name":"f","vcpus":2,"ram":2048}}`)
		case "/flavors/f/os-extra_specs":
			writeJSON(t, w, `{"extra_specs":{"`+hypervisorTypeExtraSpec+`":"qemu"}}`)
		default:
			t.Errorf("unexpected endpoint (reconcile must not list servers): %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	scheme := newTestScheme(t)
	vm := &v1alpha1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: testVMUUID}}
	c := &Controller{
		Client:    newTestClient(t, scheme, vm),
		Scheme:    scheme,
		OpenStack: newTestOpenStackClient(srv, "tok", ""),
	}
	if _, err := c.Reconcile(context.Background(), request()); err != nil {
		t.Fatalf("Reconcile error: %v", err)
	}
	if serverGets != 1 {
		t.Errorf("server GET requests = %d, want 1", serverGets)
	}
	got := getVM(t, c)
	if got.Status.Nova == nil || got.Status.Nova.Status != "ACTIVE" || got.Status.Nova.Host != "compute-1" {
		t.Errorf("status.nova = %+v, want ACTIVE on compute-1", got.Status.Nova)
	}
	assertSyncedCondition(t, &got, metav1.ConditionTrue, v1alpha1.ConditionReasonNovaSyncedOK)
}

func TestController_Reconcile_syncsExistingVM(t *testing.T) {
	const name = testVMUUID

	scheme := newTestScheme(t)
	vm := &v1alpha1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: name}}
	c := &Controller{
		Client: newTestClient(t, scheme, vm),
		Scheme: scheme,
		OpenStack: &fakeOpenStackClient{
			result: []servers.Server{
				{ID: name, Status: "ACTIVE", Host: "compute-1", TenantID: "proj", InstanceName: "web-1", Flavor: map[string]any{"id": "f"}},
			},
			flavors: map[string]*flavors.Flavor{"f": qemuFlavor("f", 2, 2048)},
		},
	}

	if _, err := c.Reconcile(context.Background(), request()); err != nil {
		t.Fatalf("Reconcile error: %v", err)
	}

	got := getVM(t, c)
	if got.Status.Nova == nil || got.Status.Nova.Status != "ACTIVE" {
		t.Errorf("status.nova = %+v, want ACTIVE", got.Status.Nova)
	}
	// Status.Host is not owned by the nova syncer (it reflects the actual runtime
	// host, derived elsewhere from libvirt/cloud-hypervisor), so it must stay unset.
	if got.Status.Host != nil {
		t.Errorf("status.host = %+v, want nil (not set by the nova syncer)", got.Status.Host)
	}
	if got.Spec.Nova.InstanceName != "web-1" || got.Spec.Nova.Ownership.Project != "proj" {
		t.Errorf("spec.nova = %+v, want instanceName web-1 / project proj", got.Spec.Nova)
	}
	if got.Status.Nova.LastSyncTime == nil {
		t.Error("expected LastSyncTime to be stamped on sync")
	}
	assertSyncedCondition(t, &got, metav1.ConditionTrue, v1alpha1.ConditionReasonNovaSyncedOK)
}

func TestController_ShutoffPowerTransitions(t *testing.T) {
	server := fullServer()
	server.AvailabilityZone = "qa-de-1a"
	server.Flavor = map[string]any{"id": "f"}
	flavor := qemuFlavor("f", 4, 8192)
	conv := mustConvert(t, server, flavor)
	vm := conv.DeepCopy()
	vm.Spec.Cortex = &v1alpha1.CortexSpec{
		SchedulingIntent:    "cold-migration",
		ScheduledGeneration: 3,
		Consumers: []v1alpha1.PlacementConsumer{{
			UUID:                 testVMUUID,
			Type:                 v1alpha1.PlacementConsumerTypeInstance,
			ResourceProviderUUID: "11111111-1111-1111-1111-111111111111",
			Resources:            map[v1alpha1.PlacementResourceClass]int64{"VCPU": 4, "MEMORY_MB": 8192},
		}},
	}
	vm.Status.Host = &v1alpha1.HostRef{Name: "compute-1"}
	vm.Status.Libvirt = &v1alpha1.LibvirtStatus{ObservedHosts: map[string]v1alpha1.LibvirtHostInfo{"compute-1": {}}}
	os := &fakeOpenStackClient{result: []servers.Server{*server}, flavors: map[string]*flavors.Flavor{"f": flavor}}
	c := &Controller{Client: newTestClient(t, newTestScheme(t), vm), OpenStack: os, eventCh: make(chan event.GenericEvent, 1)}

	for _, step := range []struct{ name, status, host string }{
		{"power off", "SHUTOFF", "compute-1"},
		{"power on", "ACTIVE", "compute-1"},
		{"power off again", "SHUTOFF", "compute-1"},
		{"move while shutoff", "SHUTOFF", "compute-2"},
	} {
		t.Run(step.name, func(t *testing.T) {
			os.result[0].Status, os.result[0].Host = step.status, step.host
			c.poll(context.Background(), logr.Discard())
			if events := drainEvents(c.eventCh); len(events) != 1 || !events[testVMUUID] {
				t.Fatalf("poll enqueued %v, want the changed VM", events)
			}
			if _, err := c.Reconcile(context.Background(), request()); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			got := getVM(t, c)
			if got.Status.Nova.Status != step.status || got.Status.Nova.Host != step.host {
				t.Errorf("status.nova = %+v, want %s on %s", got.Status.Nova, step.status, step.host)
			}
			assertSyncedCondition(t, &got, metav1.ConditionTrue, v1alpha1.ConditionReasonNovaSyncedOK)
			if !equality.Semantic.DeepEqual(got.Spec, vm.Spec) ||
				!equality.Semantic.DeepEqual(got.Status.Host, vm.Status.Host) ||
				!equality.Semantic.DeepEqual(got.Status.Libvirt, vm.Status.Libvirt) {
				t.Error("power or Nova host change altered resources, Cortex intent/allocations, or runtime observations")
			}
			if _, err := c.Reconcile(context.Background(), request()); err != nil {
				t.Fatalf("repeat Reconcile: %v", err)
			}
			if repeat := getVM(t, c); repeat.ResourceVersion != got.ResourceVersion {
				t.Error("unchanged Nova state caused a repeated write")
			}
		})
	}
}

// TestController_Reconcile_preservesCortexSpec verifies the full update path (the
// spec patch, not just PatchInto) leaves the Cortex subspec intact: the nova
// syncer owns Spec.Nova, while Spec.Cortex is owned by the Cortex placement API.
func TestController_Reconcile_preservesCortexSpec(t *testing.T) {
	const name = testVMUUID

	scheme := newTestScheme(t)
	vm := &v1alpha1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.VMSpec{
			Cortex: &v1alpha1.CortexSpec{
				SchedulingCandidates: []corev1.ObjectReference{{Kind: "Hypervisor", Name: "compute-9"}},
			},
		},
	}
	c := &Controller{
		Client: newTestClient(t, scheme, vm),
		Scheme: scheme,
		OpenStack: &fakeOpenStackClient{
			// A server whose nova fields differ from the seeded VM, forcing a spec patch.
			result: []servers.Server{
				{ID: name, Status: "ACTIVE", Host: "compute-1", TenantID: "proj", InstanceName: "web-1", Flavor: map[string]any{"id": "f"}},
			},
			flavors: map[string]*flavors.Flavor{"f": qemuFlavor("f", 2, 2048)},
		},
	}

	if _, err := c.Reconcile(context.Background(), request()); err != nil {
		t.Fatalf("Reconcile error: %v", err)
	}

	got := getVM(t, c)
	// The nova sync must have run (spec.nova patched)...
	if got.Spec.Nova.InstanceName != "web-1" {
		t.Errorf("spec.nova.instanceName = %q, want web-1 (sync did not run)", got.Spec.Nova.InstanceName)
	}
	// ...without clobbering the Cortex subspec.
	if got.Spec.Cortex == nil {
		t.Fatal("spec.cortex was cleared by the nova sync")
	}
	if len(got.Spec.Cortex.SchedulingCandidates) != 1 || got.Spec.Cortex.SchedulingCandidates[0].Name != "compute-9" {
		t.Errorf("spec.cortex.schedulingCandidates = %+v, want the seeded compute-9", got.Spec.Cortex.SchedulingCandidates)
	}
}

func TestController_Reconcile_syncsFlavorOntoExistingVM(t *testing.T) {
	const name = testVMUUID

	// An existing VM carrying no flavor must get it patched in on sync, from the
	// flavor Reconcile fetches alongside the server.
	scheme := newTestScheme(t)
	vm := &v1alpha1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: name}}
	c := &Controller{
		Client: newTestClient(t, scheme, vm),
		Scheme: scheme,
		OpenStack: &fakeOpenStackClient{
			result:  []servers.Server{{ID: name, Status: "ACTIVE", Flavor: map[string]any{"id": "flavor-uuid"}}},
			flavors: map[string]*flavors.Flavor{"flavor-uuid": qemuFlavor("flavor-uuid", 4, 8192)},
		},
	}

	if _, err := c.Reconcile(context.Background(), request()); err != nil {
		t.Fatalf("Reconcile error: %v", err)
	}

	got := getVM(t, c)
	if got.Spec.Nova.Flavor.Name != "flavor-uuid" || got.Spec.Nova.Flavor.FlavorID != "flavor-uuid" {
		t.Errorf("spec.nova.flavor = %+v, want name/id flavor-uuid", got.Spec.Nova.Flavor)
	}
}

func TestController_Reconcile_createsMissingVM(t *testing.T) {
	const name = testVMUUID

	scheme := newTestScheme(t)
	c := &Controller{
		Client: newTestClient(t, scheme), // no CRD seeded
		Scheme: scheme,
		Region: "qa-de-1",
		OpenStack: &fakeOpenStackClient{
			result: []servers.Server{{
				ID:               name,
				Status:           "BUILD",
				AvailabilityZone: "qa-de-1a",
				Host:             "compute-1",
				Flavor:           map[string]any{"id": "flavor-uuid"},
			}},
			flavors: map[string]*flavors.Flavor{"flavor-uuid": qemuFlavor("flavor-uuid", 4, 8192)},
		},
	}

	if _, err := c.Reconcile(context.Background(), request()); err != nil {
		t.Fatalf("Reconcile error: %v", err)
	}

	got := getVM(t, c)
	if got.Status.Nova == nil || got.Status.Nova.Status != "BUILD" {
		t.Errorf("created VM status.nova = %+v, want BUILD", got.Status.Nova)
	}
	// Required spec fields must be derived so the Create passes CRD validation.
	if got.Spec.AZ != "qa-de-1a" {
		t.Errorf("spec.az = %q, want qa-de-1a", got.Spec.AZ)
	}
	if got.Spec.Region != "qa-de-1" {
		t.Errorf("spec.region = %q, want qa-de-1 (from controller config)", got.Spec.Region)
	}
	if got.Spec.HypervisorType == nil || *got.Spec.HypervisorType != v1alpha1.HypervisorTypeQEMU {
		t.Errorf("spec.hypervisorType = %v, want QEMU", got.Spec.HypervisorType)
	}
	cpu := got.Spec.Resources[v1alpha1.ResourceCPU]
	if cpu.Value() != 4 {
		t.Errorf("spec.resources[cpu] = %s, want 4", cpu.String())
	}
	mem := got.Spec.Resources[v1alpha1.ResourceMemory]
	if mem.Value() != 8192*1024*1024 {
		t.Errorf("spec.resources[memory] = %s, want 8192Mi in bytes", mem.String())
	}
	// Flavor name, id, and extra specs are written from the fetched flavor.
	if got.Spec.Nova.Flavor.Name != "flavor-uuid" || got.Spec.Nova.Flavor.FlavorID != "flavor-uuid" {
		t.Errorf("spec.nova.flavor = %+v, want name/id flavor-uuid", got.Spec.Nova.Flavor)
	}
	if got.Spec.Nova.Flavor.ExtraSpecs[hypervisorTypeExtraSpec] != "qemu" {
		t.Errorf("spec.nova.flavor.extraSpecs = %+v, want hypervisor type qemu", got.Spec.Nova.Flavor.ExtraSpecs)
	}
	assertSyncedCondition(t, &got, metav1.ConditionTrue, v1alpha1.ConditionReasonNovaSyncedOK)
}

func TestController_ShutoffAdoption(t *testing.T) {
	for _, hypervisorType := range []string{"qemu", "ch"} {
		for _, embeddedFlavor := range []bool{false, true} {
			name := hypervisorType + "/flavor-id"
			if embeddedFlavor {
				name = hypervisorType + "/embedded-flavor"
			}
			t.Run(name, func(t *testing.T) {
				flavor := map[string]any{"id": "f"}
				microversion := "2.46"
				if embeddedFlavor {
					// Policy may hide extra specs on the embedded flavor; resolve them
					// from the listed flavor without losing the server's sizing.
					flavor = map[string]any{"original_name": "f", "vcpus": 4, "ram": 8192}
					microversion = "2.66"
				}
				server := map[string]any{
					"id":                            testVMUUID,
					"status":                        "SHUTOFF",
					"flavor":                        flavor,
					"tenant_id":                     "project-uuid",
					"OS-EXT-SRV-ATTR:host":          "compute-1",
					"OS-EXT-SRV-ATTR:instance_name": "instance-1",
					"OS-EXT-AZ:availability_zone":   "qa-de-1a",
				}
				flavorData := map[string]any{"id": "f", "name": "f", "vcpus": 4, "ram": 8192}
				if embeddedFlavor {
					flavorData["vcpus"], flavorData["ram"] = 1, 1
				}
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodGet {
						t.Errorf("method = %q, want GET", r.Method)
					}
					var body any
					switch r.URL.Path {
					case "/servers/detail":
						if query := r.URL.Query(); query.Get("all_tenants") != "true" || query.Has("status") || query.Has("vm_state") {
							t.Errorf("server listing must include all power states and projects, got query %v", query)
						}
						body = map[string]any{"servers": []any{server}}
					case "/servers/" + testVMUUID:
						body = map[string]any{"server": server}
					case "/flavors/detail":
						body = map[string]any{"flavors": []any{flavorData}}
					case "/flavors/f":
						body = map[string]any{"flavor": flavorData}
					case "/flavors/f/os-extra_specs":
						body = map[string]any{"extra_specs": map[string]string{hypervisorTypeExtraSpec: hypervisorType}}
					default:
						t.Errorf("unexpected endpoint: %s", r.URL)
						w.WriteHeader(http.StatusNotFound)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					if err := json.NewEncoder(w).Encode(body); err != nil {
						t.Errorf("writing response: %v", err)
					}
				}))
				defer srv.Close()

				c := &Controller{
					Client:    newTestClient(t, newTestScheme(t)),
					OpenStack: newTestOpenStackClient(srv, "tok", microversion),
					Region:    "qa-de-1",
					Metrics:   NewMetrics(),
					eventCh:   make(chan event.GenericEvent, 1),
				}
				ctx := context.Background()
				c.poll(ctx, logr.Discard())
				if got := drainEvents(c.eventCh); len(got) != 1 || !got[testVMUUID] {
					t.Fatalf("poll enqueued %v, want the shutoff VM", got)
				}
				if _, err := c.Reconcile(ctx, request()); err != nil {
					t.Fatalf("Reconcile: %v", err)
				}

				got := getVM(t, c)
				if got.Status.Nova == nil || got.Status.Nova.Status != "SHUTOFF" || got.Status.Nova.Host != "compute-1" {
					t.Fatalf("status.nova = %+v, want SHUTOFF on compute-1", got.Status.Nova)
				}
				if got.Status.Nova.LastSyncTime == nil {
					t.Error("shutoff adoption did not record LastSyncTime")
				}
				assertSyncedCondition(t, &got, metav1.ConditionTrue, v1alpha1.ConditionReasonNovaSyncedOK)
				if got.Spec.Region != "qa-de-1" || got.Spec.AZ != "qa-de-1a" ||
					got.Labels[v1alpha1.LabelRegion] != "qa-de-1" || got.Labels[v1alpha1.LabelAZ] != "qa-de-1a" {
					t.Errorf("topology spec/labels = %q/%q / %v", got.Spec.Region, got.Spec.AZ, got.Labels)
				}
				wantType := v1alpha1.HypervisorTypeQEMU
				if hypervisorType == "ch" {
					wantType = v1alpha1.HypervisorTypeCH
				}
				if got.Spec.HypervisorType == nil || *got.Spec.HypervisorType != wantType {
					t.Errorf("hypervisorType = %v, want %s", got.Spec.HypervisorType, wantType)
				}
				cpu, memory := got.Spec.Resources[v1alpha1.ResourceCPU], got.Spec.Resources[v1alpha1.ResourceMemory]
				if cpu.Value() != 4 || memory.Value() != 8192*1024*1024 {
					t.Errorf("shutoff resources = %v, want 4 cpu / 8Gi memory", got.Spec.Resources)
				}
				if got.Spec.Nova.Ownership.Project != "project-uuid" || got.Spec.Nova.InstanceName != "instance-1" || got.Spec.Nova.Flavor.FlavorID != "f" {
					t.Errorf("Nova metadata not preserved: %+v", got.Spec.Nova)
				}
				if got.Status.Host != nil || got.Status.DeletionTime != nil || pruneRelevant(&got) {
					t.Errorf("shutoff adoption must not invent a runtime host or schedule pruning: %+v", got.Status)
				}

				c.poll(ctx, logr.Discard())
				if events := drainEvents(c.eventCh); len(events) != 0 {
					t.Errorf("in-sync shutoff VM was enqueued again: %v", events)
				}
				if testutil.ToFloat64(c.Metrics.servers) != 1 || testutil.ToFloat64(c.Metrics.managedVMs) != 1 {
					t.Error("shutoff VM missing from Nova or managed VM gauges")
				}
			})
		}
	}
}

func TestController_Reconcile_skipsCreateWithoutAZ(t *testing.T) {
	scheme := newTestScheme(t)
	c := &Controller{
		Client: newTestClient(t, scheme), // no CRD seeded
		Scheme: scheme,
		Region: "qa-de-1",
		// Server has no availability zone yet (e.g. not scheduled); we cannot
		// derive a valid az, so creation must be skipped (not errored, not requeued
		// — the poll loop re-enqueues when the AZ appears).
		OpenStack: &fakeOpenStackClient{
			result:  []servers.Server{{ID: testVMUUID, Status: "BUILD", Flavor: map[string]any{"id": "flavor-uuid"}}},
			flavors: map[string]*flavors.Flavor{"flavor-uuid": qemuFlavor("flavor-uuid", 4, 8192)},
		},
	}

	res, err := c.Reconcile(context.Background(), request())
	if err != nil {
		t.Fatalf("Reconcile should not error when AZ is missing, got: %v", err)
	}
	if res.RequeueAfter != 0 {
		t.Errorf("expected no requeue for a missing-AZ skip, got %v", res.RequeueAfter)
	}

	var vm v1alpha1.VirtualMachine
	err = c.Get(context.Background(), types.NamespacedName{Name: testVMUUID}, &vm)
	if !apierrors.IsNotFound(err) {
		t.Errorf("expected no VM to be created without an AZ, got err=%v", err)
	}
}

func TestController_Reconcile_skipsCreateForUnmanagedHypervisor(t *testing.T) {
	scheme := newTestScheme(t)
	c := &Controller{
		Client: newTestClient(t, scheme), // no CRD seeded
		Scheme: scheme,
		Region: "qa-de-1",
		// Flavor has no (managed) hypervisor type, so the server is not ours and
		// Reconcile must skip creation without erroring.
		OpenStack: &fakeOpenStackClient{
			result: []servers.Server{{
				ID:               testVMUUID,
				Status:           "ACTIVE",
				AvailabilityZone: "qa-de-1a",
				Flavor:           map[string]any{"id": "vmware-uuid"},
			}},
			flavors: map[string]*flavors.Flavor{"vmware-uuid": {
				ID:         "vmware-uuid",
				ExtraSpecs: map[string]string{hypervisorTypeExtraSpec: "vmware"},
			}},
		},
	}

	if _, err := c.Reconcile(context.Background(), request()); err != nil {
		t.Fatalf("Reconcile should not error for an unmanaged hypervisor, got: %v", err)
	}

	var vm v1alpha1.VirtualMachine
	err := c.Get(context.Background(), types.NamespacedName{Name: testVMUUID}, &vm)
	if !apierrors.IsNotFound(err) {
		t.Errorf("expected no VM to be created for an unmanaged hypervisor, got err=%v", err)
	}
}

func TestController_Reconcile_returnsFlavorFetchError(t *testing.T) {
	// The poll loop already filtered this server in using its bulk flavor listing,
	// so a per-server flavor fetch failure is unexpected: Reconcile must return the
	// error (requeue) rather than silently skipping the server as "no managed flavor".
	scheme := newTestScheme(t)
	c := &Controller{
		Client: newTestClient(t, scheme), // no CRD seeded
		Scheme: scheme,
		Region: "qa-de-1",
		OpenStack: &fakeOpenStackClient{
			result: []servers.Server{{
				ID:               testVMUUID,
				Status:           "ACTIVE",
				AvailabilityZone: "qa-de-1a",
				Flavor:           map[string]any{"id": "flavor-uuid"},
			}},
			flavorErr: errors.New("flavor service unreachable"),
		},
	}

	if _, err := c.Reconcile(context.Background(), request()); err == nil {
		t.Fatal("expected Reconcile to return the flavor fetch error for retry")
	}

	var vm v1alpha1.VirtualMachine
	if err := c.Get(context.Background(), types.NamespacedName{Name: testVMUUID}, &vm); !apierrors.IsNotFound(err) {
		t.Errorf("expected no VM to be created when the flavor fetch fails, got err=%v", err)
	}
}

func TestController_Reconcile_resolvesEmbeddedFlavor(t *testing.T) {
	// From microversion 2.47 on, Nova embeds the flavor without an id. Sizing and
	// extra specs come from the embedded copy; the id from the listed flavor of
	// the same name.
	scheme := newTestScheme(t)
	c := &Controller{
		Client: newTestClient(t, scheme), // no CRD seeded
		Scheme: scheme,
		Region: "qa-de-1",
		OpenStack: &fakeOpenStackClient{
			result: []servers.Server{{
				ID:               testVMUUID,
				Status:           "ACTIVE",
				AvailabilityZone: "qa-de-1a",
				Flavor: map[string]any{
					"original_name": "m1.large",
					"vcpus":         float64(4),
					"ram":           float64(8192),
					"extra_specs":   map[string]any{hypervisorTypeExtraSpec: "qemu"},
				},
			}},
			flavors: map[string]*flavors.Flavor{"flavor-uuid": {ID: "flavor-uuid", Name: "m1.large", VCPUs: 1, RAM: 1}},
		},
	}

	if _, err := c.Reconcile(context.Background(), request()); err != nil {
		t.Fatalf("Reconcile error: %v", err)
	}

	got := getVM(t, c)
	if got.Spec.Nova.Flavor.Name != "m1.large" || got.Spec.Nova.Flavor.FlavorID != "flavor-uuid" {
		t.Errorf("spec.nova.flavor = %+v, want name m1.large / id flavor-uuid", got.Spec.Nova.Flavor)
	}
	if got.Spec.HypervisorType == nil || *got.Spec.HypervisorType != v1alpha1.HypervisorTypeQEMU {
		t.Errorf("spec.hypervisorType = %v, want QEMU", got.Spec.HypervisorType)
	}
	cpu := got.Spec.Resources[v1alpha1.ResourceCPU]
	mem := got.Spec.Resources[v1alpha1.ResourceMemory]
	if cpu.Value() != 4 || mem.Value() != 8192*1024*1024 {
		t.Errorf("spec.resources = %v, want 4 cpu / 8192Mi (from the embedded flavor)", got.Spec.Resources)
	}
}

func TestController_Reconcile_embeddedFlavorTakesHiddenExtraSpecsFromNova(t *testing.T) {
	// When the policy hides extra_specs from the embedded flavor, Reconcile takes
	// them from the Nova flavor of the same name, fetched by itself.
	scheme := newTestScheme(t)
	c := &Controller{
		Client: newTestClient(t, scheme), // no CRD seeded
		Scheme: scheme,
		Region: "qa-de-1",
		OpenStack: &fakeOpenStackClient{
			result: []servers.Server{{
				ID:               testVMUUID,
				Status:           "ACTIVE",
				AvailabilityZone: "qa-de-1a",
				Flavor:           map[string]any{"original_name": "f", "vcpus": float64(2), "ram": float64(2048)},
			}},
			flavors: map[string]*flavors.Flavor{"f": qemuFlavor("f", 2, 2048)},
		},
	}

	if _, err := c.Reconcile(context.Background(), request()); err != nil {
		t.Fatalf("Reconcile error: %v", err)
	}

	got := getVM(t, c)
	if got.Spec.Nova.Flavor.FlavorID != "f" || got.Spec.Nova.Flavor.ExtraSpecs[hypervisorTypeExtraSpec] != "qemu" {
		t.Errorf("spec.nova.flavor = %+v, want id f with qemu extra specs", got.Spec.Nova.Flavor)
	}
}

func TestController_poll_enqueuesServersWithEmbeddedFlavor(t *testing.T) {
	// The embedded flavor carries no extra specs (hidden by policy), so they are
	// taken from the listed flavor of the same name.
	c := &Controller{
		Client: newTestClient(t, newTestScheme(t)),
		OpenStack: &fakeOpenStackClient{
			result: []servers.Server{
				{ID: "managed", Status: "ACTIVE", Flavor: map[string]any{"original_name": "f", "vcpus": float64(2), "ram": float64(2048)}},
				{ID: "unknown", Status: "ACTIVE", Flavor: map[string]any{"original_name": "gone", "vcpus": float64(2), "ram": float64(2048)}},
			},
			flavors: map[string]*flavors.Flavor{"f": qemuFlavor("f", 2, 2048)},
		},
		eventCh: make(chan event.GenericEvent, 4),
	}

	c.poll(context.Background(), logr.Discard())
	got := drainEvents(c.eventCh)
	if !got["managed"] || len(got) != 1 {
		t.Errorf("enqueued %v, want only the server with a managed embedded flavor", got)
	}
}

func TestController_Reconcile_skipsCreateWithoutFlavorID(t *testing.T) {
	// A server with no flavor id cannot be resolved to a managed flavor, so it is
	// skipped as unmanaged (a noop, not an error) — distinct from a flavor fetch
	// that fails.
	scheme := newTestScheme(t)
	c := &Controller{
		Client: newTestClient(t, scheme), // no CRD seeded
		Scheme: scheme,
		Region: "qa-de-1",
		OpenStack: &fakeOpenStackClient{
			result: []servers.Server{{
				ID:               testVMUUID,
				Status:           "ACTIVE",
				AvailabilityZone: "qa-de-1a",
				Flavor:           map[string]any{}, // no id
			}},
		},
	}

	if _, err := c.Reconcile(context.Background(), request()); err != nil {
		t.Fatalf("Reconcile should not error when the flavor id is absent, got: %v", err)
	}

	var vm v1alpha1.VirtualMachine
	if err := c.Get(context.Background(), types.NamespacedName{Name: testVMUUID}, &vm); !apierrors.IsNotFound(err) {
		t.Errorf("expected no VM to be created without a flavor id, got err=%v", err)
	}
}

func TestController_Reconcile_marksServerGone(t *testing.T) {
	const name = testVMUUID

	scheme := newTestScheme(t)
	vm := seedVM(name, &servers.Server{ID: name, Status: "ACTIVE", Host: "compute-1", InstanceName: "web-1"})
	// Status.Host is owned by another component; the syncer must leave it intact.
	vm.Status.Host = &v1alpha1.HostRef{Name: "compute-1"}
	c := &Controller{
		Client:    newTestClient(t, scheme, vm),
		Scheme:    scheme,
		OpenStack: &fakeOpenStackClient{result: nil}, // server not in Nova
	}

	res, err := c.Reconcile(context.Background(), request())
	if err != nil {
		t.Fatalf("Reconcile error: %v", err)
	}
	// A gone server is requeued with backoff (we expect Nova to catch up, or the
	// GarbageCollector to prune it on its TTL).
	if res.RequeueAfter <= 0 {
		t.Errorf("expected a positive RequeueAfter for a gone server, got %v", res.RequeueAfter)
	}

	got := getVM(t, c)
	// The last-known Nova fields must be RETAINED, not cleared: operators can still
	// see what the VM was. The gone transition is recorded only via the condition.
	if got.Spec.Nova.InstanceName != "web-1" {
		t.Errorf("expected nova spec fields retained, got spec.nova=%+v", got.Spec.Nova)
	}
	if got.Status.Nova == nil || got.Status.Nova.Status != "ACTIVE" {
		t.Errorf("expected nova status retained (ACTIVE), got status.nova=%+v", got.Status.Nova)
	}
	// Status.Host must NOT be cleared by the nova syncer.
	if got.Status.Host == nil || got.Status.Host.Name != "compute-1" {
		t.Errorf("status.host = %+v, want preserved compute-1 (not owned by syncer)", got.Status.Host)
	}
	// The resource must survive (cleanup controller prunes, not this one).
	assertSyncedCondition(t, &got, metav1.ConditionTrue, v1alpha1.ConditionReasonNovaSyncedGone)
}

func TestController_Reconcile_recordsDeletedStatus(t *testing.T) {
	const name = testVMUUID

	scheme := newTestScheme(t)
	vm := &v1alpha1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: name}}
	c := &Controller{
		Client: newTestClient(t, scheme, vm),
		Scheme: scheme,
		OpenStack: &fakeOpenStackClient{
			result:  []servers.Server{{ID: name, Status: "DELETED", Flavor: map[string]any{"id": "f"}}},
			flavors: map[string]*flavors.Flavor{"f": qemuFlavor("f", 2, 2048)},
		},
	}

	if _, err := c.Reconcile(context.Background(), request()); err != nil {
		t.Fatalf("Reconcile error: %v", err)
	}

	got := getVM(t, c)
	// A DELETED server has its status recorded as-is (not cleared), so the
	// cleanup controller can act on it.
	if got.Status.Nova == nil || got.Status.Nova.Status != "DELETED" {
		t.Errorf("status.nova = %+v, want DELETED recorded", got.Status.Nova)
	}
}

func TestController_Reconcile_recordsFetchFailure(t *testing.T) {
	const name = testVMUUID

	scheme := newTestScheme(t)
	vm := &v1alpha1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: name}}
	c := &Controller{
		Client:    newTestClient(t, scheme, vm),
		Scheme:    scheme,
		OpenStack: &fakeOpenStackClient{getErr: map[string]error{name: errors.New("boom")}},
	}

	_, err := c.Reconcile(context.Background(), request())
	if err == nil {
		t.Fatal("expected Reconcile to return the fetch error so controller-runtime requeues it")
	}

	got := getVM(t, c)
	assertSyncedCondition(t, &got, metav1.ConditionFalse, v1alpha1.ConditionReasonNovaSyncedFailed)
}

func TestController_Reconcile_bothMissingIsNoop(t *testing.T) {
	const name = testVMUUID

	scheme := newTestScheme(t)
	c := &Controller{
		Client:    newTestClient(t, scheme),
		Scheme:    scheme,
		OpenStack: &fakeOpenStackClient{result: nil},
	}

	// Nova has no such server and there is no resource to mark gone: nothing to
	// act on, so this is a plain noop (no requeue, no create).
	res, err := c.Reconcile(context.Background(), request())
	if err != nil {
		t.Fatalf("Reconcile error: %v", err)
	}
	if res.RequeueAfter != 0 {
		t.Errorf("expected no requeue when neither side has the server, got %v", res.RequeueAfter)
	}
	var got v1alpha1.VirtualMachine
	if err := c.Get(context.Background(), types.NamespacedName{Name: name}, &got); !apierrors.IsNotFound(err) {
		t.Errorf("expected no resource created, got err=%v", err)
	}
}

// request builds a cluster-scoped reconcile.Request for the test VM uuid.
func request() ctrl.Request {
	return ctrl.Request{NamespacedName: types.NamespacedName{Name: testVMUUID}}
}

// getVM reads the test VirtualMachine, failing the test if absent.
func getVM(t *testing.T, c client.Reader) v1alpha1.VirtualMachine {
	t.Helper()
	var vm v1alpha1.VirtualMachine
	if err := c.Get(context.Background(), types.NamespacedName{Name: testVMUUID}, &vm); err != nil {
		t.Fatalf("get %s: %v", testVMUUID, err)
	}
	return vm
}

// assertSyncedCondition checks the NovaSynced condition's status and reason.
func assertSyncedCondition(t *testing.T, vm *v1alpha1.VirtualMachine, status metav1.ConditionStatus, reason string) {
	t.Helper()
	cond := meta.FindStatusCondition(vm.Status.Conditions, v1alpha1.ConditionTypeNovaSynced)
	if cond == nil {
		t.Fatalf("expected a %s condition, found none", v1alpha1.ConditionTypeNovaSynced)
	}
	if cond.Status != status || cond.Reason != reason {
		t.Errorf("NovaSynced condition = (%s, %s), want (%s, %s)", cond.Status, cond.Reason, status, reason)
	}
}

func TestController_vmPredicate(t *testing.T) {
	c := &Controller{Interval: time.Minute}
	p := c.vmPredicate()
	synced := func(created time.Time, cortex *v1alpha1.CortexSpec) *v1alpha1.VirtualMachine {
		vm := &v1alpha1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: testVMUUID, CreationTimestamp: metav1.NewTime(created)}}
		vm.Spec.Cortex = cortex
		meta.SetStatusCondition(&vm.Status.Conditions, metav1.Condition{
			Type: v1alpha1.ConditionTypeNovaSynced, Status: metav1.ConditionTrue, Reason: v1alpha1.ConditionReasonNovaSyncedOK,
		})
		return vm
	}
	old := time.Now().Add(-time.Hour)
	unsynced := &v1alpha1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: testVMUUID, CreationTimestamp: metav1.NewTime(old)}}

	if !p.Create(event.CreateEvent{Object: unsynced}) {
		t.Error("create of an unsynced VM did not fire")
	}
	if !p.Create(event.CreateEvent{Object: synced(time.Now(), nil)}) {
		t.Error("create of a new VM did not fire")
	}
	if p.Create(event.CreateEvent{Object: synced(old, nil)}) {
		t.Error("initial list of an existing synced VM fired")
	}

	before := synced(old, &v1alpha1.CortexSpec{SchedulingIntent: "create"})
	after := synced(old, &v1alpha1.CortexSpec{SchedulingIntent: "live-migration"})
	if !p.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after}) {
		t.Error("cortex spec change did not fire")
	}
	statusOnly := before.DeepCopy()
	statusOnly.Status.Nova = &v1alpha1.NovaStatus{Status: "ACTIVE"}
	meta.SetStatusCondition(&statusOnly.Status.Conditions, metav1.Condition{
		Type: v1alpha1.ConditionTypeMigrating, Status: metav1.ConditionFalse, Reason: v1alpha1.ConditionReasonMigratingNotMigrating,
	})
	if p.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: statusOnly}) {
		t.Error("status-only update fired")
	}
	if !p.Update(event.UpdateEvent{ObjectOld: unsynced, ObjectNew: unsynced}) {
		t.Error("update of an unsynced VM did not fire")
	}
}

func TestController_interval(t *testing.T) {
	for in, want := range map[time.Duration]time.Duration{
		0:                DefaultInterval,
		-time.Second:     DefaultInterval,
		time.Millisecond: MinInterval,
		30 * time.Second: 30 * time.Second,
	} {
		if got := (&Controller{Interval: in}).interval(); got != want {
			t.Errorf("interval(%v) = %v, want %v", in, got, want)
		}
	}
}

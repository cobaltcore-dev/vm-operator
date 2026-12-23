// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package nova

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/flavors"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"

	v1alpha1 "github.com/cobaltcore-dev/vm-operator/api/v1alpha1"
)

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

func TestGarbageCollector_ShutoffRetention(t *testing.T) {
	for _, deletion := range []string{"not marked", "future mark", "expired mark"} {
		t.Run(deletion, func(t *testing.T) {
			vm := seedVM(testVMUUID, &servers.Server{ID: testVMUUID, Status: "SHUTOFF", Host: "compute-1"})
			vm.CreationTimestamp = metav1.NewTime(time.Now().Add(-24 * time.Hour))
			meta.SetStatusCondition(&vm.Status.Conditions, metav1.Condition{
				Type: v1alpha1.ConditionTypeNovaSynced, Status: metav1.ConditionTrue, Reason: v1alpha1.ConditionReasonNovaSyncedOK,
			})
			meta.SetStatusCondition(&vm.Status.Conditions, metav1.Condition{
				Type: v1alpha1.ConditionTypeRunning, Status: metav1.ConditionFalse, Reason: v1alpha1.ConditionReasonRunningShutoff,
			})
			switch deletion {
			case "future mark":
				vm.Status.DeletionTime = new(metav1.NewTime(time.Now().Add(time.Hour)))
			case "expired mark":
				vm.Status.DeletionTime = new(metav1.NewTime(time.Now().Add(-time.Hour)))
			}
			c := &GarbageCollector{Client: newTestClient(t, newTestScheme(t), vm)}
			res, err := c.Reconcile(context.Background(), request())
			if err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			got := getVM(t, c)
			if got.Status.DeletionTime != nil || res.RequeueAfter != 0 || pruneRelevant(&got) {
				t.Errorf("shutoff VM must be retained without a deletion mark or requeue: status=%+v result=%+v", got.Status, res)
			}
		})
	}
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

// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package nova

import (
	"errors"
	"fmt"
	"strings"

	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/flavors"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1alpha1 "github.com/cobaltcore-dev/vm-operator/api/v1alpha1"
)

// hypervisorTypeExtraSpec records which hypervisor a flavor targets; only qemu
// and ch are managed.
const hypervisorTypeExtraSpec = "capabilities:hypervisor_type"

// ConvertedVirtualMachine is the VirtualMachine a Nova server maps onto, built by
// ConvertToVirtualMachine. It embeds the fully-populated VirtualMachine so callers
// read Spec.AZ, Spec.Resources, etc. directly.
//
// Only the Nova-derived fields are populated: conditions, Status.Nova.LastSyncTime
// and Status.Host are owned elsewhere.
type ConvertedVirtualMachine struct {
	v1alpha1.VirtualMachine
}

// ErrUnmanagedHypervisorType is returned by ConvertToVirtualMachine when the
// server's flavor is not a hypervisor type this operator manages (qemu/ch) — the
// one expected, non-fatal reason to skip a server. Callers test for it with
// errors.Is.
var ErrUnmanagedHypervisorType = errors.New("nova server flavor is not a managed hypervisor type")

// FlavorIndex holds the listed Nova flavors keyed by id and by name, so a
// server's flavor can be looked up however Nova references it (see Lookup).
type FlavorIndex struct {
	byID   map[string]*flavors.Flavor
	byName map[string]*flavors.Flavor
}

// NewFlavorIndex indexes the flavors returned by FetchFlavors.
func NewFlavorIndex(byID map[string]*flavors.Flavor) FlavorIndex {
	ix := FlavorIndex{byID: byID, byName: make(map[string]*flavors.Flavor, len(byID))}
	for _, f := range byID {
		if f != nil {
			ix.byName[f.Name] = f
		}
	}
	return ix
}

// Lookup returns the listed flavor the server references: by id below
// microversion 2.47, by the name of the embedded flavor from 2.47 on. It
// returns nil when the server references no flavor or it is not listed.
func (ix FlavorIndex) Lookup(server *servers.Server) *flavors.Flavor {
	if id := serverFlavorID(server); id != "" {
		return ix.byID[id]
	}
	if name := serverFlavorName(server); name != "" {
		return ix.byName[name]
	}
	return nil
}

// serverFlavorID returns the flavor id of a server, which Nova only reports
// below microversion 2.47.
func serverFlavorID(server *servers.Server) string {
	id, _ := server.Flavor["id"].(string)
	return id
}

// serverFlavorName returns the name of the flavor copy Nova embeds in a server
// from microversion 2.47 on.
func serverFlavorName(server *servers.Server) string {
	name, _ := server.Flavor["original_name"].(string)
	return name
}

// ResolveFlavor returns the flavor the server runs with, or nil if it cannot be
// resolved, given listed, the Nova flavor the server references (nil if none
// was found). Below microversion 2.47 Nova references the flavor by id only, so
// the listed flavor is returned as-is. From 2.47 on Nova instead embeds a copy
// of the flavor (original_name, vcpus, ram, extra_specs, but no id); its sizing
// is taken from that copy, while the id, and the extra specs when the policy
// hides them from the embedded copy, come from the listed flavor of the same
// name.
func ResolveFlavor(server *servers.Server, listed *flavors.Flavor) *flavors.Flavor {
	name := serverFlavorName(server)
	if name == "" {
		return listed
	}
	vcpus, _ := server.Flavor["vcpus"].(float64)
	ram, _ := server.Flavor["ram"].(float64)
	flavor := &flavors.Flavor{Name: name, VCPUs: int(vcpus), RAM: int(ram)}
	if specs, ok := server.Flavor["extra_specs"].(map[string]any); ok {
		flavor.ExtraSpecs = make(map[string]string, len(specs))
		for k, v := range specs {
			if s, ok := v.(string); ok {
				flavor.ExtraSpecs[k] = s
			}
		}
	} else if listed != nil {
		flavor.ExtraSpecs = listed.ExtraSpecs
	}
	if listed != nil {
		flavor.ID = listed.ID
	}
	return flavor
}

// ConvertToVirtualMachine maps a Nova server + flavor onto a VirtualMachine. It
// returns ErrUnmanagedHypervisorType when the flavor is not a hypervisor type
// this operator manages (qemu/ch) — including a nil flavor, e.g. a
// boot-from-volume or not-yet-scheduled server — so callers can skip such servers.
func ConvertToVirtualMachine(server *servers.Server, flavor *flavors.Flavor, region string) (ConvertedVirtualMachine, error) {
	// Only qemu/ch flavors are managed; anything else (including a nil flavor) is
	// skipped by the caller via ErrUnmanagedHypervisorType.
	var hypervisorType v1alpha1.HypervisorType
	if flavor != nil {
		switch strings.ToLower(strings.TrimSpace(flavor.ExtraSpecs[hypervisorTypeExtraSpec])) {
		case "qemu":
			hypervisorType = v1alpha1.HypervisorTypeQEMU
		case "ch":
			hypervisorType = v1alpha1.HypervisorTypeCH
		}
	}
	if hypervisorType == "" {
		return ConvertedVirtualMachine{}, fmt.Errorf("nova server %s: %w", server.ID, ErrUnmanagedHypervisorType)
	}

	// CreatedAt stays nil for the zero time so an unset timestamp is not stored as
	// an epoch value; the image id is a loosely-typed map lookup (empty when the
	// server booted from volume).
	var createdAt *metav1.Time
	if !server.Created.IsZero() {
		createdAt = new(metav1.NewTime(server.Created))
	}
	imageUUID, _ := server.Image["id"].(string)

	return ConvertedVirtualMachine{v1alpha1.VirtualMachine{
		// The CRD is named after the Nova server uuid.
		ObjectMeta: metav1.ObjectMeta{
			Name: server.ID,
			Labels: map[string]string{
				v1alpha1.LabelRegion: region,
				v1alpha1.LabelAZ:     server.AvailabilityZone,
			},
		},
		Spec: v1alpha1.VMSpec{
			AZ:             server.AvailabilityZone,
			Region:         region,
			HypervisorType: &hypervisorType,
			// Capacity requests stay flavor-sized even when the VM is SHUTOFF.
			Resources: map[v1alpha1.ResourceName]resource.Quantity{
				v1alpha1.ResourceCPU: *resource.
					NewQuantity(int64(flavor.VCPUs), resource.DecimalSI),
				// RAM is reported in MB; ResourceMemory is bytes.
				v1alpha1.ResourceMemory: *resource.
					NewQuantity(int64(flavor.RAM)*1024*1024, resource.BinarySI),
			},
			Nova: v1alpha1.NovaSpec{
				InstanceName: server.InstanceName,
				CreatedAt:    createdAt,
				Ownership: v1alpha1.Ownership{
					Project: server.TenantID,
					User:    server.UserID,
					// Note: the domain information is not available on nova servers,
					// it needs to be populated through keystone.
				},
				Flavor: v1alpha1.Flavor{
					Name:       flavor.Name,
					FlavorID:   flavor.ID,
					ExtraSpecs: flavor.ExtraSpecs,
				},
				Image: v1alpha1.Image{UUID: imageUUID},
			},
		},
		Status: v1alpha1.VMStatus{
			// Status.Host (the runtime host) is owned elsewhere; the nova host goes to
			// Status.Nova.Host.
			Nova: &v1alpha1.NovaStatus{Status: server.Status, Host: server.Host},
		},
	}}, nil
}

// HasChanged reports whether applying this conversion to vm would change any
// sync-owned field — i.e. vm is out of sync. It compares Spec.Nova (excluding
// Flavor, which never drives a sync on its own, and Ownership.Domain, which Nova
// does not expose) and Status.Nova.Status, ignoring
// LastSyncTime, conditions and Status.Host.
func (c ConvertedVirtualMachine) HasChanged(vm *v1alpha1.VirtualMachine) bool {
	want := c.Spec.Nova
	got := vm.Spec.Nova
	want.Flavor, got.Flavor = v1alpha1.Flavor{}, v1alpha1.Flavor{}
	// Nova does not expose the project's domain; it must not drive a sync.
	want.Ownership.Domain, got.Ownership.Domain = "", ""
	// A nil Status.Nova compares as empty so a never-synced resource is clean.
	var gotStatus, gotHost string
	if vm.Status.Nova != nil {
		gotStatus, gotHost = vm.Status.Nova.Status, vm.Status.Nova.Host
	}
	return !equality.Semantic.DeepEqual(want, got) ||
		c.Status.Nova.Status != gotStatus || c.Status.Nova.Host != gotHost
}

// PatchInto applies the sync-owned fields (Spec.Nova and Status.Nova) onto vm,
// leaving Ownership.Domain, the immutable spec, conditions, Status.Host and
// LastSyncTime untouched.
//
// It writes only Spec.Nova and Status.Nova, so the Cortex subspec (Spec.Cortex,
// owned by the Cortex placement API) is deliberately left as-is: the Nova sync
// must never clobber it when updating a resource.
func (c ConvertedVirtualMachine) PatchInto(vm *v1alpha1.VirtualMachine) {
	var lastSync *metav1.Time
	if vm.Status.Nova != nil {
		lastSync = vm.Status.Nova.LastSyncTime // carried forward across syncs.
	}
	domain := vm.Spec.Nova.Ownership.Domain
	vm.Spec.Nova = c.Spec.Nova
	vm.Spec.Nova.Ownership.Domain = domain
	vm.Status.Nova = &v1alpha1.NovaStatus{
		Status:       c.Status.Nova.Status,
		Host:         c.Status.Nova.Host,
		LastSyncTime: lastSync,
	}
}

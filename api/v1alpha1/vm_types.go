// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ResourceName identifies a VM resource type.
type ResourceName string

const (
	// ResourceCPU is the number of virtual CPUs, in cores.
	ResourceCPU ResourceName = "cpu"
	// ResourceMemory is the amount of RAM, in bytes (e.g. "8Gi").
	ResourceMemory ResourceName = "memory"
)

// Label keys set on VirtualMachine objects.
const (
	// LabelRegion is the OpenStack region within which this vm is hosted.
	// Once set, this label is intended to stay stable over the entire lifetime.
	LabelRegion = "cobaltcore.cloud/region"
	// LabelAZ is the availability zone within which this vm is hosted.
	// Once set, this label is intended to stay stable over the entire lifetime.
	LabelAZ = "cobaltcore.cloud/az"

	// LabelHost is the host the VM is currently observed on (status).
	LabelHost = "cobaltcore.cloud/host"
)

// VMConditionType identifies a condition on a VirtualMachine.
type VMConditionType = string

const (
	// ConditionTypeRunning indicates if the virtual machine is observed to
	// be running on its current host, according to authoritative datasources.
	// - status=True: the vm is running.
	// - status=False: the vm is not running. This can be the case if the vm is
	//   turned off, failed, or crashed, but it still exists in the system.
	//   See ConditionTypeDeleted for more details on the deletion state.
	// - status=Unknown: there is a conflicting state between authoritative
	//   datasources — the operator cannot determine the running state reliably.
	ConditionTypeRunning VMConditionType = "Running"

	// ConditionTypeDeleted indicates if the virtual machine has been deleted,
	// i.e. it no longer runs AND it has been removed from the system.
	// See ConditionTypeRunning.
	// - status=True: the vm has been deleted from all datasources and can
	//   be pruned from k8s.
	// - status=False: the vm still exists, or deletion failed.
	// - status=Unknown: it is unclear whether the VM has been fully deleted
	//   because there are conflicting observations from authoritative
	//   datasources. This may just indicate the deletion is still ongoing.
	ConditionTypeDeleted VMConditionType = "Deleted"

	// ConditionTypeMigrating indicates if the virtual machine is currently
	// undergoing a migration: a live migration or a cold-migration such as
	// an evacuation.
	// - status=True: the vm is currently undergoing a migration. See the
	//   reason and message for details.
	// - status=False: the vm is not migrating, either because it was never
	//   migrated or a previous migration has completed. See the reason.
	// - status=Unknown: it is unclear whether the VM is currently undergoing a
	//   migration because there are conflicting observations from
	//   authoritative datasources.
	ConditionTypeMigrating VMConditionType = "Migrating"

	// ConditionTypeResizing indicates if the virtual machine is currently
	// changing its allocated resources (CPU, memory, etc.), known as a resize
	// operation.
	// - status=True: the vm is currently undergoing a resize operation.
	// - status=False: the vm is not currently undergoing a resize operation,
	//   either because it completed, was reverted, or failed.
	// - status=Unknown: it is unclear whether the VM is currently undergoing a
	//   resize operation because there are conflicting observations from
	//   authoritative datasources.
	ConditionTypeResizing VMConditionType = "Resizing"

	// ConditionTypeNovaSynced indicates if the resource reflects the latest
	// successful Nova fetch.
	// status=True: the resource reflects the latest successful Nova fetch.
	// status=False: the most recent sync failed — see reason and message.
	// status=Unknown: not yet synced.
	ConditionTypeNovaSynced VMConditionType = "NovaSynced"

	// ConditionTypeLibvirtSynced indicates if the resource reflects the latest
	// successful Libvirt state.
	// status=True: the resource reflects the latest successful Libvirt fetch.
	// status=False: the most recent sync failed — see reason and message.
	// status=Unknown: not yet synced.
	ConditionTypeLibvirtSynced VMConditionType = "LibvirtSynced"
)

// Reasons for ConditionTypeRunning.
const (
	// ConditionReasonRunningOK is set when the VM is running normally.
	ConditionReasonRunningOK = "OK"
	// ConditionReasonRunningShutoff is set when the VM is in the shutoff state.
	ConditionReasonRunningShutoff = "Shutoff"
	// ConditionReasonRunningCrashed is set when the VM has crashed.
	ConditionReasonRunningCrashed = "Crashed"
	// ConditionReasonRunningPaused is set when the VM is paused.
	ConditionReasonRunningPaused = "Paused"
	// ConditionReasonRunningNotFound is set when the VM cannot be found.
	ConditionReasonRunningNotFound = "NotFound"
)

// Reasons for ConditionTypeDeleted.
const (
	// ConditionReasonDeletedReady is set when the VM has been deleted
	// normally.
	ConditionReasonDeletedReady = "Ready"
	// ConditionReasonDeletedLibvirtGone is set when libvirt no longer
	// observes the VM but Nova still reports it as running.
	ConditionReasonDeletedLibvirtGone = "LibvirtGone"
	// ConditionReasonDeletedNovaGone is set when Nova reports the VM
	// as deleted but libvirt still observes it.
	ConditionReasonDeletedNovaGone = "NovaGone"
	// ConditionReasonDeletedNovaError is set when the VM deletion has
	// failed due to a Nova error.
	ConditionReasonDeletedNovaError = "NovaError"
)

// Reasons for ConditionTypeMigrating.
const (
	// ConditionReasonMigratingLiveInProgress is set when the VM is being
	// live migrated.
	ConditionReasonMigratingLiveInProgress = "LiveInProgress"
	// ConditionReasonMigratingColdInProgress is set when the VM is being
	// cold migrated.
	ConditionReasonMigratingColdInProgress = "ColdInProgress"
	// ConditionReasonMigratingEvacuateInProgress is set when the VM is being
	// evacuated from its host.
	ConditionReasonMigratingEvacuateInProgress = "EvacuateInProgress"
	// ConditionReasonMigratingCompleted is set when the most recent migration
	// of the VM has completed successfully.
	ConditionReasonMigratingCompleted = "Completed"
	// ConditionReasonMigratingNotMigrating is set when the VM is not migrating
	// and no outcome of a previous migration is known.
	ConditionReasonMigratingNotMigrating = "NotMigrating"
	// ConditionReasonMigratingNovaError is set when the VM migration has
	// failed due to a Nova error.
	ConditionReasonMigratingNovaError = "NovaError"
)

// Reasons for ConditionTypeResizing.
const (
	// ConditionReasonResizingInProgress is set when the VM is being resized
	// normally.
	ConditionReasonResizingInProgress = "InProgress"
	// ConditionReasonResizingNovaError is set when the VM resize has
	// failed due to a Nova error.
	ConditionReasonResizingNovaError = "NovaError"
)

// Reasons for ConditionTypeLibvirtSynced.
const (
	// ConditionReasonLibvirtSyncedOK is set when the VM's libvirt state is
	// successfully synced.
	ConditionReasonLibvirtSyncedOK = "OK"
	// ConditionReasonLibvirtSyncedFailed is set when the VM's libvirt state
	// failed to sync due to an error.
	ConditionReasonLibvirtSyncedFailed = "Failed"
)

// Reasons for ConditionTypeNovaSynced.
const (
	// ConditionReasonNovaSyncedOK is set when the VM's Nova state is
	// successfully synced.
	ConditionReasonNovaSyncedOK = "OK"
	// ConditionReasonNovaSyncedGone is set when a successful Nova lookup confirms
	// the server is absent. Last-known Nova fields are retained; this does not
	// imply that libvirt has also confirmed deletion.
	ConditionReasonNovaSyncedGone = "ServerGone"
	// ConditionReasonNovaSyncedFailed is set when the VM's Nova state
	// failed to sync due to an error.
	ConditionReasonNovaSyncedFailed = "Failed"
)

// HostRef is a reference to a v1.Hypervisor.
// Note: the topology above a host is not captured here (e.g. region, AZ).
type HostRef = corev1.ObjectReference

// HypervisorType identifies the hypervisor type of a host.
// Note: currently, only KVM hypervisors are supported by the VM operator.
type HypervisorType string

const (
	// HypervisorTypeQEMU maps a virtual machine for QEMU/KVM hypervisors.
	HypervisorTypeQEMU HypervisorType = "QEMU"
	// HypervisorTypeCH maps a virtual machine for Cloud-Hypervisor/KVM hypervisors.
	HypervisorTypeCH HypervisorType = "CH"
)

// VMSpec defines the desired state of a VirtualMachine.
// Region, AZ, and Resources are populated at creation time either by the Cortex
// placement API (at scheduling time) or by the vm-operator's Nova sync
// controller (when it adopts a pre-existing Nova server that has no CRD yet).
// Region and AZ are immutable thereafter; Resources may change on resize.
type VMSpec struct {
	// Region is the cloud region this VM is placed in.
	// Set once at creation by the Cortex placement API or the vm-operator's
	// Nova sync controller; immutable afterwards.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="region is immutable"
	Region string `json:"region"`

	// AZ is the Nova availability zone the VM was scheduled into.
	// Set once at creation by the Cortex placement API or the vm-operator's
	// Nova sync controller; immutable afterwards.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="az is immutable"
	AZ string `json:"az"`

	// HypervisorType is the hypervisor type of the host where this VM should be placed.
	// +kubebuilder:validation:Optional
	HypervisorType *HypervisorType `json:"hypervisorType,omitempty"`

	// Resources describes the compute resources requested by the VM.
	// Keys are ResourceName constants (cpu, memory); values are Kubernetes resource quantities.
	// Set at creation by the Cortex placement API or the vm-operator's Nova sync
	// controller (which derives them from the Nova flavor).
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:XValidation:rule="\"cpu\" in self && \"memory\" in self",message="both cpu and memory must be specified"
	Resources map[ResourceName]resource.Quantity `json:"resources"`

	// NovaSpec is the last known spec of this VM inside the OpenStack Nova service.
	// +kubebuilder:validation:Required
	Nova NovaSpec `json:"nova"`

	// Cortex captures the desired state of this VM in Cortex.
	// +kubebuilder:validation:Optional
	Cortex *CortexSpec `json:"cortex,omitempty"`
}

// NovaSpec captures the Nova instance metadata and scheduling request for this VM.
type NovaSpec struct {
	// InstanceName is the human-readable Nova instance name, used for logging and debugging only.
	// +kubebuilder:validation:Optional
	InstanceName string `json:"instanceName,omitempty"`

	// CreatedAt is the Nova instance creation timestamp.
	// +kubebuilder:validation:Optional
	CreatedAt *metav1.Time `json:"createdAt,omitempty"`

	// Ownership identifies the OpenStack project, user, and domain owning this VM.
	// +kubebuilder:validation:Required
	Ownership Ownership `json:"ownership"`

	// Flavor is the Nova flavor used for this VM.
	// +kubebuilder:validation:Required
	Flavor Flavor `json:"flavor"`

	// Image is the Glance image used to boot the VM.
	// +kubebuilder:validation:Required
	Image Image `json:"image"`

	// InstanceGroup holds anti/affinity group membership for this VM.
	// Used by affinity/anti-affinity filters to enforce constraints across concurrent placements.
	// +kubebuilder:validation:Optional
	InstanceGroup *InstanceGroup `json:"instanceGroup,omitempty"`
}

// Ownership identifies the OpenStack project, user, and domain that own a VM.
type Ownership struct {
	// Project is the OpenStack project (tenant) UUID.
	// +kubebuilder:validation:Required
	Project string `json:"project"`

	// User is the OpenStack user UUID that created the VM.
	// +kubebuilder:validation:Optional
	User string `json:"user,omitempty"`

	// Domain is the OpenStack domain UUID that owns the project, when known.
	// +kubebuilder:validation:Optional
	Domain string `json:"domain,omitempty"`
}

// Flavor describes the Nova flavor of a VM.
type Flavor struct {
	// Name is the Nova flavor name.
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// FlavorID is the Nova flavor id.
	// +kubebuilder:validation:Optional
	FlavorID string `json:"flavorID,omitempty"`

	// ExtraSpecs holds flavor extra specs, e.g. hypervisor type, custom traits, hardware requirements.
	// +kubebuilder:validation:Optional
	ExtraSpecs map[string]string `json:"extraSpecs,omitempty"`
}

// Image describes the Glance image used to boot a VM.
type Image struct {
	// UUID is the Glance image UUID.
	// +kubebuilder:validation:Required
	UUID string `json:"uuid"`

	// Properties holds arbitrary image properties from Glance (e.g. os_type, hw_machine_type).
	// +kubebuilder:validation:Optional
	Properties map[string]string `json:"properties,omitempty"`
}

// InstanceGroup holds Nova instance group membership for a VM.
type InstanceGroup struct {
	// UUID is the Nova instance group UUID.
	// +kubebuilder:validation:Required
	UUID string `json:"uuid"`

	// Policy is the scheduling policy, e.g. "anti-affinity", "soft-anti-affinity".
	// +kubebuilder:validation:Required
	Policy string `json:"policy"`
}

// PlacementConsumerType identifies the type of a PlacementConsumer.
type PlacementConsumerType string

const (
	// PlacementConsumerTypeInstance is carried by a PlacementConsumer when
	// a Nova instance has been allocated on the resource provider (hypervisor).
	PlacementConsumerTypeInstance PlacementConsumerType = "instance"
	// PlacementConsumerTypeMigration is carried by a PlacementConsumer when
	// a Nova migration has been allocated on the resource provider (hypervisor).
	PlacementConsumerTypeMigration PlacementConsumerType = "migration"
	// Other kinds of consumers, like ports, are not tracked here (yet).
)

// PlacementResourceClass identifies a resource class in the OpenStack Placement
// API. Resource classes can be maintained over the /resource_classes endpoint
// of the Placement API, and typically encode the quantity like in
// "VCPU", "MEMORY_MB", or "DISK_GB".
type PlacementResourceClass string

// PlacementConsumer describes an OpenStack Placement API consumer related to a VM.
type PlacementConsumer struct {
	// UUID is the consumer UUID Nova provides on api calls to /allocations.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`
	UUID string `json:"uuid"`

	// Generation is a monotonically increasing integer that increments each
	// time the consumer's allocation changes.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=0
	Generation int64 `json:"generation"`

	// Type is the consumer type Nova provides on api calls to /allocations.
	// Consumers on virtual machines will only be of type "instance" or "migration".
	// In case a migration is triggered, the instance consumer will be replaced
	// by a migration consumer on the origin host, and a new instance consumer will
	// be created on the destination host.
	// +kubebuilder:validation:Enum:=instance;migration
	Type PlacementConsumerType `json:"type"`

	// ResourceProviderUUID is the UUID of the resource provider (hypervisor)
	// this consumer is allocated on. This UUID will match the hypervisor
	// UUID Nova provides on api calls to /allocations.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`
	ResourceProviderUUID string `json:"resourceProviderUUID"`

	// Resources is a map of resource types to the amount of that resource
	// allocated to this consumer.
	// +kubebuilder:validation:Optional
	Resources map[PlacementResourceClass]int64 `json:"resources"`
}

// CortexSpec captures the desired state of this VM in Cortex.
type CortexSpec struct {
	// Consumers contains OpenStack Placement API consumers related to this VM.
	// This includes the instance consumer and, if applicable, a migration consumer.
	// If the VM has been created freshly, this list may be empty until the first
	// scheduling operation has completed.
	// +kubebuilder:validation:Optional
	Consumers []PlacementConsumer `json:"consumers,omitempty"`

	// SchedulingCandidates is the set of host references Cortex has considered for the most recent scheduling operation of the VM.
	// +kubebuilder:validation:Optional
	SchedulingCandidates []corev1.ObjectReference `json:"schedulingCandidates,omitempty"`
	// SchedulingError is a human-readable explanation of the scheduling error,
	// if any occurred. Typically, this is non-empty when the set of scheduling
	// candidates is empty.
	// +kubebuilder:validation:Optional
	SchedulingError string `json:"schedulingError,omitempty"`
	// SchedulingExplanation is a human-readable explanation of the scheduling decision
	// made by Cortex.
	// +kubebuilder:validation:Optional
	SchedulingExplanation string `json:"schedulingExplanation,omitempty"`
	// SchedulingIntent is the last operation performed on this virtual machine,
	// e.g. initial placement, evacuation, live-migration, rebuild, etc.
	// This is an information provided by Nova to Cortex, but it is
	// persisted nowhere inside the Nova database, so Cortex propagates
	// this information into the CortexSpec.
	// +kubebuilder:validation:Optional
	SchedulingIntent string `json:"schedulingIntent,omitempty"`
	// SchedulingTime is the timestamp of the last transition of the VM's intent.
	// +kubebuilder:validation:Optional
	SchedulingTime *metav1.Time `json:"schedulingTime,omitempty"`
	// ScheduledGeneration is the last generation observed by cortex for this VM.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Minimum=0
	ScheduledGeneration int64 `json:"scheduledGeneration,omitempty"`
}

// VMStatus defines the observed state of a VirtualMachine.
type VMStatus struct {
	// Host is a reference to the host this VM is currently running on.
	// +kubebuilder:validation:Optional
	Host *HostRef `json:"host,omitempty"`

	// Nova holds the last known state of this VM as reported by Nova.
	// +kubebuilder:validation:Optional
	Nova *NovaStatus `json:"nova,omitempty"`

	// DeletionTime is the time at which the cleanup controller will prune this
	// VirtualMachine. It is set when Nova reports the server as DELETED, giving
	// a grace window before the resource is actually removed. Absent when no
	// deletion is scheduled; cleared if Nova reports the server live again
	// before the window elapses.
	// +kubebuilder:validation:Optional
	DeletionTime *metav1.Time `json:"deletionTime,omitempty"`

	// Libvirt holds state reported by libvirt for this VM.
	// +kubebuilder:validation:Optional
	Libvirt *LibvirtStatus `json:"libvirt,omitempty"`

	// Conditions are exclusively reconciled and owned by the vm operator.
	// They reflect the current state of the VM as observed by the operator.
	//
	// If no conditions are set, the operator has not yet recorded observations.
	// This includes resources just scheduled for the first time by Cortex.
	// See the CortexSpec for scheduling details.
	//
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:Optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// NovaStatus holds the last known Nova instance state for a VM.
type NovaStatus struct {
	// Status is the Nova instance status (e.g. ACTIVE, SHUTOFF, MIGRATING, ERROR, BUILD).
	// +kubebuilder:validation:Optional
	Status string `json:"status,omitempty"`

	// Host is the compute host Nova reports the instance on. Distinct from
	// Status.Host, which is the actual runtime host derived elsewhere.
	// +kubebuilder:validation:Optional
	Host string `json:"host,omitempty"`

	// LastSyncTime is the timestamp of the last successful sync from Nova.
	// +kubebuilder:validation:Optional
	LastSyncTime *metav1.Time `json:"lastSyncTime,omitempty"`
}

// LibvirtStatus holds state reported by libvirt for a VM.
// ObservedHosts is populated when the VM is visible on multiple hosts, e.g. during live migration.
type LibvirtStatus struct {
	// ObservedHosts maps hostnames to their observed VM state.
	// +kubebuilder:validation:Optional
	ObservedHosts map[string]LibvirtHostInfo `json:"observedHosts,omitempty"`
}

// LibvirtHostInfo holds the libvirt-reported state of a VM on a specific host.
type LibvirtHostInfo struct{}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=vm
// +kubebuilder:selectablefield:JSONPath=".spec.region"
// +kubebuilder:selectablefield:JSONPath=".spec.az"
// +kubebuilder:selectablefield:JSONPath=".status.host.name"
// Default columns. The implicit NAME column already holds the Nova instance UUID.
// +kubebuilder:printcolumn:JSONPath=".spec.az",name="AZ",type="string"
// +kubebuilder:printcolumn:JSONPath=".spec.resources.cpu",name="CPU",type="string"
// +kubebuilder:printcolumn:JSONPath=".spec.resources.memory",name="Memory",type="string"
// +kubebuilder:printcolumn:JSONPath=".status.host.name",name="ActualHost",type="string"
// +kubebuilder:printcolumn:JSONPath=".status.conditions[?(@.type==\"Migrating\")].reason",name="Migrating",type="string"
// Wide-only columns (priority=1).
// +kubebuilder:printcolumn:JSONPath=".status.nova.host",name="NovaHost",type="string",priority=1
// +kubebuilder:printcolumn:JSONPath=".status.nova.status",name="NovaState",type="string",priority=1
// +kubebuilder:printcolumn:JSONPath=".spec.nova.flavor.name",name="NovaFlavor",type="string",priority=1
// +kubebuilder:printcolumn:JSONPath=".status.conditions[?(@.type==\"NovaSynced\")].reason",name="NovaSync",type="string",priority=1
// +kubebuilder:printcolumn:JSONPath=".spec.hypervisorType",name="Hv",type="string",priority=1
// +kubebuilder:printcolumn:JSONPath=".spec.cortex.intent",name="LastOp",type="string",priority=1
// +kubebuilder:printcolumn:JSONPath=".metadata.creationTimestamp",name="Age",type="date",priority=1

// VirtualMachine tracks a Nova VM from initial placement through its full lifetime.
type VirtualMachine struct {
	metav1.TypeMeta `json:",inline"`
	// metadata.name holds the Nova instance UUID (e.g. "63ed64e2-27a2-4b70-9b5c-833c2a285d66").
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   VMSpec   `json:"spec,omitempty"`
	Status VMStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// VirtualMachineList contains a list of VirtualMachine.
type VirtualMachineList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []VirtualMachine `json:"items"`
}

func init() {
	SchemeBuilder.Register(&VirtualMachine{}, &VirtualMachineList{})
}

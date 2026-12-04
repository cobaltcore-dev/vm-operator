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
	// LabelRegion is the cloud region. Immutable.
	LabelRegion = "cobaltcore.cloud/region"
	// LabelAZ is the availability zone. Immutable.
	LabelAZ = "cobaltcore.cloud/az"

	// LabelTargetHost is the host where the VM should be placed on (spec).
	LabelTargetHost = "cobaltcore.cloud/target-host"
	// LabelHost is the host the VM is currently observed on (status).
	LabelHost = "cobaltcore.cloud/host"
)

// VMConditionType identifies a condition on a VirtualMachine.
type VMConditionType = string

const (
	// ConditionTypeScheduled is set by Cortex after each scheduling operation.
	// status=Unknown: scheduling in-flight.
	// status=True: scheduling succeeded, one or multiple candidates found.
	// status=False: scheduling failed, see reason and message.
	ConditionTypeScheduled VMConditionType = "Scheduled"

	// ConditionTypeRunning is set by the VM operator when the VM domain is executing on a host.
	// status=True: domain running, including during live migration or resize.
	// status=False: domain paused, shut off, crashed, or not found.
	// status=Unknown: exporter cannot reach the host.
	ConditionTypeRunning VMConditionType = "Running"

	// ConditionTypeMigrating is set by the VM operator during a live migration.
	// status=True: migration in progress or aborting.
	// status=False: migration completed, rolled back, or failed.
	// status=Unknown: VM visible on multiple hosts, state unclear.
	ConditionTypeMigrating VMConditionType = "Migrating"

	// ConditionTypeResizing is set by the VM operator during a resize operation.
	// status=True: resize in progress or being reverted.
	// status=False: resize completed, reverted, or failed.
	// status=Unknown: resize state unclear.
	ConditionTypeResizing VMConditionType = "Resizing"

	// ConditionTypeNovaInSync is set by the VM operator to record if the libvirt-observed state is consistent with what Nova reports.
	// status=True: host and state consistent.
	// status=False: mismatch detected — see reason and message.
	// status=Unknown: not yet checked.
	ConditionTypeNovaInSync VMConditionType = "NovaInSync"

	// ConditionTypeLibvirtSynced is set by the libvirt controller after each reconcile.
	// status=True: reconcile succeeded; ObservedHosts reflects current LibvirtDomain state.
	// status=False: reconcile failed — see reason and message.
	// Absent: controller has never run for this VM.
	ConditionTypeLibvirtSynced VMConditionType = "LibvirtSynced"

	// ConditionTypeLibvirtRunning is set by the libvirt controller based on the observed domain state.
	// status=True: exactly one domain observed in running state.
	// status=False: domain is shutoff, crashed, paused, blocked, gone, or not found.
	// status=Unknown: VM visible on multiple hosts simultaneously (migration or stuck domain).
	ConditionTypeLibvirtRunning VMConditionType = "LibvirtRunning"

	// ConditionTypeLibvirtMigrating is set by the libvirt controller when a migration job is detected.
	// status=True: at least one domain has an active migration job.
	// status=False: no active migration job observed.
	// status=Unknown: multiple domains observed but no migration job detected (stuck or race condition).
	ConditionTypeLibvirtMigrating VMConditionType = "LibvirtMigrating"

	// ConditionTypeNovaSynced is set by the Nova sync controller to record the
	// outcome of reflecting Nova's view of the server onto this resource.
	// status=True: the resource reflects the latest successful Nova fetch.
	// status=False: the most recent sync failed — see reason and message.
	// status=Unknown: not yet synced.
	ConditionTypeNovaSynced VMConditionType = "NovaSynced"

	// ConditionTypeTerminating is set by the VM operator when deletion is detected on either side.
	// Absent when the VM is not being deleted.
	// status=False: deletion observed on one side only — possible false positive or waiting for the other side to catch up.
	// status=True: both libvirt and Nova agree the VM is gone; CRD is held by finalizers pending cleanup.
	ConditionTypeTerminating VMConditionType = "Terminating"
)

// Reasons for ConditionTypeRunning.
const (
	ConditionReasonRunningShutoff  = "Shutoff"
	ConditionReasonRunningCrashed  = "Crashed"
	ConditionReasonRunningPaused   = "Paused"
	ConditionReasonRunningNotFound = "NotFound"
)

// Reasons for ConditionTypeMigrating.
const (
	ConditionReasonMigratingOngoing    = "Ongoing"
	ConditionReasonMigratingAborting   = "Aborting"
	ConditionReasonMigratingCompleted  = "Completed"
	ConditionReasonMigratingRolledBack = "RolledBack"
	ConditionReasonMigratingFailed     = "Failed"
)

// Reasons for ConditionTypeResizing.
const (
	ConditionReasonResizingOngoing   = "Ongoing"
	ConditionReasonResizingReverting = "Reverting"
	ConditionReasonResizingCompleted = "Completed"
	ConditionReasonResizingReverted  = "Reverted"
	ConditionReasonResizingFailed    = "Failed"
)

// Reasons for ConditionTypeNovaInSync.
const (
	ConditionReasonNovaInSyncHostMismatch  = "HostMismatch"
	ConditionReasonNovaInSyncStateMismatch = "StateMismatch"
	ConditionReasonNovaInSyncUnreachable   = "NovaUnreachable"
)

// Reasons for ConditionTypeNovaSynced.
const (
	// ConditionReasonNovaSyncedUpToDate is set when the resource was
	// successfully reconciled against Nova's current view of the server,
	// including when Nova reports the server as gone.
	ConditionReasonNovaSyncedUpToDate = "UpToDate"
	// ConditionReasonNovaSyncedGone is set when a sync succeeded but Nova no
	// longer knows the server. The last-known Nova-derived fields are retained on
	// the resource; this reason is the sole record that the server is gone.
	ConditionReasonNovaSyncedGone = "ServerGone"
	// ConditionReasonNovaSyncedError is set when the sync failed, e.g. Nova was
	// unreachable.
	ConditionReasonNovaSyncedError = "SyncError"
)

// Reasons for ConditionTypeTerminating.
const (
	// ConditionReasonTerminatingLibvirtGone is set when libvirt no longer observes the VM but Nova still reports it as running.
	ConditionReasonTerminatingLibvirtGone = "LibvirtGone"
	// ConditionReasonTerminatingNovaGone is set when Nova reports the VM as deleted but libvirt still observes it.
	ConditionReasonTerminatingNovaGone = "NovaGone"
	// ConditionReasonTerminatingConfirmed is set when both libvirt and Nova agree the VM is gone.
	ConditionReasonTerminatingConfirmed = "Confirmed"
)

// Reasons for ConditionTypeLibvirtSynced.
const (
	// ConditionReasonLibvirtSyncedUpToDate is set when reconcile succeeded.
	ConditionReasonLibvirtSyncedUpToDate = "UpToDate"
	// ConditionReasonLibvirtSyncedError is set when reconcile failed (list or patch error).
	ConditionReasonLibvirtSyncedError = "SyncError"
)

// Reasons for ConditionTypeLibvirtRunning.
const (
	ConditionReasonLibvirtRunningRunning   = "Running"
	ConditionReasonLibvirtRunningBlocked   = "Blocked"
	ConditionReasonLibvirtRunningShutoff   = "Shutoff"
	ConditionReasonLibvirtRunningCrashed   = "Crashed"
	ConditionReasonLibvirtRunningPaused    = "Paused"
	ConditionReasonLibvirtRunningGone      = "Gone"
	ConditionReasonLibvirtRunningUnknown   = "Unknown"
	ConditionReasonLibvirtRunningNotFound  = "NotFound"
	ConditionReasonLibvirtRunningMultiHost = "MultiHost"
)

// Reasons for ConditionTypeLibvirtMigrating.
const (
	ConditionReasonLibvirtMigratingOngoing         = "Ongoing"
	ConditionReasonLibvirtMigratingIdle            = "Idle"
	ConditionReasonLibvirtMigratingNotFound        = "NotFound"
	ConditionReasonLibvirtMigratingMultiHostNoJob  = "MultiHostNoJob"
	ConditionReasonLibvirtMigratingMultiHostExcess = "MultiHostExcess"
)

// Reasons for ConditionTypeScheduled. Note that these are only the explicitly
// listed reasons, and other reasons may be provided by the condition writer.
const (
	// Operation type reasons — set on both success and failure of a scheduling call.
	ConditionReasonScheduledInitialPlacement = "InitialPlacement"
	ConditionReasonScheduledLiveMigration    = "LiveMigration"
	ConditionReasonScheduledEvacuation       = "Evacuation"
	ConditionReasonScheduledResize           = "Resize"
	ConditionReasonScheduledRebuild          = "Rebuild"

	// Failure reasons — set on status=False.
	ConditionReasonScheduledNoHostFound = "NoHostFound"
	ConditionReasonScheduledTimeout     = "Timeout"
	ConditionReasonScheduledError       = "Error"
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
// Both write the same create-time values; the fields are immutable thereafter.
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

	// TargetHost is a reference to the host where this VM should be placed.
	// +kubebuilder:validation:Optional
	TargetHost *HostRef `json:"targetHost,omitempty"`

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

	// Ownership identifies the OpenStack project and user owning this VM.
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

// Ownership identifies the OpenStack project and user that own a VM.
type Ownership struct {
	// Project is the OpenStack project (tenant) UUID.
	// +kubebuilder:validation:Required
	Project string `json:"project"`

	// User is the OpenStack user UUID that created the VM.
	// +kubebuilder:validation:Optional
	User string `json:"user,omitempty"`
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
	// HostCandidates is the set of host references Cortex has considered for the most recent scheduling operation of the VM.
	// +kubebuilder:validation:Optional
	HostCandidates []corev1.ObjectReference `json:"hostCandidates,omitempty"`

	// Consumers contains OpenStack Placement API consumers related to this VM.
	// This includes the instance consumer and, if applicable, a migration consumer.
	// If the VM has been created freshly, this list may be empty until the first
	// scheduling operation has completed.
	// +kubebuilder:validation:Optional
	Consumers []PlacementConsumer `json:"consumers,omitempty"`

	// Explanation is a human-readable explanation of the scheduling decision
	// made by Cortex.
	// +kubebuilder:validation:Optional
	Explanation string `json:"explanation,omitempty"`

	// Intent is the last operation performed on this virtual machine,
	// e.g. initial placement, evacuation, live-migration, rebuild, etc.
	// This is an information provided by Nova to Cortex, but it is
	// persisted nowhere inside the Nova database, so Cortex propagates
	// this information into the CortexSpec.
	// +kubebuilder:validation:Optional
	Intent string `json:"intent,omitempty"`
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

	// Conditions holds standard Kubernetes conditions for this VM.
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
type LibvirtHostInfo struct {
	// State is the human-readable libvirt state (e.g. "running", "shutoff").
	// +kubebuilder:validation:Optional
	State string `json:"state,omitempty"`

	// StateCode is the raw numeric libvirt state code from DomainGetInfo.
	// +kubebuilder:validation:Optional
	StateCode int32 `json:"stateCode,omitempty"`

	// StateReason is the human-readable reason from DomainGetState (e.g. "DomainPausedWatchdog").
	// +kubebuilder:validation:Optional
	StateReason string `json:"stateReason,omitempty"`

	// MigrationRole is "source" or "destination" when a migration job is active.
	// +kubebuilder:validation:Optional
	MigrationRole string `json:"migrationRole,omitempty"`

	// MigrationJob is the libvirt migration job type (e.g. "DomainJobBounded").
	// +kubebuilder:validation:Optional
	MigrationJob string `json:"migrationJobType,omitempty"`

	// MaxMemoryKB is the configured memory ceiling from DomainGetInfo, in KiB.
	// +kubebuilder:validation:Optional
	MaxMemoryKB int64 `json:"maxMemoryKB,omitempty"`

	// MemoryKB is the memory currently in use from DomainGetInfo, in KiB.
	// +kubebuilder:validation:Optional
	MemoryKB int64 `json:"memoryKB,omitempty"`

	// VCPUs is the number of virtual CPUs from DomainGetInfo.
	// +kubebuilder:validation:Optional
	VCPUs int32 `json:"vcpus,omitempty"`

	// LastChanged is the RFC3339Micro timestamp of the last state change as reported by the exporter.
	// +kubebuilder:validation:Optional
	LastChanged string `json:"lastChanged,omitempty"`

	// NovaMetadata holds the Nova instance metadata as observed by the libvirt exporter.
	// +kubebuilder:validation:Optional
	NovaMetadata *LibvirtNovaMetadata `json:"novaMetadata,omitempty"`
}

// LibvirtNovaMetadata is the Nova instance metadata parsed by the libvirt exporter
// from the domain XML and stored on each observed host entry.
type LibvirtNovaMetadata struct {
	// Name is the Nova instance name.
	// +kubebuilder:validation:Optional
	Name string `json:"name,omitempty"`

	// Flavor is the Nova flavor name.
	// +kubebuilder:validation:Optional
	Flavor string `json:"flavor,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=vm
// +kubebuilder:selectablefield:JSONPath=".spec.region"
// +kubebuilder:selectablefield:JSONPath=".spec.az"
// +kubebuilder:selectablefield:JSONPath=".spec.targetHost.name"
// +kubebuilder:selectablefield:JSONPath=".status.host.name"
// Default columns. The implicit NAME column already holds the Nova instance UUID.
// +kubebuilder:printcolumn:JSONPath=".spec.az",name="AZ",type="string"
// +kubebuilder:printcolumn:JSONPath=".spec.resources.cpu",name="CPU",type="string"
// +kubebuilder:printcolumn:JSONPath=".spec.resources.memory",name="Memory",type="string"
// +kubebuilder:printcolumn:JSONPath=".spec.targetHost.name",name="TargetHost",type="string"
// +kubebuilder:printcolumn:JSONPath=".status.host.name",name="ActualHost",type="string"
// Wide-only columns (priority=1).
// +kubebuilder:printcolumn:JSONPath=".status.nova.host",name="NovaHost",type="string",priority=1
// +kubebuilder:printcolumn:JSONPath=".status.nova.status",name="NovaState",type="string",priority=1
// +kubebuilder:printcolumn:JSONPath=".spec.nova.flavor.name",name="NovaFlavor",type="string",priority=1
// +kubebuilder:printcolumn:JSONPath=".status.conditions[?(@.type==\"NovaSynced\")].reason",name="NovaSync",type="string",priority=1
// +kubebuilder:printcolumn:JSONPath=".status.conditions[?(@.type==\"LibvirtRunning\")].reason",name="LibvirtRunning",type="string",priority=1
// +kubebuilder:printcolumn:JSONPath=".status.conditions[?(@.type==\"LibvirtMigrating\")].reason",name="LibvirtMigrating",type="string",priority=1
// +kubebuilder:printcolumn:JSONPath=".status.conditions[?(@.type==\"LibvirtSynced\")].reason",name="LibvirtSync",type="string",priority=1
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

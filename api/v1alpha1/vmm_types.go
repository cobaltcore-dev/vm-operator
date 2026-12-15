// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MigrationType identifies the kind of Nova migration to perform.
type MigrationType string

const (
	// MigrationTypeLive moves a running VM to another host without downtime
	// (Nova os-migrateLive).
	MigrationTypeLive MigrationType = "Live"
	// MigrationTypeCold moves a VM to another host through a resize-like flow
	// (Nova migrate). The operator confirms the resulting VERIFY_RESIZE state
	// automatically.
	MigrationTypeCold MigrationType = "Cold"
	// MigrationTypeEvacuate rebuilds a VM on another host because its current
	// host is down (Nova evacuate).
	MigrationTypeEvacuate MigrationType = "Evacuate"
)

// Label keys and values set on VirtualMachineMigration objects.
const (
	// LabelVirtualMachine is the name (Nova uuid) of the VirtualMachine the
	// migration moves.
	LabelVirtualMachine = "cobaltcore.cloud/virtualmachine"
	// LabelOrigin records who created the migration resource, see the
	// MigrationOrigin* values.
	LabelOrigin = "cobaltcore.cloud/origin"

	// MigrationOriginUser marks a migration requested through this API.
	MigrationOriginUser = "user"
	// MigrationOriginNova marks a migration started outside this API and
	// adopted from Nova by the vm operator.
	MigrationOriginNova = "nova"
)

// VMMConditionType identifies a condition on a VirtualMachineMigration.
//
// The lifecycle of a migration is modelled exclusively through conditions so
// that states can be added or retired without changing the schema. A migration
// is terminal once Succeeded, Failed or Skipped is True.
type VMMConditionType = string

const (
	// VMMConditionTypeInitiated indicates if Nova has been asked to perform the
	// migration.
	// - status=Unknown: the request is about to be or has been sent, but Nova has
	//   not yet confirmed it by recording a migration. On restart, the operator
	//   looks the migration up in Nova instead of sending the request again.
	// - status=True: Nova recorded the migration, see status.nova.
	// - status=False: Nova rejected the request.
	VMMConditionTypeInitiated VMMConditionType = "Initiated"

	// VMMConditionTypeMigrating indicates if Nova is currently performing the
	// migration.
	// - status=True: the migration is in progress, see reason and message.
	// - status=False: Nova reports the migration as finished, successful or not.
	VMMConditionTypeMigrating VMMConditionType = "Migrating"

	// VMMConditionTypeSucceeded is a terminal condition set when the migration
	// has completed successfully.
	VMMConditionTypeSucceeded VMMConditionType = "Succeeded"

	// VMMConditionTypeFailed is a terminal condition set when the migration has
	// failed, see reason and message.
	VMMConditionTypeFailed VMMConditionType = "Failed"

	// VMMConditionTypeSkipped is a terminal condition set when the migration was
	// never requested from Nova because another migration of the same VM is
	// already ongoing, either as another migration resource or only in Nova.
	// Skipped migrations do not contribute to the VirtualMachine's state; the
	// ongoing migration stays authoritative for it.
	VMMConditionTypeSkipped VMMConditionType = "Skipped"

	// The NovaSynced condition (ConditionTypeNovaSynced) is also used on
	// migrations, with the same meaning as on VirtualMachines.
)

// Reasons for VMMConditionTypeInitiated.
const (
	// VMMConditionReasonInitiatedRequesting is set while the operator waits for
	// Nova to record the requested migration.
	VMMConditionReasonInitiatedRequesting = "Requesting"
	// VMMConditionReasonInitiatedAccepted is set when Nova recorded the
	// migration requested by the operator.
	VMMConditionReasonInitiatedAccepted = "Accepted"
	// VMMConditionReasonInitiatedAdopted is set when the migration was started
	// outside this API and adopted from Nova.
	VMMConditionReasonInitiatedAdopted = "Adopted"
	// VMMConditionReasonInitiatedRejected is set when Nova rejected the request.
	VMMConditionReasonInitiatedRejected = "Rejected"
)

// Reasons for VMMConditionTypeMigrating.
const (
	// VMMConditionReasonMigratingInProgress is set while Nova performs the
	// migration.
	VMMConditionReasonMigratingInProgress = "InProgress"
	// VMMConditionReasonMigratingConfirming is set while the operator confirms
	// a finished cold migration.
	VMMConditionReasonMigratingConfirming = "Confirming"
	// VMMConditionReasonMigratingFinished is set when Nova reports the migration
	// as finished, successful or not.
	VMMConditionReasonMigratingFinished = "Finished"
)

// Reasons for VMMConditionTypeSucceeded.
const (
	// VMMConditionReasonSucceededCompleted is set when Nova completed the
	// migration.
	VMMConditionReasonSucceededCompleted = "Completed"
)

// Reasons for VMMConditionTypeFailed.
const (
	// VMMConditionReasonFailedNovaRejected is set when Nova rejected the
	// migration request.
	VMMConditionReasonFailedNovaRejected = "NovaRejected"
	// VMMConditionReasonFailedNovaError is set when Nova reported the migration
	// as failed or never recorded it.
	VMMConditionReasonFailedNovaError = "NovaError"
	// VMMConditionReasonFailedTimeout is set when the migration did not reach a
	// terminal state within the configured timeout.
	VMMConditionReasonFailedTimeout = "Timeout"
	// VMMConditionReasonFailedVMGone is set when the VM to migrate does not
	// exist (anymore).
	VMMConditionReasonFailedVMGone = "VMGone"
	// VMMConditionReasonFailedCancelled is set when Nova reports the migration
	// as cancelled or reverted.
	VMMConditionReasonFailedCancelled = "Cancelled"
)

// Reasons for VMMConditionTypeSkipped.
const (
	// VMMConditionReasonSkippedAlreadyMigrating is set when another migration
	// of the VM is ongoing, as a migration resource or only in Nova.
	VMMConditionReasonSkippedAlreadyMigrating = "AlreadyMigrating"
	// VMMConditionReasonSkippedVMBusy is set when Nova reports another task on
	// the VM that is not a migration, e.g. a resize.
	VMMConditionReasonSkippedVMBusy = "VMBusy"
)

// LiveMigrationOptions tunes a live migration.
type LiveMigrationOptions struct {
	// BlockMigration selects whether local disks are copied to the target host.
	// If unset, Nova decides based on the storage setup ("auto").
	// +kubebuilder:validation:Optional
	BlockMigration *bool `json:"blockMigration,omitempty"`
}

// VMMSpec defines the desired migration of a VirtualMachine. It is immutable:
// a different migration requires a new resource.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
// +kubebuilder:validation:XValidation:rule="!has(self.live) || self.type == 'Live'",message="live options are only allowed for live migrations"
type VMMSpec struct {
	// VirtualMachineName is the name of the VirtualMachine to migrate, which is
	// its Nova instance uuid.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`
	VirtualMachineName string `json:"virtualMachineName"`

	// Type is the kind of migration to perform.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum:=Live;Cold;Evacuate
	Type MigrationType `json:"type"`

	// TargetHost is the desired destination host. Its name is passed to Nova as
	// the compute host. If unset, the Nova scheduler selects the host.
	// +kubebuilder:validation:Optional
	TargetHost *HostRef `json:"targetHost,omitempty"`

	// Live holds options that only apply to live migrations.
	// +kubebuilder:validation:Optional
	Live *LiveMigrationOptions `json:"live,omitempty"`

	// Ownership identifies the OpenStack project, user, and domain that
	// requested this migration. It is recorded for auditing only; Nova calls
	// are made by the operator's technical user. Empty for adopted migrations.
	// +kubebuilder:validation:Optional
	Ownership *Ownership `json:"ownership,omitempty"`
}

// VMMStatus defines the observed state of a VirtualMachineMigration. Together
// with the conditions it holds everything needed to resume tracking the
// migration after an operator restart.
type VMMStatus struct {
	// SourceHost is the host the VM ran on when the migration was initiated.
	// +kubebuilder:validation:Optional
	SourceHost *HostRef `json:"sourceHost,omitempty"`

	// TargetHost is the host Nova moved the VM to, once known.
	// +kubebuilder:validation:Optional
	TargetHost *HostRef `json:"targetHost,omitempty"`

	// StartTime is the time the migration was requested from Nova, or the Nova
	// creation time of an adopted migration. It anchors the lookup of the Nova
	// migration record and the timeout.
	// +kubebuilder:validation:Optional
	StartTime *metav1.Time `json:"startTime,omitempty"`

	// CompletionTime is the time the migration reached a terminal state.
	// +kubebuilder:validation:Optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`

	// DeletionTime is the time at which the garbage collector will prune this
	// terminal migration.
	// +kubebuilder:validation:Optional
	DeletionTime *metav1.Time `json:"deletionTime,omitempty"`

	// Nova holds the last known state of the Nova migration record.
	// +kubebuilder:validation:Optional
	Nova *NovaMigrationStatus `json:"nova,omitempty"`

	// Conditions are exclusively reconciled and owned by the vm operator and
	// model the migration's lifecycle. If no conditions are set, the operator
	// has not yet processed the migration.
	//
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:Optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// NovaMigrationStatus holds the last known state of a Nova migration record
// (os-migrations).
type NovaMigrationStatus struct {
	// ID is the Nova migration id.
	// +kubebuilder:validation:Optional
	ID int64 `json:"id,omitempty"`

	// UUID is the Nova migration uuid.
	// +kubebuilder:validation:Optional
	UUID string `json:"uuid,omitempty"`

	// Status is the Nova migration status (e.g. queued, running, completed,
	// finished, confirmed, done, error, failed).
	// +kubebuilder:validation:Optional
	Status string `json:"status,omitempty"`

	// MigrationType is the Nova migration type (live-migration, migration,
	// evacuation).
	// +kubebuilder:validation:Optional
	MigrationType string `json:"migrationType,omitempty"`

	// SourceCompute is the Nova compute host the migration started from.
	// +kubebuilder:validation:Optional
	SourceCompute string `json:"sourceCompute,omitempty"`

	// SourceNode is the Nova compute node the migration started from.
	// +kubebuilder:validation:Optional
	SourceNode string `json:"sourceNode,omitempty"`

	// DestCompute is the Nova compute host the migration moves to.
	// +kubebuilder:validation:Optional
	DestCompute string `json:"destCompute,omitempty"`

	// DestNode is the Nova compute node the migration moves to.
	// +kubebuilder:validation:Optional
	DestNode string `json:"destNode,omitempty"`

	// LastSyncTime is the timestamp of the last successful sync from Nova.
	// +kubebuilder:validation:Optional
	LastSyncTime *metav1.Time `json:"lastSyncTime,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=vmm
// +kubebuilder:selectablefield:JSONPath=".spec.virtualMachineName"
// +kubebuilder:selectablefield:JSONPath=".spec.type"
// Default columns.
// +kubebuilder:printcolumn:JSONPath=".spec.virtualMachineName",name="VM",type="string"
// +kubebuilder:printcolumn:JSONPath=".spec.type",name="Type",type="string"
// +kubebuilder:printcolumn:JSONPath=".status.sourceHost.name",name="Source",type="string"
// +kubebuilder:printcolumn:JSONPath=".status.targetHost.name",name="Target",type="string"
// +kubebuilder:printcolumn:JSONPath=".status.conditions[?(@.type==\"Succeeded\")].status",name="Succeeded",type="string"
// +kubebuilder:printcolumn:JSONPath=".status.conditions[?(@.type==\"Failed\")].reason",name="Failed",type="string"
// +kubebuilder:printcolumn:JSONPath=".status.conditions[?(@.type==\"Skipped\")].reason",name="Skipped",type="string"
// Wide-only columns (priority=1).
// +kubebuilder:printcolumn:JSONPath=".spec.targetHost.name",name="DesiredTarget",type="string",priority=1
// +kubebuilder:printcolumn:JSONPath=".status.nova.status",name="NovaState",type="string",priority=1
// +kubebuilder:printcolumn:JSONPath=".metadata.labels.cobaltcore\\.cloud/origin",name="Origin",type="string",priority=1
// +kubebuilder:printcolumn:JSONPath=".metadata.creationTimestamp",name="Age",type="date"

// VirtualMachineMigration requests and tracks a single Nova migration of a
// VirtualMachine. Only one migration per VirtualMachine runs at a time: a
// migration requested while another one is ongoing is skipped.
type VirtualMachineMigration struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:Required
	Spec   VMMSpec   `json:"spec"`
	Status VMMStatus `json:"status,omitempty"`
}

// IsTerminal reports whether the migration has succeeded, failed or was skipped.
func (m *VirtualMachineMigration) IsTerminal() bool {
	return meta.IsStatusConditionTrue(m.Status.Conditions, VMMConditionTypeSucceeded) ||
		meta.IsStatusConditionTrue(m.Status.Conditions, VMMConditionTypeFailed) ||
		meta.IsStatusConditionTrue(m.Status.Conditions, VMMConditionTypeSkipped)
}

// +kubebuilder:object:root=true

// VirtualMachineMigrationList contains a list of VirtualMachineMigration.
type VirtualMachineMigrationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []VirtualMachineMigration `json:"items"`
}

func init() {
	SchemeBuilder.Register(&VirtualMachineMigration{}, &VirtualMachineMigrationList{})
}

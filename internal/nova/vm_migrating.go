// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package nova

import (
	"fmt"
	"sort"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1alpha1 "github.com/cobaltcore-dev/vm-operator/api/v1alpha1"
)

// vmmLifecycleConditions are the migration conditions the VirtualMachine's
// Migrating condition is derived from.
var vmmLifecycleConditions = []string{
	v1alpha1.VMMConditionTypeInitiated,
	v1alpha1.VMMConditionTypeMigrating,
	v1alpha1.VMMConditionTypeSucceeded,
	v1alpha1.VMMConditionTypeFailed,
	v1alpha1.VMMConditionTypeSkipped,
}

// migratingReasonFor maps a migration kind onto the VM's in-progress reason.
func migratingReasonFor(t v1alpha1.MigrationType) string {
	switch t {
	case v1alpha1.MigrationTypeCold:
		return v1alpha1.ConditionReasonMigratingColdInProgress
	case v1alpha1.MigrationTypeEvacuate:
		return v1alpha1.ConditionReasonMigratingEvacuateInProgress
	default:
		return v1alpha1.ConditionReasonMigratingLiveInProgress
	}
}

// migrationActive reports whether a migration currently moves its VM: it is
// not terminal and has been requested from (or adopted from) Nova.
func migrationActive(vmm *v1alpha1.VirtualMachineMigration) bool {
	if vmm.IsTerminal() {
		return false
	}
	return meta.FindStatusCondition(vmm.Status.Conditions, v1alpha1.VMMConditionTypeInitiated) != nil ||
		meta.IsStatusConditionTrue(vmm.Status.Conditions, v1alpha1.VMMConditionTypeMigrating)
}

// migrationFinishedAt orders terminal migrations by when they finished.
func migrationFinishedAt(vmm *v1alpha1.VirtualMachineMigration) metav1.Time {
	if vmm.Status.CompletionTime != nil {
		return *vmm.Status.CompletionTime
	}
	return vmm.CreationTimestamp
}

// migratingCondition derives the VirtualMachine's Migrating condition from the
// migration resources of the VM, without asking Nova: Nova migrations started
// elsewhere reach the VM once MigrationSync adopted them. Skipped and deleting
// migrations never contribute, so an ongoing migration stays authoritative.
//
//   - An active migration sets Migrating=True with the kind of migration.
//   - Otherwise the most recently finished migration sets Migrating=False with
//     Completed or NovaError.
//   - Without any such migration, Migrating=True (left over from a migration
//     resource that disappeared) becomes False/NotMigrating, a missing condition
//     is initialized to False/NotMigrating, and an existing False condition is
//     kept so the last outcome survives the migration's garbage collection.
//
// It returns nil if the current condition should be kept as is.
func migratingCondition(current *metav1.Condition, vmms []v1alpha1.VirtualMachineMigration) *metav1.Condition {
	var active, finished []*v1alpha1.VirtualMachineMigration
	for i := range vmms {
		vmm := &vmms[i]
		if !vmm.DeletionTimestamp.IsZero() ||
			meta.IsStatusConditionTrue(vmm.Status.Conditions, v1alpha1.VMMConditionTypeSkipped) {
			continue
		}
		switch {
		case migrationActive(vmm):
			active = append(active, vmm)
		case vmm.IsTerminal():
			finished = append(finished, vmm)
		}
	}

	if len(active) > 0 {
		// Only one migration runs at a time; prefer the most recent one should
		// the rule ever be broken from outside.
		sort.Slice(active, func(i, j int) bool { return migrationOlder(active[j], active[i]) })
		vmm := active[0]
		msg := fmt.Sprintf("%s migration %s is in progress", vmm.Spec.Type, vmm.Name)
		if vmm.Status.Nova != nil && vmm.Status.Nova.Status != "" {
			msg += fmt.Sprintf(" (nova status %q)", vmm.Status.Nova.Status)
		}
		return &metav1.Condition{
			Type:    v1alpha1.ConditionTypeMigrating,
			Status:  metav1.ConditionTrue,
			Reason:  migratingReasonFor(vmm.Spec.Type),
			Message: msg,
		}
	}

	if len(finished) > 0 {
		sort.Slice(finished, func(i, j int) bool {
			a, b := migrationFinishedAt(finished[i]), migrationFinishedAt(finished[j])
			if !a.Equal(&b) {
				return b.Before(&a)
			}
			return migrationOlder(finished[j], finished[i])
		})
		vmm := finished[0]
		if cond := meta.FindStatusCondition(vmm.Status.Conditions, v1alpha1.VMMConditionTypeFailed); cond != nil && cond.Status == metav1.ConditionTrue {
			return &metav1.Condition{
				Type:    v1alpha1.ConditionTypeMigrating,
				Status:  metav1.ConditionFalse,
				Reason:  v1alpha1.ConditionReasonMigratingNovaError,
				Message: fmt.Sprintf("%s migration %s failed (%s): %s", vmm.Spec.Type, vmm.Name, cond.Reason, cond.Message),
			}
		}
		msg := fmt.Sprintf("%s migration %s completed", vmm.Spec.Type, vmm.Name)
		if vmm.Status.TargetHost != nil && vmm.Status.TargetHost.Name != "" {
			msg += " on host " + vmm.Status.TargetHost.Name
		}
		return &metav1.Condition{
			Type:    v1alpha1.ConditionTypeMigrating,
			Status:  metav1.ConditionFalse,
			Reason:  v1alpha1.ConditionReasonMigratingCompleted,
			Message: msg,
		}
	}

	if current != nil && current.Status == metav1.ConditionFalse {
		return nil
	}
	return &metav1.Condition{
		Type:    v1alpha1.ConditionTypeMigrating,
		Status:  metav1.ConditionFalse,
		Reason:  v1alpha1.ConditionReasonMigratingNotMigrating,
		Message: "no migration of the virtual machine is ongoing",
	}
}

// vmmLifecycleChanged reports whether any condition the VM's Migrating
// condition is derived from changed its status or reason between two revisions
// of a migration. Progress-only writes (sync times, messages, the garbage
// collector's deletion time) do not count.
func vmmLifecycleChanged(oldVMM, newVMM *v1alpha1.VirtualMachineMigration) bool {
	for _, t := range vmmLifecycleConditions {
		o := meta.FindStatusCondition(oldVMM.Status.Conditions, t)
		n := meta.FindStatusCondition(newVMM.Status.Conditions, t)
		if (o == nil) != (n == nil) {
			return true
		}
		if o != nil && (o.Status != n.Status || o.Reason != n.Reason) {
			return true
		}
	}
	return false
}

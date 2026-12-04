// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"fmt"

	lveapi "github.com/cobaltcore-dev/libvirt-kubernetes-exporter/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1alpha1 "github.com/cobaltcore-dev/vm-operator/api/v1alpha1"
)

// BuildObservedHosts converts a slice of LibvirtDomain CRDs (all sharing the
// same VM UUID, potentially on different hosts) into the ObservedHosts map.
func BuildObservedHosts(domains []lveapi.LibvirtDomain) map[string]v1alpha1.LibvirtHostInfo {
	if len(domains) == 0 {
		return nil
	}
	hosts := make(map[string]v1alpha1.LibvirtHostInfo, len(domains))
	for i := range domains {
		d := &domains[i]
		s := d.Status
		info := v1alpha1.LibvirtHostInfo{
			State:       s.State,
			StateCode:   s.StateCode,
			StateReason: s.StateReason,
			MaxMemoryKB: s.MaxMemoryKB,
			MemoryKB:    s.MemoryKB,
			VCPUs:       s.VCPUs,
			LastChanged: s.LastChanged,
		}
		if s.Migration != nil {
			info.MigrationRole = s.Migration.Role
			info.MigrationJob = s.Migration.JobType
		}
		if s.NovaMetadata.Name != "" || s.NovaMetadata.Flavor != "" {
			info.NovaMetadata = &v1alpha1.LibvirtNovaMetadata{
				Name:   s.NovaMetadata.Name,
				Flavor: s.NovaMetadata.Flavor,
			}
		}
		hosts[s.Host] = info
	}
	return hosts
}

// ComputeConditions derives the two libvirt conditions from a slice of
// LibvirtDomain CRDs for the same VM UUID.
//
// active = running/paused/blocked — counts toward multihost detection.
// visible = active + shutoff/crashed — used for single-domain running condition.
// gone and empty-state domains are excluded entirely.
func ComputeConditions(domains []lveapi.LibvirtDomain) (running, migrating metav1.Condition) {
	now := metav1.Now()

	var active []lveapi.LibvirtDomain
	var visible []lveapi.LibvirtDomain
	for i := range domains {
		switch domains[i].Status.State {
		case "running", "paused", "blocked":
			active = append(active, domains[i])
			visible = append(visible, domains[i])
		case "gone", "":
			// fully excluded
		default:
			// shutoff, crashed, etc. — visible for single-domain running condition
			// but not counted toward multihost presence
			visible = append(visible, domains[i])
		}
	}

	// Use active count to decide multihost, but visible for single-domain logic.
	switch {
	case len(active) >= 3:
		// Three or more active domains is always anomalous.
		running = metav1.Condition{
			Type:               v1alpha1.ConditionTypeLibvirtRunning,
			Status:             metav1.ConditionUnknown,
			Reason:             v1alpha1.ConditionReasonLibvirtRunningMultiHost,
			Message:            fmt.Sprintf("VM domain observed on %d hosts simultaneously", len(active)),
			LastTransitionTime: now,
		}
		migrating = metav1.Condition{
			Type:               v1alpha1.ConditionTypeLibvirtMigrating,
			Status:             metav1.ConditionUnknown,
			Reason:             v1alpha1.ConditionReasonLibvirtMigratingMultiHostExcess,
			Message:            fmt.Sprintf("VM domain observed on %d hosts; expected at most 2 during live migration", len(active)),
			LastTransitionTime: now,
		}
		return

	case len(active) == 2:
		// Two active domains is the expected state during live migration.
		running = metav1.Condition{
			Type:               v1alpha1.ConditionTypeLibvirtRunning,
			Status:             metav1.ConditionUnknown,
			Reason:             v1alpha1.ConditionReasonLibvirtRunningMultiHost,
			Message:            "VM domain observed on multiple hosts simultaneously",
			LastTransitionTime: now,
		}
		migrating = computeMigratingConditionMulti(active, now)
		return

	case len(visible) == 0:
		// No visible domain at all.
		running = metav1.Condition{
			Type:               v1alpha1.ConditionTypeLibvirtRunning,
			Status:             metav1.ConditionFalse,
			Reason:             v1alpha1.ConditionReasonLibvirtRunningNotFound,
			Message:            "no LibvirtDomain CRD found for this VM UUID",
			LastTransitionTime: now,
		}
		migrating = metav1.Condition{
			Type:               v1alpha1.ConditionTypeLibvirtMigrating,
			Status:             metav1.ConditionFalse,
			Reason:             v1alpha1.ConditionReasonLibvirtMigratingNotFound,
			Message:            "no LibvirtDomain CRD found for this VM UUID",
			LastTransitionTime: now,
		}
		return

	default:
		// Exactly one active, or one or more visible but none active (e.g. shutoff/crashed).
		// Prefer the active domain when one exists (e.g. migration completed: source shutoff,
		// destination running) so we report the live state rather than a stale inactive domain.
		d := &visible[0]
		if len(active) == 1 {
			d = &active[0]
		}
		running = computeRunningConditionSingle(d, now)
		// When multiple domains are visible and at least one carries a migration role,
		// check migration across all of them — a shutoff source may still carry a role
		// after the migration completed.
		if len(visible) >= 2 && anyHasMigrationRole(visible) {
			migrating = computeMigratingConditionMulti(visible, now)
		} else {
			migrating = computeMigratingConditionSingle(d, now)
		}
		return
	}
}

func computeRunningConditionSingle(d *lveapi.LibvirtDomain, now metav1.Time) metav1.Condition {
	state := d.Status.State
	if state == "running" {
		return metav1.Condition{
			Type:               v1alpha1.ConditionTypeLibvirtRunning,
			Status:             metav1.ConditionTrue,
			Reason:             v1alpha1.ConditionReasonLibvirtRunningRunning,
			Message:            "domain is running",
			LastTransitionTime: now,
		}
	}
	reason := stateToReason(state)
	return metav1.Condition{
		Type:               v1alpha1.ConditionTypeLibvirtRunning,
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            "domain state: " + state,
		LastTransitionTime: now,
	}
}

func computeMigratingConditionSingle(d *lveapi.LibvirtDomain, now metav1.Time) metav1.Condition {
	if d.Status.Migration != nil && d.Status.Migration.Role != "" {
		return metav1.Condition{
			Type:               v1alpha1.ConditionTypeLibvirtMigrating,
			Status:             metav1.ConditionTrue,
			Reason:             v1alpha1.ConditionReasonLibvirtMigratingOngoing,
			Message:            "migration in progress",
			LastTransitionTime: now,
		}
	}
	return metav1.Condition{
		Type:               v1alpha1.ConditionTypeLibvirtMigrating,
		Status:             metav1.ConditionFalse,
		Reason:             v1alpha1.ConditionReasonLibvirtMigratingIdle,
		Message:            "no active migration job",
		LastTransitionTime: now,
	}
}

func computeMigratingConditionMulti(domains []lveapi.LibvirtDomain, now metav1.Time) metav1.Condition {
	for i := range domains {
		if domains[i].Status.Migration != nil && domains[i].Status.Migration.Role != "" {
			msg := "migration in progress across multiple hosts: role=" + domains[i].Status.Migration.Role
			if domains[i].Status.Migration.JobType != "" {
				msg += " job=" + domains[i].Status.Migration.JobType
			}
			return metav1.Condition{
				Type:               v1alpha1.ConditionTypeLibvirtMigrating,
				Status:             metav1.ConditionTrue,
				Reason:             v1alpha1.ConditionReasonLibvirtMigratingOngoing,
				Message:            msg,
				LastTransitionTime: now,
			}
		}
	}
	return metav1.Condition{
		Type:               v1alpha1.ConditionTypeLibvirtMigrating,
		Status:             metav1.ConditionUnknown,
		Reason:             v1alpha1.ConditionReasonLibvirtMigratingMultiHostNoJob,
		Message:            "VM observed on multiple hosts but no active migration job detected",
		LastTransitionTime: now,
	}
}

func anyHasMigrationRole(domains []lveapi.LibvirtDomain) bool {
	for i := range domains {
		if domains[i].Status.Migration != nil && domains[i].Status.Migration.Role != "" {
			return true
		}
	}
	return false
}

// stateToReason converts a libvirt state string to a PascalCase condition reason.
func stateToReason(state string) string {
	switch state {
	case "blocked":
		return v1alpha1.ConditionReasonLibvirtRunningBlocked
	case "shutoff":
		return v1alpha1.ConditionReasonLibvirtRunningShutoff
	case "crashed":
		return v1alpha1.ConditionReasonLibvirtRunningCrashed
	case "paused":
		return v1alpha1.ConditionReasonLibvirtRunningPaused
	case "gone":
		return v1alpha1.ConditionReasonLibvirtRunningGone
	default:
		// Covers: shutdown, pmsuspended, nostate, unknown, hanging, invalid
		return v1alpha1.ConditionReasonLibvirtRunningUnknown
	}
}

// conditionsUnchanged reports whether the libvirt-owned conditions on vm are
// identical to those on base. It compares status, reason, and message, ignoring
// LastTransitionTime (which SetStatusCondition only bumps on a real change).
func conditionsUnchanged(base, vm *v1alpha1.VirtualMachine) bool {
	for _, t := range []string{
		v1alpha1.ConditionTypeLibvirtSynced,
		v1alpha1.ConditionTypeLibvirtRunning,
		v1alpha1.ConditionTypeLibvirtMigrating,
	} {
		old := meta.FindStatusCondition(base.Status.Conditions, t)
		new := meta.FindStatusCondition(vm.Status.Conditions, t)
		if (old == nil) != (new == nil) {
			return false
		}
		if old != nil && new != nil {
			if old.Status != new.Status || old.Reason != new.Reason || old.Message != new.Message {
				return false
			}
		}
	}
	return true
}

// observedHostsUnchanged reports whether the ObservedHosts map on vm is
// semantically equal to that on base.
func observedHostsUnchanged(base, vm *v1alpha1.VirtualMachine) bool {
	var oldHosts, newHosts map[string]v1alpha1.LibvirtHostInfo
	if base.Status.Libvirt != nil {
		oldHosts = base.Status.Libvirt.ObservedHosts
	}
	if vm.Status.Libvirt != nil {
		newHosts = vm.Status.Libvirt.ObservedHosts
	}
	return equality.Semantic.DeepEqual(oldHosts, newHosts)
}

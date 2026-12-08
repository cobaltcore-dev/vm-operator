// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package nova

import (
	"strings"

	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/migrations"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1alpha1 "github.com/cobaltcore-dev/vm-operator/api/v1alpha1"
)

// Nova migration_type values (os-migrations) for the migration kinds this
// operator manages. Resizes are deliberately not managed, but block migrations.
const (
	novaMigrationTypeLive     = "live-migration"
	novaMigrationTypeCold     = "migration"
	novaMigrationTypeEvacuate = "evacuation"
	novaMigrationTypeResize   = "resize"
)

// migrationPhase is the operator's interpretation of a Nova migration status.
type migrationPhase int

const (
	// migrationPhaseInProgress means Nova is still working on the migration.
	migrationPhaseInProgress migrationPhase = iota
	// migrationPhaseNeedsConfirm means a cold migration finished and waits for
	// the resize to be confirmed.
	migrationPhaseNeedsConfirm
	// migrationPhaseSucceeded means the migration completed successfully.
	migrationPhaseSucceeded
	// migrationPhaseFailed means Nova reports the migration as failed.
	migrationPhaseFailed
	// migrationPhaseCancelled means the migration was cancelled or reverted.
	migrationPhaseCancelled
)

// novaMigrationType maps a migration kind onto the Nova migration_type.
func novaMigrationType(t v1alpha1.MigrationType) string {
	switch t {
	case v1alpha1.MigrationTypeLive:
		return novaMigrationTypeLive
	case v1alpha1.MigrationTypeCold:
		return novaMigrationTypeCold
	case v1alpha1.MigrationTypeEvacuate:
		return novaMigrationTypeEvacuate
	default:
		return ""
	}
}

// migrationTypeFromNova maps a Nova migration_type onto a migration kind. ok is
// false for types this operator does not manage (e.g. resize).
func migrationTypeFromNova(novaType string) (t v1alpha1.MigrationType, ok bool) {
	switch strings.ToLower(novaType) {
	case novaMigrationTypeLive:
		return v1alpha1.MigrationTypeLive, true
	case novaMigrationTypeCold:
		return v1alpha1.MigrationTypeCold, true
	case novaMigrationTypeEvacuate:
		return v1alpha1.MigrationTypeEvacuate, true
	default:
		return "", false
	}
}

// novaMigrationInFlight reports whether a Nova migration status means the
// migration still occupies the server (including a cold migration waiting for
// its resize to be confirmed).
func novaMigrationInFlight(t v1alpha1.MigrationType, status string) bool {
	switch classifyNovaMigration(t, status) {
	case migrationPhaseInProgress, migrationPhaseNeedsConfirm:
		return true
	default:
		return false
	}
}

// novaCompletionTime returns when Nova last changed a terminal migration
// record, falling back to now for a missing or future timestamp.
func novaCompletionTime(m *migrations.Migration, now metav1.Time) metav1.Time {
	if m.UpdatedAt.IsZero() || m.UpdatedAt.After(now.Time) {
		return now
	}
	return metav1.NewTime(m.UpdatedAt)
}

// classifyNovaMigration interprets a Nova migration status for a migration
// kind. Unknown statuses are treated as in progress so the timeout eventually
// resolves them.
func classifyNovaMigration(t v1alpha1.MigrationType, status string) migrationPhase {
	status = strings.ToLower(status)
	switch status {
	case "error", "failed":
		return migrationPhaseFailed
	case "cancelled", "reverted":
		return migrationPhaseCancelled
	}
	switch t {
	case v1alpha1.MigrationTypeLive:
		if status == "completed" {
			return migrationPhaseSucceeded
		}
	case v1alpha1.MigrationTypeCold:
		switch status {
		case "confirmed":
			return migrationPhaseSucceeded
		case "finished":
			return migrationPhaseNeedsConfirm
		}
	case v1alpha1.MigrationTypeEvacuate:
		if status == "done" || status == "completed" {
			return migrationPhaseSucceeded
		}
	}
	return migrationPhaseInProgress
}

// novaMigrationStatus converts a Nova migration record into its status form.
func novaMigrationStatus(m *migrations.Migration, syncTime metav1.Time) *v1alpha1.NovaMigrationStatus {
	return &v1alpha1.NovaMigrationStatus{
		ID:            m.ID,
		UUID:          m.UUID,
		Status:        m.Status,
		MigrationType: m.MigrationType,
		SourceCompute: m.SourceCompute,
		SourceNode:    m.SourceNode,
		DestCompute:   m.DestCompute,
		DestNode:      m.DestNode,
		LastSyncTime:  &syncTime,
	}
}

// adoptedMigration builds the VirtualMachineMigration resource the sync loop
// creates for a Nova migration started outside this API. Its name is the Nova
// migration uuid; the reconciler fills in the status on its first pass.
func adoptedMigration(m *migrations.Migration, t v1alpha1.MigrationType, vm *v1alpha1.VirtualMachine) *v1alpha1.VirtualMachineMigration {
	labels := map[string]string{
		v1alpha1.LabelVirtualMachine: m.InstanceID,
		v1alpha1.LabelOrigin:         v1alpha1.MigrationOriginNova,
	}
	if vm.Spec.Region != "" {
		labels[v1alpha1.LabelRegion] = vm.Spec.Region
	}
	if vm.Spec.AZ != "" {
		labels[v1alpha1.LabelAZ] = vm.Spec.AZ
	}
	return &v1alpha1.VirtualMachineMigration{
		ObjectMeta: metav1.ObjectMeta{Name: m.UUID, Labels: labels},
		Spec: v1alpha1.VMMSpec{
			VirtualMachineName: m.InstanceID,
			Type:               t,
		},
	}
}

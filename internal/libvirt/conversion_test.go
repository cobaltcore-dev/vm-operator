// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"testing"

	lveapi "github.com/cobaltcore-dev/libvirt-kubernetes-exporter/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1alpha1 "github.com/cobaltcore-dev/vm-operator/api/v1alpha1"
)

func domain(host, state, migRole, migJob string) lveapi.LibvirtDomain {
	d := lveapi.LibvirtDomain{
		Status: lveapi.LibvirtDomainStatus{
			Host:      host,
			State:     state,
			StateCode: 1,
		},
	}
	if migRole != "" {
		d.Status.Migration = &lveapi.MigrationStatus{
			Role:    migRole,
			JobType: migJob,
		}
	}
	return d
}

func TestBuildObservedHosts(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		got := BuildObservedHosts(nil)
		if got != nil {
			t.Errorf("expected nil, got %v", got)
		}
	})

	t.Run("single domain no migration", func(t *testing.T) {
		got := BuildObservedHosts([]lveapi.LibvirtDomain{domain("host1", "running", "", "")})
		if len(got) != 1 {
			t.Fatalf("expected 1 host, got %d", len(got))
		}
		h := got["host1"]
		if h.State != "running" {
			t.Errorf("expected state=running, got %s", h.State)
		}
		if h.MigrationRole != "" {
			t.Errorf("expected no migration role, got %s", h.MigrationRole)
		}
	})

	t.Run("single domain with migration", func(t *testing.T) {
		got := BuildObservedHosts([]lveapi.LibvirtDomain{domain("host1", "running", "source", "DomainJobBounded")})
		h := got["host1"]
		if h.MigrationRole != "source" {
			t.Errorf("expected role=source, got %s", h.MigrationRole)
		}
		if h.MigrationJob != "DomainJobBounded" {
			t.Errorf("expected job=DomainJobBounded, got %s", h.MigrationJob)
		}
	})

	t.Run("two domains different hosts", func(t *testing.T) {
		got := BuildObservedHosts([]lveapi.LibvirtDomain{
			domain("host1", "running", "source", ""),
			domain("host2", "running", "destination", ""),
		})
		if len(got) != 2 {
			t.Fatalf("expected 2 hosts, got %d", len(got))
		}
	})
}

func TestComputeConditions(t *testing.T) {
	cases := []struct {
		name             string
		domains          []lveapi.LibvirtDomain
		wantRunning      metav1.ConditionStatus
		wantRunningRsn   string
		wantMigrating    metav1.ConditionStatus
		wantMigratingRsn string
	}{
		{
			name:             "no domains",
			domains:          nil,
			wantRunning:      metav1.ConditionFalse,
			wantRunningRsn:   v1alpha1.ConditionReasonLibvirtRunningNotFound,
			wantMigrating:    metav1.ConditionFalse,
			wantMigratingRsn: v1alpha1.ConditionReasonLibvirtMigratingNotFound,
		},
		{
			name:             "one domain running",
			domains:          []lveapi.LibvirtDomain{domain("h1", "running", "", "")},
			wantRunning:      metav1.ConditionTrue,
			wantRunningRsn:   v1alpha1.ConditionReasonLibvirtRunningRunning,
			wantMigrating:    metav1.ConditionFalse,
			wantMigratingRsn: v1alpha1.ConditionReasonLibvirtMigratingIdle,
		},
		{
			name:             "one domain blocked",
			domains:          []lveapi.LibvirtDomain{domain("h1", "blocked", "", "")},
			wantRunning:      metav1.ConditionFalse,
			wantRunningRsn:   v1alpha1.ConditionReasonLibvirtRunningBlocked,
			wantMigrating:    metav1.ConditionFalse,
			wantMigratingRsn: v1alpha1.ConditionReasonLibvirtMigratingIdle,
		},
		{
			name:             "one domain shutoff",
			domains:          []lveapi.LibvirtDomain{domain("h1", "shutoff", "", "")},
			wantRunning:      metav1.ConditionFalse,
			wantRunningRsn:   v1alpha1.ConditionReasonLibvirtRunningShutoff,
			wantMigrating:    metav1.ConditionFalse,
			wantMigratingRsn: v1alpha1.ConditionReasonLibvirtMigratingIdle,
		},
		{
			name:             "one domain crashed",
			domains:          []lveapi.LibvirtDomain{domain("h1", "crashed", "", "")},
			wantRunning:      metav1.ConditionFalse,
			wantRunningRsn:   v1alpha1.ConditionReasonLibvirtRunningCrashed,
			wantMigrating:    metav1.ConditionFalse,
			wantMigratingRsn: v1alpha1.ConditionReasonLibvirtMigratingIdle,
		},
		{
			name:             "one domain gone (retention window, not active)",
			domains:          []lveapi.LibvirtDomain{domain("h1", "gone", "", "")},
			wantRunning:      metav1.ConditionFalse,
			wantRunningRsn:   v1alpha1.ConditionReasonLibvirtRunningNotFound,
			wantMigrating:    metav1.ConditionFalse,
			wantMigratingRsn: v1alpha1.ConditionReasonLibvirtMigratingNotFound,
		},
		{
			name: "one running one gone (migration finished, gone in retention)",
			domains: []lveapi.LibvirtDomain{
				domain("h1", "running", "", ""),
				domain("h2", "gone", "", ""),
			},
			wantRunning:      metav1.ConditionTrue,
			wantRunningRsn:   v1alpha1.ConditionReasonLibvirtRunningRunning,
			wantMigrating:    metav1.ConditionFalse,
			wantMigratingRsn: v1alpha1.ConditionReasonLibvirtMigratingIdle,
		},
		{
			name: "one running one shutoff (source shutting down, not multihost)",
			domains: []lveapi.LibvirtDomain{
				domain("h1", "running", "", ""),
				domain("h2", "shutoff", "", ""),
			},
			wantRunning:      metav1.ConditionTrue,
			wantRunningRsn:   v1alpha1.ConditionReasonLibvirtRunningRunning,
			wantMigrating:    metav1.ConditionFalse,
			wantMigratingRsn: v1alpha1.ConditionReasonLibvirtMigratingIdle,
		},
		{
			name: "one running one shutoff with stale migration roles (migration just completed)",
			domains: []lveapi.LibvirtDomain{
				domain("h1", "shutoff", "source", "DomainJobUnbounded"),
				domain("h2", "running", "destination", ""),
			},
			wantRunning:      metav1.ConditionTrue,
			wantRunningRsn:   v1alpha1.ConditionReasonLibvirtRunningRunning,
			wantMigrating:    metav1.ConditionTrue,
			wantMigratingRsn: v1alpha1.ConditionReasonLibvirtMigratingOngoing,
		},
		{
			name: "one running two shutoff with stale migration roles (sequential migrations)",
			domains: []lveapi.LibvirtDomain{
				domain("h1", "shutoff", "source", "DomainJobUnbounded"),
				domain("h2", "shutoff", "source", "DomainJobUnbounded"),
				domain("h3", "running", "destination", ""),
			},
			wantRunning:      metav1.ConditionTrue,
			wantRunningRsn:   v1alpha1.ConditionReasonLibvirtRunningRunning,
			wantMigrating:    metav1.ConditionTrue,
			wantMigratingRsn: v1alpha1.ConditionReasonLibvirtMigratingOngoing,
		},
		{
			name: "two shutoff with stale migration roles (both sides crashed post-migration)",
			domains: []lveapi.LibvirtDomain{
				domain("h1", "shutoff", "source", "DomainJobUnbounded"),
				domain("h2", "shutoff", "destination", ""),
			},
			wantRunning:      metav1.ConditionFalse,
			wantRunningRsn:   v1alpha1.ConditionReasonLibvirtRunningShutoff,
			wantMigrating:    metav1.ConditionTrue,
			wantMigratingRsn: v1alpha1.ConditionReasonLibvirtMigratingOngoing,
		},
		{
			name:             "one domain running with active migration",
			domains:          []lveapi.LibvirtDomain{domain("h1", "running", "source", "DomainJobBounded")},
			wantRunning:      metav1.ConditionTrue,
			wantRunningRsn:   v1alpha1.ConditionReasonLibvirtRunningRunning,
			wantMigrating:    metav1.ConditionTrue,
			wantMigratingRsn: v1alpha1.ConditionReasonLibvirtMigratingOngoing,
		},
		{
			name: "two domains with migration job",
			domains: []lveapi.LibvirtDomain{
				domain("h1", "running", "source", "DomainJobBounded"),
				domain("h2", "running", "destination", ""),
			},
			wantRunning:      metav1.ConditionUnknown,
			wantRunningRsn:   v1alpha1.ConditionReasonLibvirtRunningMultiHost,
			wantMigrating:    metav1.ConditionTrue,
			wantMigratingRsn: v1alpha1.ConditionReasonLibvirtMigratingOngoing,
		},
		{
			name: "two domains no migration job (stuck)",
			domains: []lveapi.LibvirtDomain{
				domain("h1", "running", "", ""),
				domain("h2", "running", "", ""),
			},
			wantRunning:      metav1.ConditionUnknown,
			wantRunningRsn:   v1alpha1.ConditionReasonLibvirtRunningMultiHost,
			wantMigrating:    metav1.ConditionUnknown,
			wantMigratingRsn: v1alpha1.ConditionReasonLibvirtMigratingMultiHostNoJob,
		},
		{
			name: "three domains (always anomalous)",
			domains: []lveapi.LibvirtDomain{
				domain("h1", "running", "", ""),
				domain("h2", "running", "", ""),
				domain("h3", "running", "", ""),
			},
			wantRunning:      metav1.ConditionUnknown,
			wantRunningRsn:   v1alpha1.ConditionReasonLibvirtRunningMultiHost,
			wantMigrating:    metav1.ConditionUnknown,
			wantMigratingRsn: v1alpha1.ConditionReasonLibvirtMigratingMultiHostExcess,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			running, migrating := ComputeConditions(tc.domains)

			if running.Status != tc.wantRunning {
				t.Errorf("LibvirtRunning status: want %s, got %s", tc.wantRunning, running.Status)
			}
			if running.Reason != tc.wantRunningRsn {
				t.Errorf("LibvirtRunning reason: want %s, got %s", tc.wantRunningRsn, running.Reason)
			}
			if migrating.Status != tc.wantMigrating {
				t.Errorf("LibvirtMigrating status: want %s, got %s", tc.wantMigrating, migrating.Status)
			}
			if migrating.Reason != tc.wantMigratingRsn {
				t.Errorf("LibvirtMigrating reason: want %s, got %s", tc.wantMigratingRsn, migrating.Reason)
			}
		})
	}
}

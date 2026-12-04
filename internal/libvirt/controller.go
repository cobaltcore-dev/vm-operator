// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"context"
	"errors"
	"fmt"
	"time"

	lveapi "github.com/cobaltcore-dev/libvirt-kubernetes-exporter/api/v1alpha1"
	"github.com/cobaltcore-dev/libvirt-kubernetes-exporter/pkg/crdmeta"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/cobaltcore-dev/vm-operator/api/v1alpha1"
)

// Controller watches LibvirtDomain CRDs and reflects libvirt state onto the
// matching VirtualMachine resource.
//
// Each reconcile request carries the Nova UUID (the VirtualMachine name).
// The controller lists all LibvirtDomain objects across clusters that share
// that UUID label, then computes conditions and ObservedHosts and patches them
// onto the VirtualMachine.
//
// This controller never modifies Spec, Status.Nova, or any conditions owned by
// other controllers (NovaSynced, Scheduled).
type Controller struct {
	client.Client
	Scheme  *runtime.Scheme
	Metrics *Metrics
}

// Reconcile brings the VirtualMachine's libvirt status in line with the
// LibvirtDomain CRDs for the given VM UUID. The request name is the Nova UUID,
// extracted from the LibvirtDomain's $host-$uuid name by the watch mapper.
func (c *Controller) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	start := time.Now()

	uuid := req.Name

	// Load the VirtualMachine first so we can record sync failures on it.
	var vm v1alpha1.VirtualMachine
	if err := c.Get(ctx, req.NamespacedName, &vm); err != nil {
		if apierrors.IsNotFound(err) {
			log.V(1).Info("VirtualMachine not found, skipping", "uuid", uuid)
			c.Metrics.observeReconcile(outcomeNoop, start)
			return ctrl.Result{}, nil
		}
		c.Metrics.observeReconcile(outcomeError, start)
		return ctrl.Result{}, fmt.Errorf("getting VirtualMachine %s: %w", uuid, err)
	}

	// List all LibvirtDomain CRDs that carry this VM's UUID label.
	var domainList lveapi.LibvirtDomainList
	if err := c.List(ctx, &domainList, &client.ListOptions{
		LabelSelector: labels.SelectorFromSet(labels.Set{
			crdmeta.LabelUUID(): uuid,
		}),
	}); err != nil {
		// Record the failure on the VM so operators can see libvirt data is stale.
		base := vm.DeepCopy()
		meta.SetStatusCondition(&vm.Status.Conditions, metav1.Condition{
			Type:               v1alpha1.ConditionTypeLibvirtSynced,
			Status:             metav1.ConditionFalse,
			Reason:             v1alpha1.ConditionReasonLibvirtSyncedError,
			Message:            err.Error(),
			ObservedGeneration: vm.Generation,
			LastTransitionTime: metav1.Now(),
		})
		if perr := c.Status().Patch(ctx, &vm, client.MergeFrom(base)); perr != nil {
			log.Error(perr, "could not record libvirt sync failure on resource", "uuid", uuid)
		}
		c.Metrics.observeReconcile(outcomeError, start)
		return ctrl.Result{}, fmt.Errorf("listing LibvirtDomains for uuid %s: %w", uuid, err)
	}

	log.V(1).Info("reconciling libvirt domains", "uuid", uuid, "domains", len(domainList.Items))

	base := vm.DeepCopy()

	// Compute the new ObservedHosts map and conditions.
	observedHosts := BuildObservedHosts(domainList.Items)
	running, migrating := ComputeConditions(domainList.Items)
	running.ObservedGeneration = vm.Generation
	migrating.ObservedGeneration = vm.Generation

	// Apply to the VM object.
	if vm.Status.Libvirt == nil {
		vm.Status.Libvirt = &v1alpha1.LibvirtStatus{}
	}
	vm.Status.Libvirt.ObservedHosts = observedHosts

	meta.SetStatusCondition(&vm.Status.Conditions, running)
	meta.SetStatusCondition(&vm.Status.Conditions, migrating)
	meta.SetStatusCondition(&vm.Status.Conditions, metav1.Condition{
		Type:               v1alpha1.ConditionTypeLibvirtSynced,
		Status:             metav1.ConditionTrue,
		Reason:             v1alpha1.ConditionReasonLibvirtSyncedUpToDate,
		Message:            "libvirt domain state reflected successfully",
		ObservedGeneration: vm.Generation,
		LastTransitionTime: metav1.Now(),
	})

	// Skip the status write if nothing changed (conditions are compared
	// semantically by SetStatusCondition, which only bumps LastTransitionTime
	// on a real change, so we detect noop by comparing against base).
	if conditionsUnchanged(base, &vm) && observedHostsUnchanged(base, &vm) {
		c.Metrics.observeReconcile(outcomeNoop, start)
		return ctrl.Result{}, nil
	}

	if err := c.Status().Patch(ctx, &vm, client.MergeFrom(base)); err != nil {
		c.Metrics.observeReconcile(outcomeError, start)
		return ctrl.Result{}, fmt.Errorf("patching VirtualMachine %s libvirt status: %w", uuid, err)
	}

	log.V(1).Info("synced VirtualMachine libvirt status", "uuid", uuid, "domains", len(domainList.Items))
	c.Metrics.observeReconcile(outcomeSynced, start)
	return ctrl.Result{}, nil
}

// SetupWithManager wires the controller into the manager.
// It watches LibvirtDomain objects and maps each one to a VirtualMachine
// reconcile request by extracting the UUID from the domain's name.
func (c *Controller) SetupWithManager(mgr manager.Manager) error {
	if mgr == nil {
		return errors.New("nil manager")
	}

	return ctrl.NewControllerManagedBy(mgr).
		Named("libvirt").
		Watches(
			&lveapi.LibvirtDomain{},
			handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
				uuid := crdmeta.UUIDFromName(obj.GetName())
				if uuid == "" {
					return nil
				}
				return []reconcile.Request{{
					NamespacedName: client.ObjectKey{Name: uuid},
				}}
			}),
		).
		Complete(c)
}

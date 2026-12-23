<!--
# Copyright SAP SE
# SPDX-License-Identifier: Apache-2.0
-->

# Shutoff virtual machines

A shutoff VM is powered off, not deleted. It still occupies its assigned host
for scheduling and must retain the same requested capacity as a running VM.
Host draining must account for it and move it when necessary.

## VM Operator behavior

- The Nova controller polls all projects without a power-state filter, once
  at startup and then every `--nova-sync-interval` (five minutes by default).
  A managed QEMU or Cloud Hypervisor server in `SHUTOFF` is enqueued and adopted
  even if it was already shut off before the operator started. Adoption requires
  a resolvable managed flavor and an availability zone, just as for other states.
- The resource name is the Nova UUID. Region/AZ and their labels are populated
  on adoption, allowing the multicluster client to route it to the AZ's cluster.
  `status.nova.status=SHUTOFF` and `status.nova.host` retain Nova's observation.
  A later power-state or Nova host change is synced onto the same resource.
- `spec.resources.cpu` is the flavor's vCPU count; `spec.resources.memory` is
  its RAM converted from MiB to bytes. These represent requested capacity, not
  current utilization, and are not zeroed on shutdown. Nova sync preserves
  `spec.cortex`, including scheduling intent and Placement consumers.
- `NovaSynced=True` with reason `OK` confirms a successful Nova observation.
  It does **not** mean `Running=True`. The Nova controller currently does not
  derive `Running` or write `status.host`/`status.libvirt`. In particular, a
  shutoff VM may have no runtime host observation while Nova still assigns it
  to a compute host. Use `status.nova.host` for that Nova assignment.
- Garbage collection does not prune a VM merely because it is shut off or
  `Running=False`, regardless of its age. A stale deferred deletion mark is
  cancelled when Nova reports `SHUTOFF`. Pruning still applies if Nova reports
  `DELETED`, or a successful lookup confirms `ServerGone`, under the configured
  deletion/orphan TTLs. A failed fetch is not evidence of deletion.
- To drain a healthy host, request a `VirtualMachineMigration` of type `Cold`
  for a shutoff VM, not `Live`. The migration controller submits the cold
  migration and confirms the resize. It does not automatically choose the type
  for Cortex or other callers. Nova decides whether the requested operation is
  valid; `Evacuate` is intended for a down source host, not an ordinary drain.

## Regression validation

Run:

```bash
go test ./internal/nova -run 'Shutoff' -count=1
```

The tests in [`internal/nova/shutoff_test.go`](../internal/nova/shutoff_test.go)
cover:

| Test | Validates |
| --- | --- |
| `TestController_ShutoffAdoption` | HTTP Nova listing → poll enqueue → reconcile → persisted VM, for QEMU/CH and both flavor formats; host, topology, resources, sync condition and fleet gauges remain visible. |
| `TestController_ShutoffPowerTransitions` | `ACTIVE` ↔ `SHUTOFF` and a host change while shut off preserve resources, Cortex allocations/intent and runtime observations; unchanged reconciliation does not write again. |
| `TestGarbageCollector_ShutoffRetention` | An old shutoff VM survives, including with `Running=False`; future or expired deletion marks are cleared. |
| `TestMigrationController_ShutoffColdMigration` | Cold migration admission, resize confirmation and completion; the subsequent Nova sync retains `SHUTOFF`, the destination host and full resource requirements. |

These tests use an HTTP Nova fixture or a stub and a Kubernetes fake client.
They do not prove real-cloud migration behavior or deployed Cortex integration.

For a development-cloud check, select an existing shutoff VM and compare after
the next successful sync, using the Kubernetes cluster serving its AZ:

```bash
VM_ID=00000000-0000-0000-0000-000000000001
openstack server show "$VM_ID" -c status -c OS-EXT-SRV-ATTR:host -c flavor -f yaml
kubectl get vm "$VM_ID" -o wide
kubectl get vm "$VM_ID" -o yaml
```

Confirm `NovaState=SHUTOFF`, a matching `NovaHost`, `NovaSynced=True/OK`, and the
full flavor-sized CPU/memory. An empty `ActualHost` is not evidence of deletion.

## Cortex integration: verified boundaries and remaining work

The Cortex source review below refers to commit
[`9df132e`](https://github.com/cobaltcore-dev/cortex/tree/9df132ec4be736de9640b410a23275e50ab09c7f),
not a verification of any deployed Cortex version. VM Operator uses Cortex's
multicluster package; that dependency does not run Cortex's scheduling controllers.

- [Nova inventory and `DBVMSource`](https://github.com/cobaltcore-dev/cortex/blob/9df132ec4be736de9640b410a23275e50ab09c7f/internal/scheduling/reservations/vm_source.go)
  retain `SHUTOFF` status and flavor-sized resources without an `ACTIVE`-only
  filter. However, the host-specific VM lists also require hypervisor instances
  marked `Active`; a shutoff VM not meeting that requirement is excluded.
- The [failover-host drain controller](https://github.com/cobaltcore-dev/cortex/blob/9df132ec4be736de9640b410a23275e50ab09c7f/internal/scheduling/reservations/failoverhost/drain_controller.go)
  uses `status.nova.host` for occupancy and excludes `DELETED`/prune-marked VMs,
  not `SHUTOFF`. A shutoff VM therefore prevents the host being declared empty.
- [Capacity reporting](https://github.com/cobaltcore-dev/cortex/blob/9df132ec4be736de9640b410a23275e50ab09c7f/pkg/capacity/report.go)
  takes used capacity from `Hypervisor.status.allocation`, not VM CRD resource
  sums. Exposing a shutoff VM alone does not establish that its resources are
  included in that aggregate; this needs an integration check without double
  counting resources already present there.
- The [legacy descheduling executor](https://github.com/cobaltcore-dev/cortex/blob/9df132ec4be736de9640b410a23275e50ab09c7f/internal/scheduling/nova/deschedulings_executor.go)
  rejects non-`ACTIVE` VMs as `VMNotActive`, including `SHUTOFF`; its existing
  `TestExecutor_Reconcile/vm_not_active` test confirms this rejection. The newer
  [rescheduler](https://github.com/cobaltcore-dev/cortex/blob/9df132ec4be736de9640b410a23275e50ab09c7f/internal/scheduling/rescheduler/scheduler.go)
  still has stub placement/execution. Neither proves an actual shutoff VM drain.

Acceptance status:

- [x] Nova sync loop validated with shutoff adoption and transition regression tests.
- [x] VM Operator behavior and Cortex integration boundaries documented.
- [ ] Cortex handles shutoff VMs end to end: verify unchanged accounted capacity
  after shutdown, host-specific inventory inclusion, and a real cold migration
  during a drain that leaves the VM shut off on its destination. Cortex-side
  active-only filtering/execution gaps must be addressed before closing this item.

<!--
# SPDX-FileCopyrightText: Copyright 2024 SAP SE or an SAP affiliate company and cobaltcore-dev contributors
#
# SPDX-License-Identifier: Apache-2.0
-->

# VM Operator

## About this project

The VM Operator is a project designed to manage virtual machines efficiently within a cloud-native environment. It provides automation for the lifecycle management and scheduling of VMs, ensuring seamless integration with the CobaltCore stack.

## Requirements and Setup

The VM Operator ships a `VirtualMachine` CRD and a controller-manager. Install
everything (CRD, manager, RBAC, and the metrics Service/ServiceMonitor) with
Helm:

```bash
helm install vm-operator ./dist --set owner-info.support-group=<your-group>
```

The chart is gated by a few top-level values so you can install only what you
need: `manager.enabled`, `rbac.enabled`, `monitoring.enabled`, and `crd.enable`.
Note that `monitoring.enabled=true` requires the Prometheus Operator's
`monitoring.coreos.com/v1` CRDs to be present in the cluster.

### Multicluster client

The manager reconciles `VirtualMachine` resources through cortex's
[multicluster client](https://github.com/cobaltcore-dev/cortex/tree/main/pkg/multicluster),
so a single manager can serve VMs from its home cluster and, optionally, from
remote apiservers. Writes are routed to the cluster whose
`labels.availabilityZone` matches the VM's `spec.az`.

The client is configured entirely from Helm values under `multicluster.config`.
That whole block — including any remote `caCert` — is rendered into a Kubernetes
Secret and mounted into the manager pod at `/etc/vm-operator/multicluster.json`;
the manager loads it at startup. By default only the home cluster is used:

```yaml
multicluster:
  enabled: true
  config:
    apiservers:
      home:
        gvks:
          # Both VirtualMachine and VirtualMachineList are maintained
          # inside the vm-operator's home cluster (where it's deployed)
          - cobaltcore.cloud/v1alpha1/VirtualMachine
          - cobaltcore.cloud/v1alpha1/VirtualMachineList
          - cobaltcore.cloud/v1alpha1/VirtualMachineMigration
          - cobaltcore.cloud/v1alpha1/VirtualMachineMigrationList
      remotes: []   # see values.yaml for the remote apiserver schema
          # The remotes config can be used in case you wish these
          # resources to be maintained in other cluster(s).
```

Each remote apiserver must accept the manager ServiceAccount's tokens
(Kubernetes structured auth); no extra RBAC is needed for home-cluster VMs.
Set `multicluster.enabled=false` to drop the Secret, mount, and flag entirely.

## Shutoff virtual machines

Nova servers in `SHUTOFF` are exposed as `VirtualMachine` resources just like
running servers, provided they have a managed QEMU/Cloud Hypervisor flavor and
an availability zone. The Nova sync controller records `status.nova.status`
and `status.nova.host`, and keeps their full flavor-sized CPU and memory
requirements. Powering a VM off does not delete its resource or clear Cortex's
scheduling intent and Placement consumers.

`NovaSynced=True/OK` means the Nova observation was synced, not that the VM is
running. The Nova controller does not populate the `Running` condition or
`status.host` (the separately observed runtime host). Consumers must not use
their absence to discard shutoff VMs from capacity accounting or host drains.
Use a `Cold` migration to move a shutoff VM off a healthy host.

See [shutoff VM behavior and validation](docs/shutoff-vms.md) for regression
coverage and the remaining Cortex capacity/drain integration checks.

## Virtual machine migrations

A `VirtualMachineMigration` (short name `vmm`) asks the operator to migrate a
`VirtualMachine` through Nova and tracks the migration until it ends:

```yaml
apiVersion: cobaltcore.cloud/v1alpha1
kind: VirtualMachineMigration
metadata:
  name: my-migration
spec:
  virtualMachineName: 00000000-0000-0000-0000-000000000001 # the Nova uuid
  type: Live             # Live, Cold or Evacuate
  targetHost:            # optional; the Nova scheduler picks a host if unset
    name: node002-bb001
```

The spec is immutable. Progress is reported only through status conditions:
`Initiated`, `Migrating`, `NovaSynced` and the terminal `Succeeded`, `Failed`
or `Skipped`. Only one migration per VM runs at a time. A migration requested
while another one is ongoing is not sent to Nova but marked `Skipped=True`:
another migration resource of the VM is older or already running, or Nova
reports a migration or other task for the server, even if no resource tracks
it yet. Before Nova is called, `Initiated=Unknown` is persisted, so a
restarted operator looks the migration up in Nova instead of requesting it
twice. Cold migrations are confirmed automatically. A migration that does not
end within `--vmm-timeout` is marked failed (Nova is not told to abort it),
and deleting a migration does not cancel it in Nova.

Migrations started outside the operator (e.g. by an administrator) are
adopted: the operator creates a resource named after the Nova migration uuid
and labelled `cobaltcore.cloud/origin=nova`. This covers migrations that are
still running and those that finished within their retention, so short
migrations between two syncs are visible too. Succeeded and skipped migrations
are pruned after `--vmm-succeeded-ttl`, failed ones after `--vmm-failed-ttl`,
measured from when Nova finished them. All knobs are exposed under
`migrations` in the Helm values.

The `Migrating` condition of a `VirtualMachine` (also shown as a column by
`kubectl get vm`) is derived from its migrations, without asking Nova again:
`LiveInProgress`, `ColdInProgress` or `EvacuateInProgress` while one runs,
otherwise `Completed` or `NovaError` for the most recent finished one (kept
after it is pruned), or `NotMigrating`. Skipped migrations are ignored, so the
ongoing migration stays authoritative even if it so far only exists in Nova;
once it is adopted, it reaches the VM. The VM controller re-fetches the server
from Nova whenever a migration changes state, and the migration controller
re-evaluates a VM's migrations (and adopts new Nova migrations right away)
whenever the VM's Nova state or Cortex scheduling intent changes.

The migration controllers run when OpenStack
is enabled and the multicluster config serves the `VirtualMachineMigration`
kinds; migrations are routed by the `cobaltcore.cloud/az` label the operator
copies from the VM.

## Local development with Tilt

[Tilt](https://tilt.dev) gives you a fast build/deploy/reconcile loop against a
local cluster. The [`Tiltfile`](Tiltfile) builds the operator image from the
[`Dockerfile`](Dockerfile), deploys the Helm chart with that freshly built
image wired in, applies [`samples/vm.yaml`](samples/vm.yaml) so the operator has
a `VirtualMachine` to reconcile, and brings up a local monitoring stack so the
chart's metrics, `ServiceMonitor`, and alerts are actually scraped and
evaluated.

The monitoring stack consists of:

- The **Prometheus operator** and its `monitoring.coreos.com` CRDs, plus a
  **Prometheus** and **Alertmanager** instance, from the vendored dev chart in
  [`dev/helm/prometheus-operator`](dev/helm/prometheus-operator) (which depends
  on `kube-prometheus-stack` with all its extra components disabled). Because
  this installs the CRDs, the vm-operator chart's `monitoring` and `alerts`
  templates are enabled locally.
- **Perses** for dashboards, deployed from its upstream Helm repo with the
  dashboards under [`dashboards/`](dashboards) provisioned via a labelled
  ConfigMap.

Prerequisites:

- [Tilt](https://docs.tilt.dev/install.html), [Helm](https://helm.sh), and a
  local Docker daemon.
- A **throwaway/dev** Kubernetes cluster (e.g. [kind](https://kind.sigs.k8s.io)
  or Docker Desktop). Tilt deploys to whatever your **current `kubectl`
  context** points at, so double-check it first:

  ```bash
  kubectl config current-context
  ```

Then start the loop from the repo root:

```bash
tilt up
```

Tilt opens a UI (default <http://localhost:10350>) where you can watch the image
build, the chart deploy, the sample `VirtualMachine` being applied, and the
monitoring stack come up. Edit the Go sources and Tilt rebuilds and redeploys
automatically. Handy port-forwards exposed by the Tiltfile:

- Prometheus: <http://localhost:9090> (and its alerts at
  <http://localhost:9090/alerts>)
- Perses: <http://localhost:8080>

Tear everything down with:

```bash
tilt down
```

## Support, Feedback, Contributing

This project is open to feature requests/suggestions, bug reports etc. via [GitHub issues](https://github.com/cobaltcore-dev/vm-operator/issues). Contribution and feedback are encouraged and always welcome. For more information about how to contribute, the project structure, as well as additional contribution information, see our [Contribution Guidelines](CONTRIBUTING.md).

## Security / Disclosure
If you find any bug that may be a security problem, please follow our instructions at [in our security policy](https://github.com/cobaltcore-dev/vm-operator/security/policy) on how to report it. Please do not create GitHub issues for security-related doubts or problems.

## Code of Conduct

We as members, contributors, and leaders pledge to make participation in our community a harassment-free experience for everyone. By participating in this project, you agree to abide by its [Code of Conduct](https://github.com/cobaltcore-dev/.github/blob/main/CODE_OF_CONDUCT.md) at all times.

## Licensing

Copyright (20xx-)20xx SAP SE or an SAP affiliate company and cobaltcore-dev contributors. Please see our [LICENSE](LICENSE) for copyright and license information. Detailed information including third-party components and their licensing/copyright information is available [via the REUSE tool](https://api.reuse.software/info/github.com/cobaltcore-dev/vm-operator).

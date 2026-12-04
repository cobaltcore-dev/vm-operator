# Samples

Local development manifests for testing the libvirt controller against a kind cluster.

## Prerequisites

- A local kind cluster (`kind create cluster`)
- Tilt running (`tilt up`) — the LibvirtDomain CRD is installed automatically

## Usage

Use `apply.sh` to apply a scenario. It always creates the VirtualMachine first, then
the LibvirtDomain objects with their status subresource patched.

```bash
# Single running domain
./samples/apply.sh

# Active live migration (source paused, destination running)
./samples/apply.sh migration

# Two domains with no migration job (stuck / MultiHostNoJob)
./samples/apply.sh multihost
```

## Expected conditions

| Scenario | LibvirtRunning | LibvirtMigrating | LibvirtSynced |
|---|---|---|---|
| single | `True/Running` | `False/Idle` | `True/UpToDate` |
| migration | `Unknown/MultiHost` | `True/Ongoing` | `True/UpToDate` |
| multihost | `Unknown/MultiHost` | `Unknown/MultiHostNoJob` | `True/UpToDate` |

## Verify

```bash
kubectl get vm 00000000-0000-0000-0000-000000000001 -o jsonpath='{.status.conditions}' | jq .
```

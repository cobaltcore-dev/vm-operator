#!/usr/bin/env bash
# Copyright SAP SE
# SPDX-License-Identifier: Apache-2.0
#
# Local development helper: apply sample VirtualMachine and LibvirtDomain
# objects to test the libvirt controller conditions.
#
# Usage:
#   ./samples/apply.sh           # single running domain
#   ./samples/apply.sh migration # active live migration (2 domains)
#   ./samples/apply.sh multihost # anomalous multihost (3 domains)

set -euo pipefail

SAMPLES="$(cd "$(dirname "$0")" && pwd)"

patch_status() {
    local name="$1"
    local file="$2"
    kubectl patch libvirtdomain "$name" \
        --type=merge --subresource=status \
        --patch-file="$file"
}

# Always apply the VirtualMachine first.
kubectl apply -f "$SAMPLES/vm.yaml"

case "${1:-single}" in
single)
    kubectl apply -f "$SAMPLES/libvirtdomain.yaml"
    patch_status "host001-00000000-0000-0000-0000-000000000001" \
        "$SAMPLES/libvirtdomain.yaml"
    echo "Applied: single running domain"
    ;;

migration)
    kubectl apply -f "$SAMPLES/libvirtdomain-migration-source.yaml"
    kubectl apply -f "$SAMPLES/libvirtdomain-migration-destination.yaml"
    patch_status "host001-00000000-0000-0000-0000-000000000001" \
        "$SAMPLES/libvirtdomain-migration-source.yaml"
    patch_status "host002-00000000-0000-0000-0000-000000000001" \
        "$SAMPLES/libvirtdomain-migration-destination.yaml"
    echo "Applied: active live migration (source + destination)"
    ;;

multihost)
    for i in 1 2; do
        kubectl apply -f "$SAMPLES/libvirtdomain-multihost-${i}.yaml"
        patch_status "host00${i}-00000000-0000-0000-0000-000000000001" \
            "$SAMPLES/libvirtdomain-multihost-${i}.yaml"
        # Explicitly clear any migration field left over from a previous apply.
        kubectl patch libvirtdomain "host00${i}-00000000-0000-0000-0000-000000000001" \
            --type=merge --subresource=status \
            --patch '{"status":{"migration":null}}'
    done
    echo "Applied: anomalous multihost (2 domains, no migration job)"
    ;;

*)
    echo "Usage: $0 [single|migration|multihost]" >&2
    exit 1
    ;;
esac

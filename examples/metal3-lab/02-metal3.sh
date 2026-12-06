#!/usr/bin/env bash
# On the libvirt host: Metal3 (SUSE Edge chart) on the management cluster, with a default
# StorageClass. Needs kubectl and helm, and metal3.kubeconfig next to this script.
set -euo pipefail
cd "$(dirname "$0")"
. ./lab.env
export KUBECONFIG=$PWD/metal3.kubeconfig

# The management cluster may still be coming up: wait for its API and its node.
echo "Waiting for the management cluster at $NET_PREFIX.10..."
until kubectl get nodes >/dev/null 2>&1; do sleep 15; done
kubectl wait --for=condition=Ready node --all --timeout=20m
kubectl get nodes
# Ironic needs a default StorageClass (dev/PoC: local-path-provisioner).
if ! kubectl get storageclass -o name | grep -q .; then
  kubectl apply -f https://raw.githubusercontent.com/rancher/local-path-provisioner/v0.0.32/deploy/local-path-storage.yaml
  kubectl patch storageclass local-path -p '{"metadata":{"annotations":{"storageclass.kubernetes.io/is-default-class":"true"}}}'
fi

# enable_vmedia_tls false: sushy-tools fetches the virtual media ISO over plain HTTP.
helm upgrade --install metal3 oci://registry.suse.com/edge/charts/metal3 \
  --namespace metal3-system --create-namespace \
  --set global.ironicIP="$IRONIC_IP" \
  --set global.enable_vmedia_tls=false \
  --wait --timeout 15m

kubectl -n metal3-system get pods
kubectl -n metal3-system get svc
echo "Ironic should answer on https://$IRONIC_IP:6385 from the lab network."

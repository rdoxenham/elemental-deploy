#!/usr/bin/env bash
# On the libvirt host: return every lab BareMetalHost to "available": deprovision what the spike
# or a cluster provisioned (image, user data, consumer reference, elemental-deploy's label and
# annotation), delete the user data Secrets, and wait while Ironic cleans the disks. The hosts
# stay enrolled; the management cluster, Metal3 and sushy-tools stay up.
set -euo pipefail
cd "$(dirname "$0")"
. ./lab.env
export KUBECONFIG=$PWD/metal3.kubeconfig

for name in $(kubectl get bmh -o jsonpath='{.items[*].metadata.name}'); do
  kubectl patch bmh "$name" --type merge -p '{
    "metadata": {"labels": {"elemental-deploy.suse.com/cluster": null}, "annotations": {"elemental-deploy.suse.com/node": null}},
    "spec": {"image": null, "userData": null, "consumerRef": null}
  }' >/dev/null
  echo "$name: deprovisioning"
done
kubectl delete secret -l elemental-deploy.suse.com/cluster --ignore-not-found
kubectl delete secret --ignore-not-found $(for i in $(seq 0 $((HOSTS - 1))); do echo lab-host-$i-userdata; done)
# Hosts a cluster's deploy.yaml enrolled (and a destroy did not remove): removed.
for name in $(kubectl get bmh -o jsonpath='{range .items[?(@.metadata.annotations.elemental-deploy\.suse\.com/enrolled=="true")]}{.metadata.name}{" "}{end}'); do
  kubectl delete bmh "$name" --wait=false && kubectl delete secret "$name-bmc" --ignore-not-found
done

echo "Waiting for the hosts to be available (Ironic cleans the disks: a few minutes)..."
until [ "$(kubectl get bmh -o jsonpath='{range .items[*]}{.status.provisioning.state}{"\n"}{end}' | grep -vc '^available$')" = 0 ]; do
  kubectl get bmh --no-headers | awk '{printf "  %s %s\n", $1, $2}'
  sleep 20
done
kubectl get bmh

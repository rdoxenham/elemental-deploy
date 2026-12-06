#!/usr/bin/env bash
# On the libvirt host: remove the fake servers, sushy-tools and the image server. Then destroy
# the management cluster from your Mac: cd mgmt && elemental3-deploy destroy --yes
set -uo pipefail
cd "$(dirname "$0")"
. ./lab.env
export KUBECONFIG=$PWD/metal3.kubeconfig
VIRSH="virsh -c qemu:///system"

kubectl delete -f hosts.yaml --wait=false 2>/dev/null || true
for i in $(seq 0 $((HOSTS - 1))); do
  name=lab-host-$i
  $VIRSH destroy "$name" >/dev/null 2>&1 || true
  $VIRSH undefine "$name" --nvram --remove-all-storage >/dev/null 2>&1 && echo "removed $name"
done
sudo podman rm -f metal3-lab-sushy metal3-lab-images >/dev/null 2>&1 || true
if command -v firewall-cmd >/dev/null; then
  sudo firewall-cmd --zone=libvirt --remove-port=$SUSHY_PORT/tcp --remove-port=$IMAGES_PORT/tcp >/dev/null 2>&1 || true
fi
echo "Now from your Mac: cd mgmt && elemental3-deploy destroy --yes"

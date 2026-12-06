#!/usr/bin/env bash
# On the libvirt host: the fake bare-metal servers (UEFI VMs with an empty disk, powered off,
# on the lab network) and their BareMetalHosts, enrolled as an admin would: Metal3 inspects
# them, and they end up "available".
set -euo pipefail
cd "$(dirname "$0")"
. ./lab.env
export KUBECONFIG=$PWD/metal3.kubeconfig
VIRSH="virsh -c qemu:///system"

: >hosts.yaml
: >hosts-bmc.yaml   # the same servers as deploy.yaml hosts to enrol (bmc:, bootMACAddress:)
for i in $(seq 0 $((HOSTS - 1))); do
  name=lab-host-$i
  mac=$(printf '52:54:00:12:51:%02x' "$((i + 16))")
  if ! $VIRSH dominfo "$name" >/dev/null 2>&1; then
    $VIRSH vol-create-as default "$name.qcow2" "${HOST_DISK_GB}G" --format qcow2 >/dev/null
    virt-install --connect qemu:///system --name "$name" --memory "$HOST_MEMORY_MIB" --vcpus "$HOST_VCPUS" \
      --boot "loader=$OVMF_CODE,loader.readonly=yes,loader.type=pflash,nvram.template=$OVMF_VARS" \
      --disk "vol=default/$name.qcow2,bus=virtio" --network "network=$CLUSTER,mac=$mac,model=virtio" \
      --osinfo detect=on,require=off --graphics none --console pty,target_type=serial \
      --import --noautoconsole --print-xml >"/tmp/$name.xml"
    $VIRSH define "/tmp/$name.xml" >/dev/null
    rm -f "/tmp/$name.xml"
  fi
  uuid=$($VIRSH domuuid "$name")
  cat >>hosts.yaml <<YAML
---
apiVersion: v1
kind: Secret
metadata:
  name: $name-bmc
type: Opaque
stringData:
  username: admin   # sushy-tools runs without authentication
  password: admin
---
apiVersion: metal3.io/v1alpha1
kind: BareMetalHost
metadata:
  name: $name
spec:
  architecture: x86_64
  online: true
  bootMode: UEFI
  bootMACAddress: "$mac"
  bmc:
    address: redfish-virtualmedia+http://$HOST_IP:$SUSHY_PORT/redfish/v1/Systems/$uuid
    disableCertificateVerification: true
    credentialsName: $name-bmc
  rootDeviceHints:
    deviceName: /dev/vda
YAML
  cat >>hosts-bmc.yaml <<YAML
    - bmc: redfish-virtualmedia+http://$HOST_IP:$SUSHY_PORT/redfish/v1/Systems/$uuid
      bootMACAddress: "$mac"
YAML
  echo "$name: $mac $uuid"
done

# ENROL=0: only the servers, for deploy.yaml to enrol (see hosts-bmc.yaml).
if [ "${ENROL:-1}" = 0 ]; then
  echo "Servers created, not enrolled. Their BMCs, for deploy.yaml hosts:"
  cat hosts-bmc.yaml
  exit 0
fi
kubectl apply -f hosts.yaml
echo
echo "Watch them register, inspect and become available (several minutes each):"
echo "  KUBECONFIG=$KUBECONFIG kubectl get bmh -w"

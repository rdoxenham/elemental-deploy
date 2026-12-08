#!/usr/bin/env bash
# On the libvirt host: the NICo control-plane VM, nico-ctl: Ubuntu 24.04 (NICo's build and
# development host), on the lab network at a static address, where it runs NICo's Tilt stack on
# kind with DHCP, PXE and the API published on that address. See README.md.
#   usage: 20-nico-vm.sh
# NICO_VCPUS (12), NICO_MEMORY_MIB (32768), NICO_DISK_GB (300) size it.
set -euo pipefail
cd "$(dirname "$0")"
. ../lab.env
. ./real.env
VIRSH="virsh -c qemu:///system"
NICO_VCPUS=${NICO_VCPUS:-12}
NICO_MEMORY_MIB=${NICO_MEMORY_MIB:-32768}
NICO_DISK_GB=${NICO_DISK_GB:-300}
image=noble-server-cloudimg-amd64.img

if $VIRSH dominfo "$NICO_VM" >/dev/null 2>&1; then
  echo "$NICO_VM exists ($($VIRSH domstate "$NICO_VM")); ssh $NICO_USER@$NICO_IP"
  exit 0
fi
if ! $VIRSH net-info "$NET" 2>/dev/null | grep 'Active: *yes' >/dev/null; then
  echo "The lab network $NET is not running: run ../01-network.sh first" >&2
  exit 1
fi

if ! $VIRSH vol-info --pool default "$image" >/dev/null 2>&1; then
  echo "Downloading the Ubuntu 24.04 cloud image"
  curl -fL --progress-bar -o "/tmp/$image" "https://cloud-images.ubuntu.com/noble/current/$image"
  $VIRSH vol-create-as default "$image" 1G --format qcow2 >/dev/null
  $VIRSH vol-upload --pool default "$image" "/tmp/$image"
  rm -f "/tmp/$image"
fi
# A disk left by an earlier, failed run is started afresh.
$VIRSH vol-delete --pool default "$NICO_VM.qcow2" >/dev/null 2>&1 || true
$VIRSH vol-create-as default "$NICO_VM.qcow2" "${NICO_DISK_GB}G" --format qcow2 \
  --backing-vol "$image" --backing-vol-format qcow2 >/dev/null

key=$(cat "${SSH_PUBKEY:-$(ls ~/.ssh/*.pub | head -n 1)}")
userdata=$(mktemp) netcfg=$(mktemp)
trap 'rm -f "$userdata" "$netcfg"' EXIT
cat >"$userdata" <<EOF
#cloud-config
hostname: $NICO_VM
users:
  - name: $NICO_USER
    groups: [sudo]
    shell: /bin/bash
    sudo: ALL=(ALL) NOPASSWD:ALL
    ssh_authorized_keys: ["$key"]
growpart: {mode: auto, devices: ['/']}
package_update: true
packages: [git, make, curl, jq, tmux, dnsmasq-base, ca-certificates]
EOF
# Static: in phase 2 the lab network's DHCP is NICo's, which knows only the servers.
cat >"$netcfg" <<EOF
version: 2
ethernets:
  primary:
    match: {macaddress: "$NICO_MAC"}
    set-name: enp1s0
    addresses: [$NICO_IP/24]
    routes: [{to: default, via: $HOST_IP}]
    nameservers: {addresses: [$HOST_IP]}
EOF

virt-install --connect qemu:///system --name "$NICO_VM" --memory "$NICO_MEMORY_MIB" --vcpus "$NICO_VCPUS" \
  --cpu host-passthrough --osinfo ubuntu24.04 \
  --disk "vol=default/$NICO_VM.qcow2,bus=virtio" \
  --network "network=$NET,mac=$NICO_MAC,model=virtio" \
  --cloud-init "user-data=$userdata,network-config=$netcfg" \
  --graphics none --console pty,target_type=serial --import --noautoconsole >/dev/null
echo -n "Waiting for $NICO_VM to answer SSH at $NICO_IP"
until ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o ConnectTimeout=3 -o LogLevel=ERROR \
  "$NICO_USER@$NICO_IP" 'cloud-init status --wait >/dev/null; true' 2>/dev/null; do
  echo -n .
  sleep 5
done
echo " up. Next: ./21-nico-build.sh (copies itself to the VM and runs there)"

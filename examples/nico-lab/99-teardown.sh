#!/usr/bin/env bash
# On the libvirt host: removes the lab (servers, network, fake nico-pxe, state). Images stay.
set -uo pipefail
cd "$(dirname "$0")"
. ./lab.env
VIRSH="virsh -c qemu:///system"
./03-pxe.sh stop
for name in $(awk '{print $1}' "$STATE/hosts.txt" 2>/dev/null); do
  $VIRSH destroy "$name" >/dev/null 2>&1
  $VIRSH undefine "$name" --nvram >/dev/null 2>&1
  $VIRSH vol-delete --pool default "$name.qcow2" >/dev/null 2>&1
done
$VIRSH net-destroy "$NET" >/dev/null 2>&1
$VIRSH net-undefine "$NET" >/dev/null 2>&1
if command -v firewall-cmd >/dev/null && sudo firewall-cmd --state >/dev/null 2>&1; then
  sudo firewall-cmd --zone=libvirt --remove-port="$PXE_PORT/tcp" >/dev/null 2>&1
  sudo firewall-cmd --permanent --zone=libvirt --remove-port="$PXE_PORT/tcp" >/dev/null 2>&1
fi
rm -rf "$STATE"
echo "Lab removed ($IMAGES kept)"

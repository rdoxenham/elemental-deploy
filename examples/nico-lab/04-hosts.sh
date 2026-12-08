#!/usr/bin/env bash
# On the libvirt host: the fake bare-metal servers. UEFI VMs with an empty disk, powered off,
# booting from the network first and the disk second, as NICo keeps its managed hosts: every
# boot asks nico-pxe, which hands out the custom iPXE once and then exits to the disk.
# Each gets a fixed address (DHCP reservation): nico-pxe identifies clients by address.
# They are the fake NICo's machines (state/machines.json), of instance type $INSTANCE_TYPE, as
# NICo's site explorer and Scout would have discovered them.
set -euo pipefail
cd "$(dirname "$0")"
. ./lab.env
VIRSH="virsh -c qemu:///system"
mkdir -p "$STATE"

: >"$STATE/hosts.txt"   # name mac ip machine
for i in $(seq 0 $((HOSTS - 1))); do
  name=nico-host-$i
  mac=$(printf '52:54:00:12:61:%02x' "$((i + 16))")
  ip=$NET_PREFIX.$((50 + i))
  if ! $VIRSH net-dumpxml "$NET" | grep "mac='$mac'" >/dev/null; then
    $VIRSH net-update "$NET" add ip-dhcp-host "<host mac='$mac' name='$name' ip='$ip'/>" --live --config >/dev/null
  fi
  if ! $VIRSH dominfo "$name" >/dev/null 2>&1; then
    $VIRSH vol-create-as default "$name.qcow2" "${HOST_DISK_GB}G" --format qcow2 >/dev/null
    virt-install --connect qemu:///system --name "$name" --memory "$HOST_MEMORY_MIB" --vcpus "$HOST_VCPUS" \
      --cpu host-passthrough \
      --boot "loader=$OVMF_CODE,loader.readonly=yes,loader.type=pflash,nvram.template=$OVMF_VARS" \
      --network "network=$NET,mac=$mac,model=virtio,boot.order=1" \
      --disk "vol=default/$name.qcow2,bus=virtio,boot.order=2" \
      --osinfo detect=on,require=off --graphics none --console pty,target_type=serial \
      --import --noautoconsole --print-xml >"/tmp/$name.xml"
    $VIRSH define "/tmp/$name.xml" >/dev/null
    rm -f "/tmp/$name.xml"
  fi
  echo "$name $mac $ip machine-$name" >>"$STATE/hosts.txt"
  echo "$name: $mac $ip (machine machine-$name)"
done

python3 - "$STATE/hosts.txt" "$STATE/machines.json" "$INSTANCE_TYPE" "$HOST_DISK_GB" <<'EOF'
import json, sys
hosts, out, itype, disk = sys.argv[1:]
machines = []
for line in open(hosts):
    name, mac, ip, mid = line.split()
    machines.append({"id": mid, "vm": name, "mac": mac, "ip": ip, "diskGB": int(disk),
                     "instanceTypeId": itype, "labels": {"lab.nico/server": name}})
json.dump(machines, open(out, "w"), indent=2)
EOF
echo "Machines of instance type $INSTANCE_TYPE: $STATE/machines.json"

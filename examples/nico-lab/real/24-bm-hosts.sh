#!/usr/bin/env bash
# On the libvirt host: stage B, the servers NICo manages. For server i (BM_HOSTS of them):
#   - a UEFI VM $BM_NAME-<i>, powered off, network boot first: 8 GiB, a disk, a TPM 2.0 (swtpm:
#     NICo requires one for a machine's identity), chassis and system serial $BM_SERIAL_PREFIX<i>;
#   - its BMC on $BMC_PREFIX.<BMC_FIRST + i>:443: sushy-tools (Redfish over libvirt, one instance
#     per VM, as NICo explores one system per BMC) on localhost (unit sushy-$BM_NAME-<i>), with the
#     ServiceRoot Links NICo's Redfish client needs, the VM's own chassis serial and no link to a
#     FirmwareInventory it does not serve; in front of it redfish-shim.py (unit
#     redfish-shim-$BM_NAME-<i>), which adds what NICo requires and sushy-tools does not serve:
#     the BMC's own ethernet interface (its MAC is the expected machine's BMC identity) and the
#     serial number of the system and its chassis.
# Run it after 23-relay.sh: the BMC addresses live on the lab bridge, which that recreates.
# The servers are registered with NICo by 32-expected-machines.sh.
set -euo pipefail
cd "$(dirname "$0")"
. ../lab.env
. ./real.env
VIRSH="virsh -c qemu:///system"
for t in podman swtpm openssl curl jq python3; do
  command -v $t >/dev/null || { echo "$t is required on this host (e.g. zypper in $t)" >&2; exit 1; }
done
mkdir -p state
sudo install -D -m 0755 redfish-shim.py /usr/local/lib/nico-lab/redfish-shim.py

tpl=$(sudo podman run --rm "$SUSHY_IMAGE" python3 -c \
  'import os, sushy_tools.emulator as e; print(os.path.join(os.path.dirname(e.__file__), "templates"))')
root_json=$(sudo podman run --rm "$SUSHY_IMAGE" cat "$tpl/root.json")
chassis_json=$(sudo podman run --rm "$SUSHY_IMAGE" cat "$tpl/chassis.json")
# sushy-tools links a FirmwareInventory it does not serve (404), and NICo reads the firmware
# inventory of every BMC: the templates that link one, without the link (no inventory is fine).
fw_templates=$(sudo podman run --rm "$SUSHY_IMAGE" sh -c "grep -l FirmwareInventory $tpl/*.json || true" |
  xargs -n1 basename 2>/dev/null | grep -v -x -e root.json -e chassis.json || true)
strip_fw() {
  python3 -c '
import re, sys
t = sys.stdin.read()
member = r"\"FirmwareInventory\"\s*:\s*\{[^{}]*\}"
t, n = re.subn(r",\s*" + member, "", t)
if n == 0:
    t, n = re.subn(member + r"\s*,", "", t)
sys.stdout.write(t)'
}

: >state/bm.txt   # name mac uuid serial bmc-ip bmc-mac
for i in $(seq 0 $((BM_HOSTS - 1))); do
  name=$BM_NAME-$i
  mac=$(printf '%s:%02x' "$BM_MAC_PREFIX" $((0x10 + i)))
  bmc_mac=$(printf '%s:%02x' "$BMC_MAC_PREFIX" $((0x10 + i)))
  bmc_ip=$BMC_PREFIX.$((BMC_FIRST + i))
  sushy_port=$((8100 + i))
  serial=$BM_SERIAL_PREFIX$i

  if ! $VIRSH dominfo "$name" >/dev/null 2>&1; then
    $VIRSH vol-create-as default "$name.qcow2" "${HOST_DISK_GB}G" --format qcow2 >/dev/null
    virt-install --connect qemu:///system --name "$name" --memory "$HOST_MEMORY_MIB" --vcpus "$HOST_VCPUS" \
      --cpu host-passthrough \
      --boot "loader=$OVMF_CODE,loader.readonly=yes,loader.type=pflash,nvram.template=$OVMF_VARS" \
      --network "network=$NET,mac=$mac,model=virtio,boot.order=1" \
      --disk "vol=default/$name.qcow2,bus=virtio,boot.order=2" \
      --tpm emulator,model=tpm-crb,version=2.0 \
      --sysinfo "type=smbios,system.serial=$serial,chassis.serial=$serial,system.manufacturer=SUSE,system.product=nico-lab" \
      --osinfo detect=on,require=off --graphics none --console pty,target_type=serial \
      --import --noautoconsole --print-xml >"/tmp/$name.xml"
    $VIRSH define "/tmp/$name.xml" >/dev/null
    rm -f "/tmp/$name.xml"
  fi
  uuid=$($VIRSH domuuid "$name")

  # Its BMC.
  conf=/etc/sushy-lab/$name
  sudo mkdir -p "$conf/ssl"
  if ! sudo test -e "$conf/ssl/sushy.crt"; then
    sudo openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:secp384r1 -nodes -days 3650 \
      -subj "/CN=$name-bmc" -addext "subjectAltName=IP:$bmc_ip" \
      -keyout "$conf/ssl/sushy.key" -out "$conf/ssl/sushy.crt" 2>/dev/null
  fi
  sudo tee "$conf/sushy-emulator.conf" >/dev/null <<CONF
SUSHY_EMULATOR_LISTEN_IP = "127.0.0.1"
SUSHY_EMULATOR_LISTEN_PORT = $sushy_port
SUSHY_EMULATOR_LIBVIRT_URI = "qemu:///system"
SUSHY_EMULATOR_ALLOWED_INSTANCES = ["$uuid"]
CONF
  # NICo's Redfish client needs ServiceRoot Links; the template's chassis serial is the same
  # for every instance, NICo matches it against the expected machine's.
  printf '%s' "$root_json" | python3 -c '
import sys
t = sys.stdin.read()
if "\"Links\"" not in t:
    anchor = "\"@odata.id\": \"/redfish/v1/\""
    assert anchor in t, "sushy-tools root.json has changed"
    t = t.replace(anchor, "\"Links\": {\"Sessions\": {\"@odata.id\": \"/redfish/v1/SessionService/Sessions\"}},\n    " + anchor, 1)
sys.stdout.write(t)' | sudo tee "$conf/root.json" >/dev/null
  printf '%s' "$chassis_json" | sed "s/\"SerialNumber\": \"[^\"]*\"/\"SerialNumber\": \"$serial\"/" |
    sudo tee "$conf/chassis.json" >/dev/null
  grep -q "$serial" <(sudo cat "$conf/chassis.json") || { echo "sushy-tools chassis.json has changed: no SerialNumber" >&2; exit 1; }
  mounts="-v $conf/root.json:$tpl/root.json:ro -v $conf/chassis.json:$tpl/chassis.json:ro"
  for f in $fw_templates; do
    sudo podman run --rm "$SUSHY_IMAGE" cat "$tpl/$f" | strip_fw | sudo tee "$conf/$f" >/dev/null
    mounts="$mounts -v $conf/$f:$tpl/$f:ro"
  done

  sudo tee "/etc/systemd/system/sushy-$name.service" >/dev/null <<UNIT
[Unit]
Description=Redfish emulator of $name (sushy-tools) on 127.0.0.1:$sushy_port
After=network-online.target libvirtd.service virtqemud.service
Wants=network-online.target

[Service]
Restart=always
RestartSec=10
ExecStartPre=-/usr/bin/podman rm -f sushy-$name
ExecStart=/usr/bin/podman run --rm --name sushy-$name --net=host --privileged \\
  -v /var/run/libvirt:/var/run/libvirt -v $conf:/etc/sushy-emulator:ro \\
  $mounts \\
  $SUSHY_IMAGE sushy-emulator --config /etc/sushy-emulator/sushy-emulator.conf
ExecStop=/usr/bin/podman stop sushy-$name

[Install]
WantedBy=multi-user.target
UNIT
  sudo tee "/etc/systemd/system/redfish-shim-$name.service" >/dev/null <<UNIT
[Unit]
Description=Redfish BMC of $name on $bmc_ip (sushy-tools behind redfish-shim)
After=sushy-$name.service
BindsTo=sushy-$name.service

[Service]
Restart=always
RestartSec=5
ExecStartPre=-/usr/sbin/ip addr add $bmc_ip/32 dev $BRIDGE
ExecStart=/usr/bin/python3 /usr/local/lib/nico-lab/redfish-shim.py --listen $bmc_ip --port 443 \\
  --cert $conf/ssl/sushy.crt --key $conf/ssl/sushy.key --upstream http://127.0.0.1:$sushy_port \\
  --mac $bmc_mac --serial $serial --gateway $HOST_IP

[Install]
WantedBy=multi-user.target
UNIT
  sudo systemctl daemon-reload
  sudo systemctl enable "sushy-$name" "redfish-shim-$name" >/dev/null 2>&1
  sudo systemctl restart "sushy-$name"
  sudo systemctl restart "redfish-shim-$name"
  echo "$name $mac $uuid $serial $bmc_ip $bmc_mac" >>state/bm.txt
done

if command -v firewall-cmd >/dev/null && sudo firewall-cmd --state >/dev/null 2>&1; then
  sudo firewall-cmd --zone=libvirt --add-port=443/tcp >/dev/null
  sudo firewall-cmd --permanent --zone=libvirt --add-port=443/tcp >/dev/null
fi

echo "Servers and their BMCs:"
while read -r name mac uuid serial bmc_ip bmc_mac; do
  st=""
  for _ in $(seq 30); do
    st=$(curl -sk --max-time 3 "https://$bmc_ip/redfish/v1/Systems/$uuid" | jq -r '.PowerState // empty') && [ -n "$st" ] && break
    sleep 2
  done
  links=$(curl -sk --max-time 3 "https://$bmc_ip/redfish/v1/" | jq -r 'has("Links")')
  mgr=$(curl -sk --max-time 3 "https://$bmc_ip/redfish/v1/Managers" | jq -r '.Members[0]["@odata.id"] // empty')
  nic_mac=$(curl -sk --max-time 3 "https://$bmc_ip$mgr/EthernetInterfaces/bmc" | jq -r '.MACAddress // empty')
  echo "  $name: NIC $mac, serial $serial, BMC https://$bmc_ip: power ${st:-NO ANSWER}, ServiceRoot Links $links, BMC NIC ${nic_mac:-MISSING}"
done <state/bm.txt
echo "Next, where you deploy from: ./32-expected-machines.sh"

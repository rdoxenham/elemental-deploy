#!/usr/bin/env bash
# On the libvirt host: stage B, network side. The lab network stops answering DHCP and PXE
# itself; a DHCP relay agent on its bridge (dhcp-relay.py, unit nico-lab-dhcp-relay) forwards
# DHCP to NICo, as a switch would (Kea on nico-ctl answers relayed requests only, and picks the
# network by the relay address); the network's DNS answers NICo's *.forge names with nico-ctl.
# The servers then get their addresses, iPXE and boot scripts from NICo.
#   usage: 23-relay.sh             relay to NICo (stage B)
#          23-relay.sh --revert    back to the lab's own DHCP and PXE (phase 1, the fake NICo)
# When the network changes it is redefined and restarted: running VMs (nico-ctl) are plugged
# back into it. Run it again after anything restarts the network (the relay is bound to the
# bridge).
set -euo pipefail
cd "$(dirname "$0")"
. ../lab.env
. ./real.env
VIRSH="virsh -c qemu:///system"
UNIT=nico-lab-dhcp-relay
mkdir -p state
saved=state/$NET.phase1.xml
[ -e "$saved" ] || $VIRSH net-dumpxml --inactive "$NET" >"$saved"
revert=false
[ "${1:-}" = --revert ] && revert=true

new=$(mktemp)
trap 'rm -f "$new"' EXIT
if $revert; then
  cp "$saved" "$new"
else
  # No DHCP or TFTP of its own: DNS only, with *.forge.
  python3 - "$saved" "$new" "$NICO_IP" <<'EOF'
import sys
import xml.etree.ElementTree as ET
src, dst, nico_ip = sys.argv[1:]
NS = "http://libvirt.org/schemas/network/dnsmasq/1.0"
ET.register_namespace("dnsmasq", NS)
net = ET.parse(src).getroot()
for ip in net.findall("ip"):
    for child in list(ip):
        if child.tag in ("dhcp", "tftp"):
            ip.remove(child)
opts = net.find(f"{{{NS}}}options")
if opts is None:
    opts = ET.SubElement(net, f"{{{NS}}}options")
for o in list(opts):
    opts.remove(o)
ET.SubElement(opts, f"{{{NS}}}option", value=f"address=/forge/{nico_ip}")
ET.ElementTree(net).write(dst, encoding="unicode")
EOF
fi

# The relay is stopped while the network changes, and for phase 1.
if $revert; then
  sudo systemctl disable --now "$UNIT" >/dev/null 2>&1 || true
fi

current=$($VIRSH net-dumpxml --inactive "$NET")
if $revert; then
  echo "$current" | grep '<dhcp>' >/dev/null && wanted=true || wanted=false
else
  if echo "$current" | grep "address=/forge/$NICO_IP" >/dev/null && ! echo "$current" | grep -E '<dhcp>|dhcp-relay=' >/dev/null; then
    wanted=true
  else
    wanted=false
  fi
fi
if ! $wanted; then
  # The VMs on the network and their interfaces, to plug back in after the restart.
  taps=()
  for dom in $($VIRSH list --name); do
    while read -r iface _ source _; do
      [ "$source" = "$NET" ] && taps+=("$iface")
    done < <($VIRSH domiflist "$dom" | tail -n +3)
  done
  sudo systemctl stop "$UNIT" >/dev/null 2>&1 || true
  $VIRSH net-destroy "$NET" >/dev/null 2>&1 || true
  $VIRSH net-define "$new" >/dev/null
  $VIRSH net-start "$NET" >/dev/null
  for t in ${taps[@]+"${taps[@]}"}; do
    if ! ip -o link show "$t" | grep "master $BRIDGE" >/dev/null; then
      sudo ip link set "$t" master "$BRIDGE"
      sudo ip link set "$t" up
    fi
  done
  [ ${#taps[@]} -eq 0 ] || echo "Plugged back in: ${taps[*]}"
  # The BMCs' addresses (24-bm-hosts.sh) went with the old bridge: their units add them.
  shims=$(systemctl list-units --all --plain --no-legend 'redfish-shim-*' | awk '{print $1}')
  if [ -n "$shims" ]; then
    sudo systemctl restart $shims
    echo "BMCs back on the bridge: $(echo $shims | sed 's/redfish-shim-//g; s/\.service//g')"
  fi
fi

if $revert; then
  echo "$NET: the lab's own DHCP and PXE again (phase 1)"
else
  sudo install -D -m 0755 dhcp-relay.py /usr/local/lib/nico-lab/dhcp-relay.py
  sudo tee "/etc/systemd/system/$UNIT.service" >/dev/null <<UNIT
[Unit]
Description=DHCP relay of the NICo lab network ($BRIDGE) to NICo ($NICO_IP)
After=network-online.target libvirtd.service virtnetworkd.service

[Service]
Restart=always
RestartSec=5
ExecStart=/usr/bin/python3 /usr/local/lib/nico-lab/dhcp-relay.py --interface $BRIDGE --local $HOST_IP --server $NICO_IP

[Install]
WantedBy=multi-user.target
UNIT
  sudo systemctl daemon-reload
  sudo systemctl enable "$UNIT" >/dev/null 2>&1
  sudo systemctl restart "$UNIT"
  sleep 1
  systemctl is-active "$UNIT" >/dev/null || { sudo journalctl -u "$UNIT" -n 10 --no-pager >&2; exit 1; }
  if command -v firewall-cmd >/dev/null && sudo firewall-cmd --state >/dev/null 2>&1; then
    # Kea's replies come back to the relay from nico-ctl.
    sudo firewall-cmd --zone=libvirt --query-service=dhcp >/dev/null 2>&1 ||
      { sudo firewall-cmd --zone=libvirt --add-service=dhcp >/dev/null; sudo firewall-cmd --permanent --zone=libvirt --add-service=dhcp >/dev/null; }
  fi
  echo "$NET: DHCP relayed to NICo ($NICO_IP) by $UNIT, *.forge resolves to $NICO_IP"
fi
# The bridge's STP can hold a newly plugged port for a few seconds.
for _ in $(seq 15); do
  ping -c 1 -W 1 "$NICO_IP" >/dev/null 2>&1 && { echo "$NICO_VM answers"; exit 0; }
  sleep 1
done
echo "$NICO_VM does not answer ping after 15 seconds: check it" >&2

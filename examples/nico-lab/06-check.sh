#!/usr/bin/env bash
# On the libvirt host: checks a server that 05-instance.sh provisioned, against what NICo needs:
#   1. the boot went custom iPXE -> kernel/initrd/ISO -> (reboot) -> iPXE exit -> disk;
#   2. the installed system's Ignition fetched the user data from the tenant URL;
#   3. the system came up with it (hostname, SSH key);
#   4. the EFI boot order still starts with the network, so NICo keeps control of the host
#      (reprovisioning, release): on real hardware nobody else restores it.
#   usage: 06-check.sh <server> [timeout seconds, default 1800]
set -euo pipefail
cd "$(dirname "$0")"
. ./lab.env
name=${1:?server name}
timeout=${2:-1800}
read -r _ _ ip _ < <(awk -v n="$name" '$1==n' "$STATE/hosts.txt")
SSH="ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o ConnectTimeout=5 -o LogLevel=ERROR root@$ip"

echo "Waiting for $name ($ip) to answer SSH (up to ${timeout}s)..."
deadline=$((SECONDS + timeout))
until $SSH true 2>/dev/null; do
  [ $SECONDS -lt $deadline ] || { echo "Timed out. Events:"; grep " $ip " "$STATE/events.log"; exit 1; }
  sleep 15
done

# The latest provisioning only: from the last time this server got its custom iPXE.
events=$(grep " $ip " "$STATE/events.log" | awk '/boot.ipxe custom/ {buf=""} {buf=buf $0 "\n"} END {printf "%s", buf}')
echo; echo "== Boot sequence seen by the fake nico-pxe (latest provisioning)"
awk '{print $1, $3, $4, $5}' <<<"$events"

ok=true
check() { if eval "$2"; then echo "ok   $1"; else echo "FAIL $1"; ok=false; fi; }
echo; echo "== Checks"
check "custom iPXE served once"          '[ "$(grep -c "boot.ipxe custom" <<<"$events")" = 1 ]'
check "installer fetched the ISO"        'grep -q "\.iso [0-9]* bytes" <<<"$events"'
check "iPXE exited to disk after install" 'grep -q "boot.ipxe local" <<<"$events"'
check "Ignition fetched user-data"       'grep -q "user-data [0-9]* bytes" <<<"$events"'
cmdline=$($SSH cat /proc/cmdline)
check "ignition.platform.id=metal"       'grep -q "ignition.platform.id=metal" <<<"$cmdline"'
check "ignition.config.url is the tenant URL" 'grep -q "ignition.config.url=${TENANT_CLOUDINIT_URL}user-data" <<<"$cmdline"'
check "hostname from the user data"      '[ "$($SSH cat /etc/hostname)" = "$name" ]'

echo; echo "== EFI boot entries (NICo needs network first, then this system)"
$SSH efibootmgr -v 2>/dev/null | grep -E "^Boot(Current|Order|[0-9A-F]{4})" || echo "(efibootmgr not available)"
first=$($SSH efibootmgr 2>/dev/null | sed -n 's/^BootOrder: *\([0-9A-F]*\).*/\1/p')
if [ -n "$first" ]; then
  check "first boot entry is a network one" '$SSH efibootmgr -v | grep -E "^Boot$first" | grep -iE "MAC\(|IPv4\(|IPv6\(|Uri\(|PXE|HTTP" >/dev/null'
fi
echo "   (libvirt orders boot devices itself via fw_cfg; on real hardware, check what the installer did)"

echo; echo "== Ignition on the installed system"
$SSH 'journalctl -b -o cat -t ignition 2>/dev/null | grep -iE "fetch|GET|config" | tail -n 5' || true
$ok && echo && echo "All checks passed for $name."

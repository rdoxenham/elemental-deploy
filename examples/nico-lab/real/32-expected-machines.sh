#!/usr/bin/env bash
# Stage B, where you deploy from: registers the servers of 24-bm-hosts.sh with NICo as expected
# machines, through the REST API, then follows their ingestion until they are Ready.
# Per server, from real.env (the same values 24-bm-hosts.sh used):
#   - the BMC: its identity (MAC), its fixed address on the lab network, credentials (sushy-tools
#     does not check them), the chassis serial NICo matches against Redfish; credentials are
#     kept (no rotation: sushy-tools has no AccountService);
#   - no DPU (dpuPolicy Ignore), lockdown off (sushy-tools has no BIOS);
#   - its NIC: the primary (boot) interface, on the HostInband network. NICo's DHCP answers
#     known MACs only on hosts without DPUs.
# Then NICo's site explorer reaches each BMC over Redfish, powers the VM on into Scout, and the
# host becomes a Ready machine (expect 10-20 minutes). Safe to run again.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
. "$here/../lab.env"
. "$here/real.env"
API=${NICO_API:-http://localhost:18388}
ORG=${NICO_REAL_ORG:-test-org}
SITE_NAME=${SITE_NAME:-local-dev-site}
CREDS=${NICO_CREDENTIALS:-$HOME/.config/elemental-deploy/nico.yaml}
. "$here/nico-rest.sh"

SITE=$(named site "$SITE_NAME")
[ -n "$SITE" ] || { echo "No site called $SITE_NAME" >&2; exit 1; }
existing=$(api GET "expected-machine?siteId=$SITE&pageSize=100")
for i in $(seq 0 $((BM_HOSTS - 1))); do
  name=$BM_NAME-$i
  mac=$(printf '%s:%02x' "$BM_MAC_PREFIX" $((0x10 + i)))
  bmc_mac=$(printf '%s:%02x' "$BMC_MAC_PREFIX" $((0x10 + i)))
  bmc_ip=$BMC_PREFIX.$((BMC_FIRST + i))
  serial=$BM_SERIAL_PREFIX$i
  id=$(echo "$existing" | jq -r --arg m "$bmc_mac" '[.[] | select((.bmcMacAddress | ascii_downcase) == $m)][0].id // empty')
  if [ -n "$id" ]; then
    echo "$name: expected machine $id (BMC $bmc_mac) exists"
    continue
  fi
  body=$(jq -n --arg s "$SITE" --arg bm "$bmc_mac" --arg bip "$bmc_ip" --arg sn "$serial" --arg n "$name" \
    --arg u "$BMC_USER" --arg p "$BMC_PASSWORD" --arg mac "$mac" '{
      siteId: $s, name: $n, bmcMacAddress: $bm, bmcIpAddress: $bip, chassisSerialNumber: $sn,
      defaultBmcUsername: $u, defaultBmcPassword: $p, retainBmcCredentials: true,
      dpuPolicy: "Ignore", hostLifecycleProfile: {disableLockdown: true},
      interfaces: [{macAddress: $mac, role: "Host", primary: true, networkSegmentType: "HostInband"}],
      labels: {"lab.nico/server": $n}}')
  id=$(api POST expected-machine "$body" | jq -r .id)
  echo "$name: expected machine $id (BMC $bmc_mac at $bmc_ip, serial $serial, NIC $mac)"
done

echo "Waiting for NICo to ingest them (Redfish, Scout): machines of the site by status"
last=""
for _ in $(seq 240); do
  now=$(api GET "machine?siteId=$SITE&pageSize=100" | jq -c 'group_by(.status) | map({(.[0].status): length}) | add // {}')
  [ "$now" != "$last" ] && echo "  $(date +%H:%M:%S) $now" && last=$now
  ready=$(echo "$now" | jq '.Ready // 0')
  [ "$ready" -ge "$BM_HOSTS" ] && { echo "$ready machines Ready. Next: ./33-tenant-flat.sh"; exit 0; }
  sleep 15
done
echo "Not all $BM_HOSTS machines are Ready after an hour. Where to look: README, stage B troubleshooting" >&2
exit 1

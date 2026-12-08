#!/usr/bin/env bash
# On the libvirt host: (re)starts the fake NICo site (fake-nico.py) on the lab network's host
# address: nico-pxe (iPXE, NoCloud data source, boot artifacts) and the REST API.
#   usage: 03-pxe.sh [stop]
# NICO_TOKEN set: the REST API requires it as a bearer token (default: no authentication).
set -euo pipefail
cd "$(dirname "$0")"
. ./lab.env
mkdir -p "$STATE"
pidfile=$STATE/fake-nico.pid

if [ -f "$pidfile" ] && kill -0 "$(cat "$pidfile")" 2>/dev/null; then
  kill "$(cat "$pidfile")"
  sleep 1
fi
rm -f "$pidfile"
[ "${1:-}" = stop ] && { echo "Stopped"; exit 0; }

# The fake's operating system (02-image.sh). Without it, it serves files only: the installer
# and the cluster configuration for real NICo (stage B, real/README.md).
if [ ! -f "$STATE/os.json" ]; then
  echo "No $STATE/os.json: serving files only (fake iPXE and REST need 02-image.sh's operating system)"
elif ! python3 -c 'import json,sys; sys.exit(0 if json.load(open(sys.argv[1])).get("id") else 1)' "$STATE/os.json"; then
  # An os.json of an earlier version of the lab: give the operating system its ID.
  python3 - "$STATE/os.json" "$OS_ID" <<'PY'
import json, sys
d = json.load(open(sys.argv[1])); d["id"] = sys.argv[2]; json.dump(d, open(sys.argv[1], "w"), indent=2)
PY
fi
mkdir -p "$IMAGES/clusters"
nohup python3 "$PWD/fake-nico.py" --listen "$HOST_IP:$PXE_PORT" --url "$PXE_URL" \
  --state "$STATE" --blobs "$IMAGES" --org "$NICO_ORG" --vpc "$NICO_VPC" --token "${NICO_TOKEN:-}" \
  >>"$STATE/fake-nico.out" 2>&1 &
echo $! >"$pidfile"
sleep 1
auth=()
[ -n "${NICO_TOKEN:-}" ] && auth=(-H "Authorization: Bearer $NICO_TOKEN")
curl -fsS "${auth[@]}" "$PXE_URL/v2/org/$NICO_ORG/nico/tenant/current" >/dev/null
echo "Fake NICo at $PXE_URL (pid $(cat "$pidfile")): org $NICO_ORG, VPC $NICO_VPC, operating system $OS_ID"
echo "  machines: curl -s $PXE_URL/v2/org/$NICO_ORG/nico/machine | python3 -m json.tool"
echo "  events:   tail -f $STATE/events.log"

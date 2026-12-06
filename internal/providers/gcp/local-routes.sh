#!/usr/bin/env bash
# Added by elemental3-deploy (gcp): routes the given load balancer addresses to this node.
# A passthrough load balancer delivers packets with its own address as destination; without
# a local route the node drops them. Run by rke2-server.service (see its drop-in).
set -euo pipefail

# The interface of the default route, up to 2 minutes after boot.
dev=""
for _ in $(seq 60); do
  dev=$(ip -4 route show default | awk '{for (i = 1; i < NF; i++) if ($i == "dev") { print $(i + 1); exit }}')
  [ -n "$dev" ] && break
  sleep 2
done
if [ -z "$dev" ]; then
  echo "elemental-deploy-local-routes: no default route" >&2
  exit 1
fi

for ip in "$@"; do
  ip route replace to local "$ip" dev "$dev" proto 66
  echo "elemental-deploy-local-routes: local route $ip dev $dev"
done

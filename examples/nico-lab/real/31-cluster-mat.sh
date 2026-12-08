#!/usr/bin/env bash
# Step 1 of phase 2: a cluster configuration on real NICo's machine-a-tron hosts, from the objects
# 30-tenant-mat.sh made (state/mat.env). Same as ../08-cluster.sh otherwise; the API credentials
# come from ~/.config/elemental-deploy/nico.yaml. machine-a-tron does not boot the installer, so
# apply reaches Ready instances, not a running cluster: stop it there (Ctrl-C) and destroy.
#   usage: 31-cluster-mat.sh <directory> [release manifest file]
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
[ -f "$here/state/mat.env" ] || { echo "Run 30-tenant-mat.sh first" >&2; exit 1; }
set -a
. "$here/state/mat.env"
set +a
exec "$here/../08-cluster.sh" "$@"

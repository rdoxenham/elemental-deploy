#!/usr/bin/env bash
# Stage B, where you deploy from: a cluster configuration on the lab's servers, managed by real
# NICo, from what 33-tenant-flat.sh made (state/bm.env): a Flat VPC with autoNetwork (no subnet),
# the Elemental installer as the operating system. Same as ../08-cluster.sh otherwise.
#   usage: 34-cluster-bm.sh <directory> [release manifest file]
# Then: cd <directory> && elemental3-deploy plan && elemental3-deploy apply --watch
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
[ -f "$here/state/bm.env" ] || { echo "Run 33-tenant-flat.sh first" >&2; exit 1; }
set -a
. "$here/state/bm.env"
set +a
exec "$here/../08-cluster.sh" "$@"

#!/usr/bin/env bash
# Step 1 of phase 2: the tenant objects elemental3-deploy needs, on the real NICo REST API, with
# machine-a-tron's simulated hosts as the machines. Run where you deploy from (needs curl and jq),
# with nico-ctl's REST API and Keycloak reachable (README: "Credentials for the real REST API").
# Safe to run again: it finds what it made before by name. Writes state/mat.env for 31-cluster-mat.sh.
#
# As provider: an instance type with COUNT Ready machines, allocated to the tenant; an IPv4 block,
# allocated to the tenant. As tenant: an ETHERNET_VIRTUALIZER VPC (machine-a-tron's hosts have
# DPUs: autoNetwork needs a Flat VPC), a subnet of the tenant's block, an iPXE operating system.
# machine-a-tron does not boot it: this checks the API contract, allocation and instance states.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
API=${NICO_API:-http://localhost:18388}
ORG=${NICO_REAL_ORG:-test-org}
SITE_NAME=${SITE_NAME:-local-dev-site}
COUNT=${COUNT:-3}
PREFIX=${PREFIX:-elemental-mat}
BLOCK=${BLOCK:-10.217.0.0}                 # /16 of the provider; the tenant gets a /24, the subnet a /26
CREDS=${NICO_CREDENTIALS:-$HOME/.config/elemental-deploy/nico.yaml}
mkdir -p "$here/state"

. "$here/nico-rest.sh"

SITE=$(named site "$SITE_NAME")
[ -n "$SITE" ] || { echo "No site called $SITE_NAME" >&2; exit 1; }
TENANT=$(api GET tenant/current | jq -r .id)
echo "site $SITE_NAME $SITE, tenant $TENANT"

# Instance type and its machines.
IT=$(named "instance/type?siteId=$SITE" "$PREFIX")
if [ -z "$IT" ]; then
  IT=$(api POST instance/type "$(jq -n --arg n "$PREFIX" --arg s "$SITE" \
    '{name: $n, siteId: $s, description: "elemental-deploy lab (machine-a-tron hosts)"}')" | jq -r .id)
fi
have=$(api GET "machine?siteId=$SITE&instanceTypeId=$IT&pageSize=100" | jq length)
if [ "$have" -lt "$COUNT" ]; then
  ids=$(api GET "machine?siteId=$SITE&hasInstanceType=false&status=Ready&pageSize=$((COUNT - have))" | jq -c '[.[].id]')
  [ "$(echo "$ids" | jq length)" -eq $((COUNT - have)) ] || { echo "Not enough Ready machines without an instance type" >&2; exit 1; }
  api POST "instance/type/$IT/machine" "$(jq -n --argjson m "$ids" '{machineIds: $m}')" >/dev/null
fi
echo "instance type $PREFIX $IT: $(api GET "machine?siteId=$SITE&instanceTypeId=$IT&pageSize=100" | jq length) machines"

# allocate NAME TYPE RESOURCE VALUE: the allocation's constraint's derived resource (or nothing).
allocate() {
  local id
  id=$(named "allocation?siteId=$SITE" "$1")
  if [ -z "$id" ]; then
    id=$(api POST allocation "$(jq -n --arg n "$1" --arg s "$SITE" --arg t "$TENANT" --arg rt "$2" \
      --arg r "$3" --argjson c "$4" '{name: $n, siteId: $s, tenantId: $t,
        allocationConstraints: [{resourceType: $rt, resourceTypeId: $r, constraintType: "Reserved", constraintValue: $c}]}')" |
      jq -r .id)
  fi
  api GET "allocation/$id" | jq -r '.allocationConstraints[0].derivedResourceId // empty'
}
allocate "$PREFIX-machines" InstanceType "$IT" "$COUNT" >/dev/null
echo "allocated $COUNT $PREFIX machines to the tenant"

# The provider's IPv4 block, and the tenant's /24 of it.
IPB=$(named "ipblock?siteId=$SITE" "$PREFIX-v4")
if [ -z "$IPB" ]; then
  IPB=$(api POST ipblock "$(jq -n --arg n "$PREFIX-v4" --arg s "$SITE" --arg p "$BLOCK" \
    '{name: $n, siteId: $s, prefix: $p, prefixLength: 16, protocolVersion: "IPv4", routingType: "DatacenterOnly"}')" | jq -r .id)
fi
TENANT_BLOCK=$(allocate "$PREFIX-v4" IPBlock "$IPB" 24)
[ -n "$TENANT_BLOCK" ] || { echo "The IP block allocation has no derived block for the tenant" >&2; exit 1; }
echo "IP block $BLOCK/16 $IPB, the tenant's /24 $TENANT_BLOCK"

# The tenant's VPC and subnet.
VPC=$(named "vpc?siteId=$SITE" "$PREFIX")
if [ -z "$VPC" ]; then
  VPC=$(api POST vpc "$(jq -n --arg n "$PREFIX" --arg s "$SITE" \
    '{name: $n, siteId: $s, description: "elemental-deploy lab", networkVirtualizationType: "ETHERNET_VIRTUALIZER"}')" | jq -r .id)
fi
wait_ready VPC "vpc/$VPC"
SUBNET=$(named "subnet?vpcId=$VPC" "$PREFIX")
if [ -z "$SUBNET" ]; then
  SUBNET=$(api POST subnet "$(jq -n --arg n "$PREFIX" --arg v "$VPC" --arg b "$TENANT_BLOCK" \
    '{name: $n, vpcId: $v, ipv4BlockId: $b, prefixLength: 26}')" | jq -r .id)
fi
wait_ready Subnet "subnet/$SUBNET"
echo "VPC $VPC, subnet $SUBNET"

# The operating system: a raw iPXE script (machine-a-tron does not run it). Stage B registers
# the Elemental netboot installer as a templated iPXE OS instead. allowOverride: each instance
# brings its own user data (the Ignition config).
OS=$(named operating-system "$PREFIX")
if [ -z "$OS" ]; then
  script=$'#!ipxe\nkernel ${base-url}/elemental/vmlinuz root=live:${base-url}/elemental/installer.iso rd.live.overlay.overlayfs=1 rd.neednet=1 ip=dhcp ignition.platform.id=metal\ninitrd ${base-url}/elemental/initrd\nboot\n'
  OS=$(api POST operating-system "$(jq -n --arg n "$PREFIX" --arg t "$TENANT" --arg s "$script" \
    '{name: $n, tenantId: $t, description: "Elemental installer (lab placeholder)", ipxeScript: $s,
      isCloudInit: false, allowOverride: true, phoneHomeEnabled: false}')" | jq -r .id)
fi
echo "operating system $PREFIX $OS"

cat >"$here/state/mat.env" <<EOF
# Made by 30-tenant-mat.sh: machine-a-tron hosts on real NICo, for 31-cluster-mat.sh.
NICO_ENDPOINT=$API
NICO_ORG=$ORG
NICO_VPC=$VPC
NICO_SUBNET=$SUBNET
NICO_ARCH=arm64
INSTANCE_TYPE=$IT
OS_ID=$OS
EOF
echo "Wrote $here/state/mat.env"

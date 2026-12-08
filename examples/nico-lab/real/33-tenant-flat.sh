#!/usr/bin/env bash
# Stage B, where you deploy from: the tenant side of NICo's zero-DPU model for the servers that
# 32-expected-machines.sh brought to Ready, and state/bm.env for 34-cluster-bm.sh.
#   - as provider: an instance type with the Ready machines, allocated to the tenant;
#   - as tenant: a Flat VPC. Instances on it take autoNetwork: an address on the HostInband
#     network their NIC is on, no subnet;
#   - as operator: that HostInband network (lab-inband) bound to the Flat VPC. Neither the REST
#     API nor nicocli does this: nico-admin-cli on nico-ctl does (over ssh, NICO_SSH);
#   - as tenant: the Elemental installer as a templated iPXE operating system (NICo's
#     kernel-initrd template), from the image 02-image.sh built for stage B (IMAGE_NAME), served
#     by the lab host (03-pxe.sh) and fetched by the servers directly (RemoteOnly).
# Safe to run again: it finds what it made before by name.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
. "$here/../lab.env"
. "$here/real.env"
API=${NICO_API:-http://localhost:18388}
ORG=${NICO_REAL_ORG:-test-org}
SITE_NAME=${SITE_NAME:-local-dev-site}
PREFIX=${PREFIX:-elemental-bm}
IMAGE_NAME=${IMAGE_NAME:-elemental-nico-real}
NICO_SSH=${NICO_SSH:-$NICO_USER@$NICO_IP}
CREDS=${NICO_CREDENTIALS:-$HOME/.config/elemental-deploy/nico.yaml}
mkdir -p "$here/state"
. "$here/nico-rest.sh"

# nico-admin-cli in the nico-api pod, as the dev stack's own client.
admin() {
  # kubectl is in ~/.local/bin there, which a non-interactive ssh session has not on its PATH.
  ssh -o LogLevel=ERROR "$NICO_SSH" 'PATH=$HOME/.local/bin:$PATH' kubectl --context kind-nico -n nico-system exec deploy/nico-api -c nico-api -- \
    nico-admin-cli --format json -a https://nico-api.nico-system.svc.cluster.local:1079 \
    --root-ca-path /var/run/secrets/spiffe.io/ca.crt --client-cert-path /var/run/secrets/spiffe.io/tls.crt \
    --client-key-path /var/run/secrets/spiffe.io/tls.key "$@"
}

SITE=$(named site "$SITE_NAME")
[ -n "$SITE" ] || { echo "No site called $SITE_NAME" >&2; exit 1; }
TENANT=$(api GET tenant/current | jq -r .id)
echo "site $SITE_NAME $SITE, tenant $TENANT"

# The installer image, before anything is made: its metadata says what to boot.
meta=$(curl -fsS "$PXE_URL/public/blobs/$IMAGE_NAME.json") ||
  { echo "No $PXE_URL/public/blobs/$IMAGE_NAME.json: build the image (README, stage B) and run 03-pxe.sh" >&2; exit 1; }
kernel=$PXE_URL/public/blobs/$(echo "$meta" | jq -r .netboot.kernel)
initrd=$PXE_URL/public/blobs/$(echo "$meta" | jq -r .netboot.initrd)
params=$(echo "$meta" | jq -r '.netboot.cmdline // empty')
[ -n "$params" ] || params="root=live:$(echo "$meta" | jq -r .netboot.isoURL) rd.live.overlay.overlayfs=1 rd.neednet=1"
case $params in *console=*) ;; *) params="$params console=ttyS0" ;; esac
curl -fsS -o /dev/null -r 0-0 "$kernel" || { echo "The installer's kernel is not served at $kernel" >&2; exit 1; }

# Instance type and its machines: the site's Ready machines without one (stage B's servers).
IT=$(named "instance/type?siteId=$SITE" "$PREFIX")
if [ -z "$IT" ]; then
  IT=$(api POST instance/type "$(jq -n --arg n "$PREFIX" --arg s "$SITE" \
    '{name: $n, siteId: $s, description: "elemental-deploy lab: libvirt servers without DPUs"}')" | jq -r .id)
fi
have=$(api GET "machine?siteId=$SITE&instanceTypeId=$IT&pageSize=100" | jq length)
if [ "$have" -lt "$BM_HOSTS" ]; then
  ids=$(api GET "machine?siteId=$SITE&hasInstanceType=false&status=Ready&pageSize=$((BM_HOSTS - have))" | jq -c '[.[].id]')
  [ "$(echo "$ids" | jq length)" -eq $((BM_HOSTS - have)) ] ||
    { echo "Fewer than $BM_HOSTS Ready machines without an instance type: run 32-expected-machines.sh" >&2; exit 1; }
  api POST "instance/type/$IT/machine" "$(jq -n --argjson m "$ids" '{machineIds: $m}')" >/dev/null
fi
echo "instance type $PREFIX $IT: $(api GET "machine?siteId=$SITE&instanceTypeId=$IT&pageSize=100" | jq length) machines"
if [ -z "$(named "allocation?siteId=$SITE" "$PREFIX-machines")" ]; then
  api POST allocation "$(jq -n --arg n "$PREFIX-machines" --arg s "$SITE" --arg t "$TENANT" --arg r "$IT" \
    --argjson c "$BM_HOSTS" '{name: $n, siteId: $s, tenantId: $t,
      allocationConstraints: [{resourceType: "InstanceType", resourceTypeId: $r, constraintType: "Reserved", constraintValue: $c}]}')" >/dev/null
fi
echo "allocated $BM_HOSTS $PREFIX machines to the tenant"
# Instances on chosen machines (deploy.yaml hosts: [{machine: <id>}]) need the tenant's
# targeted instance creation capability, on its account with the provider.
"$here/nico.sh" allow-targeted | grep -E '^(The |chosen)' | sed 's/^/  /'

# The Flat VPC, and the HostInband network bound to it.
VPC=$(named "vpc?siteId=$SITE" "$PREFIX")
if [ -z "$VPC" ]; then
  VPC=$(api POST vpc "$(jq -n --arg n "$PREFIX" --arg s "$SITE" \
    '{name: $n, siteId: $s, description: "elemental-deploy lab (zero-DPU servers)", networkVirtualizationType: "FLAT"}')" | jq -r .id)
fi
wait_ready VPC "vpc/$VPC"
segments=$(admin network-segment show)
# A segment: {id, config: {vpc_id, ...}, ...}, its name in a nested object.
seg=$(echo "$segments" | jq -r '[.network_segments[] | select(any(.. | objects; .name? == "lab-inband"))][0] | .id // empty')
[ -n "$seg" ] || { echo "NICo has no HostInband network lab-inband: run 22-nico-site.sh" >&2; exit 1; }
bound=$(echo "$segments" | jq -r '[.network_segments[] | select(any(.. | objects; .name? == "lab-inband"))][0] | .config.vpc_id // empty')
if [ "$bound" != "$VPC" ]; then
  # The REST layer owns this site's VPCs: nico-admin-cli wants the acknowledgment that a change
  # outside it is meant (a lab: the REST API cannot bind HostInband networks).
  admin --cloud-unsafe-op=nico-lab network-segment attach-vpc --id "$seg" --vpc-id "$VPC" >/dev/null
  bound=$(admin network-segment show | jq -r '[.network_segments[] | select(any(.. | objects; .name? == "lab-inband"))][0] | .config.vpc_id // empty')
  [ "$bound" = "$VPC" ] || { echo "lab-inband is not bound to the VPC after attach-vpc (bound to: ${bound:-none})" >&2; exit 1; }
fi
echo "Flat VPC $VPC, HostInband network lab-inband $seg bound to it"

# The Elemental installer: kernel-initrd template, kernel and initrd from the lab host.
OS=$(named operating-system "$PREFIX")
if [ -z "$OS" ]; then
  tid=$(api GET "ipxe-template?siteId=$SITE" | jq -r '[.[] | select(.name == "kernel-initrd")][0].id // empty')
  [ -n "$tid" ] || { echo "The site has no kernel-initrd iPXE template" >&2; exit 1; }
  OS=$(api POST operating-system "$(jq -n --arg n "$PREFIX" --arg s "$SITE" --arg t "$tid" \
    --arg p "$params" --arg k "$kernel" --arg i "$initrd" '{
      name: $n, description: "Elemental installer (SLES + RKE2), netboot", siteIds: [$s], ipxeTemplateId: $t,
      ipxeTemplateParameters: [{name: "kernel_params", value: $p}],
      ipxeTemplateArtifacts: [{name: "kernel", url: $k, cacheStrategy: "RemoteOnly"},
                              {name: "initrd", url: $i, cacheStrategy: "RemoteOnly"}],
      phoneHomeEnabled: false, allowOverride: true}')" | jq -r .id)
fi
wait_ready "Operating system" "operating-system/$OS" 24
echo "operating system $PREFIX $OS: kernel $kernel"
echo "  kernel_params: $params"

cat >"$here/state/bm.env" <<EOF
# Made by 33-tenant-flat.sh: the lab's servers on real NICo, for 34-cluster-bm.sh.
NICO_ENDPOINT=$API
NICO_ORG=$ORG
NICO_VPC=$VPC
NICO_SUBNET=
NICO_ARCH=
INSTANCE_TYPE=$IT
OS_ID=$OS
HOSTS=$BM_HOSTS
EOF
echo "Wrote $here/state/bm.env. Next: ./34-cluster-bm.sh <directory>"

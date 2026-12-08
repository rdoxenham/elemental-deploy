#!/usr/bin/env bash
# NICo's REST API from where you deploy, as a tenant (and, for the lab network, as its operator).
# Credentials: ~/.config/elemental-deploy/nico.yaml (README: "Credentials for the real REST API"),
# with nico-ctl's ports 18388 and 18082 on localhost.
#
# Look:
#   nico.sh machines            every machine of the site: status, server, serial, instance type, instance
#   nico.sh types               instance types, with their machines and how many are free
#   nico.sh vpcs                VPCs, with their type and instances
#   nico.sh os                  operating systems
#   nico.sh tenant              the tenant, and whether it may place instances on chosen machines
#   nico.sh instances [vpc]     instances of a VPC (default VPC_NAME): name, status, machine, address
#   nico.sh get <path>          any GET below /v2/org/<org>/nico/, as JSON (e.g. get site)
# Make:
#   nico.sh vpc-create <name>   a Flat VPC, with the lab network (HostInband lab-inband) bound to it
#                               (moved from another VPC that has no instances; over ssh to nico-ctl)
#   nico.sh os-create <name>    the Elemental installer from the lab host (03-pxe.sh) as a templated
#                               iPXE operating system (image IMAGE_NAME, default elemental-nico-real)
#   nico.sh allow-targeted      (provider) let the tenant place instances on chosen machines
#                               (init --control-plane-hosts, --pool <name>=<id>,<id>, hostSelector)
# Remove:
#   nico.sh vpc-delete <name>   a VPC without instances, and not serving the lab network (vpc-create
#                               another first); waits until NICo has removed it
#   nico.sh os-delete <name>    an operating system
# For deploy.yaml:
#   nico.sh info                endpoint, org, VPC, operating system, instance type, as KEY=value
#                               lines (eval "$(nico.sh info)")
#   nico.sh pick [N]            N (default 3) free Ready machines of the instance type, one per line
#
# VPC_NAME, OS_NAME and TYPE_NAME (default: PREFIX, elemental-bm, the names 33-tenant-flat.sh used)
# select by name. NICO_API (http://localhost:18388), NICO_REAL_ORG (test-org), SITE_NAME
# (local-dev-site), NICO_USER (your user on nico-ctl) as elsewhere.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
. "$here/../lab.env"
. "$here/real.env"
API=${NICO_API:-http://localhost:18388}
ORG=${NICO_REAL_ORG:-test-org}
SITE_NAME=${SITE_NAME:-local-dev-site}
PREFIX=${PREFIX:-elemental-bm}
VPC_NAME=${VPC_NAME:-$PREFIX}
OS_NAME=${OS_NAME:-$PREFIX}
TYPE_NAME=${TYPE_NAME:-$PREFIX}
IMAGE_NAME=${IMAGE_NAME:-elemental-nico-real}
NICO_SSH=${NICO_SSH:-$NICO_USER@$NICO_IP}
CREDS=${NICO_CREDENTIALS:-$HOME/.config/elemental-deploy/nico.yaml}

usage() { awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "$0"; exit "${1:-0}"; }
[ $# -gt 0 ] || usage 1
case $1 in -h|--help|help) usage ;; esac
. "$here/nico-rest.sh"

die() { echo "$*" >&2; exit 1; }
table() { if command -v column >/dev/null; then column -t -s "$(printf '\t')"; else cat; fi; }
# all PATH: every page of a list (PATH with its query, without pagination).
all() {
  local page=1 size=100 out="[]" got
  while :; do
    case $1 in *\?*) sep="&" ;; *) sep="?" ;; esac
    got=$(api GET "$1${sep}pageSize=$size&pageNumber=$page")
    out=$(jq -s '.[0] + .[1]' <(echo "$out") <(echo "$got"))
    [ "$(echo "$got" | jq length)" -lt "$size" ] && break
    page=$((page + 1))
  done
  echo "$out"
}
site() { local id; id=$(named site "$SITE_NAME"); [ -n "$id" ] || die "No site called $SITE_NAME"; echo "$id"; }
vpc_id() { named "vpc?siteId=$1" "$2"; }
type_id() { named "instance/type?siteId=$1" "$2"; }
# nico-admin-cli in the nico-api pod on nico-ctl (kubectl is in ~/.local/bin there).
admin() {
  ssh -o LogLevel=ERROR "$NICO_SSH" 'PATH=$HOME/.local/bin:$PATH' kubectl --context kind-nico -n nico-system \
    exec deploy/nico-api -c nico-api -- nico-admin-cli --format json \
    -a https://nico-api.nico-system.svc.cluster.local:1079 --root-ca-path /var/run/secrets/spiffe.io/ca.crt \
    --client-cert-path /var/run/secrets/spiffe.io/tls.crt --client-key-path /var/run/secrets/spiffe.io/tls.key \
    "$@" 2> >(grep -v 'IGNORING SERVER CERT' >&2)
}
lab_inband='[.network_segments[] | select(any(.. | objects; .name? == "lab-inband"))][0]'
# http_status PATH: the HTTP status of a GET (404 when gone).
http_status() {
  curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $TOKEN" "$base/$1"
}
# wait_gone KIND PATH: until a GET says 404 (5 minutes at most).
wait_gone() {
  local i
  for i in $(seq 60); do
    case $(http_status "$2") in
      404) return ;;
      401) login ;;
    esac
    sleep 5
  done
  die "$1 still exists after 5 minutes"
}

case $1 in
  machines)
    s=$(site)
    all "machine?siteId=$s" | jq -r '
      ["MACHINE", "STATUS", "SERVER", "SERIAL", "INSTANCE TYPE", "INSTANCE"],
      (sort_by(.labels["lab.nico/server"] // .id)[] |
        [.id, .status, (.labels["lab.nico/server"] // "-"), (.serialNumber // "-"),
         (.instanceTypeId // "-"), (.instanceId // "-")]) | @tsv' | table
    echo "$(all "machine?siteId=$s" | jq length) machines"
    ;;
  types)
    s=$(site)
    ms=$(all "machine?siteId=$s")
    api GET "instance/type?siteId=$s&pageSize=100" | jq -r --argjson ms "$ms" '
      ["INSTANCE TYPE", "NAME", "MACHINES", "FREE"],
      (.[] | .id as $t | [$ms[] | select(.instanceTypeId == $t)] as $m |
        [.id, .name, ($m | length),
         ([$m[] | select(.status == "Ready" and ((.instanceId // "") == ""))] | length)]) | @tsv' | table
    ;;
  vpcs)
    s=$(site)
    api GET "vpc?siteId=$s&pageSize=100" | jq -r '["VPC", "NAME", "TYPE", "STATUS"],
      (.[] | [.id, .name, (.networkVirtualizationType // "-"), .status]) | @tsv' | table
    ;;
  os)
    api GET "operating-system?pageSize=100" | jq -r '["OPERATING SYSTEM", "NAME", "TYPE", "STATUS"],
      (.[] | [.id, .name, (.type // "-"), .status]) | @tsv' | table
    ;;
  instances)
    s=$(site)
    name=${2:-$VPC_NAME}
    v=$(vpc_id "$s" "$name")
    [ -n "$v" ] || die "No VPC called $name"
    all "instance?vpcId=$v" | jq -r '
      ["INSTANCE", "NAME", "STATUS", "MACHINE", "ADDRESS"],
      (sort_by(.name)[] | [.id, .name, .status, (.machineId // "-"),
        ([.interfaces[]?.ipAddresses[]?] | first // "-")]) | @tsv' | table
    ;;
  vpc-create)
    name=${2:?usage: nico.sh vpc-create <name>}
    s=$(site)
    v=$(vpc_id "$s" "$name")
    if [ -z "$v" ]; then
      v=$(api POST vpc "$(jq -n --arg n "$name" --arg s "$s" \
        '{name: $n, siteId: $s, description: "elemental-deploy lab", networkVirtualizationType: "FLAT"}')" | jq -r .id)
      echo "Created Flat VPC $name: $v"
    else
      echo "Flat VPC $name exists: $v"
    fi
    wait_ready VPC "vpc/$v"
    segments=$(admin network-segment show)
    seg=$(echo "$segments" | jq -r "$lab_inband | .id // empty")
    [ -n "$seg" ] || die "NICo has no HostInband network lab-inband: run 22-nico-site.sh"
    bound=$(echo "$segments" | jq -r "$lab_inband | .config.vpc_id // empty")
    if [ "$bound" != "$v" ]; then
      force=()
      if [ -n "$bound" ]; then
        busy=$(all "instance?vpcId=$bound" | jq length)
        [ "$busy" = 0 ] || die "lab-inband serves VPC $bound, which has $busy instances: destroy that cluster first"
        force=(--force)
      fi
      admin --cloud-unsafe-op=nico-lab network-segment attach-vpc --id "$seg" --vpc-id "$v" ${force[@]+"${force[@]}"} >/dev/null
      bound=$(admin network-segment show | jq -r "$lab_inband | .config.vpc_id // empty")
      [ "$bound" = "$v" ] || die "lab-inband is not bound to $name after attach-vpc"
    fi
    echo "HostInband network lab-inband ($seg) bound to $name: instances get addresses on it (autoNetwork)"
    ;;
  os-create)
    name=${2:?usage: nico.sh os-create <name>}
    s=$(site)
    os=$(named operating-system "$name")
    if [ -z "$os" ]; then
      meta=$(curl -fsS "$PXE_URL/public/blobs/$IMAGE_NAME.json") ||
        die "No $PXE_URL/public/blobs/$IMAGE_NAME.json: build the image and run 03-pxe.sh on the lab host"
      kernel=$PXE_URL/public/blobs/$(echo "$meta" | jq -r .netboot.kernel)
      initrd=$PXE_URL/public/blobs/$(echo "$meta" | jq -r .netboot.initrd)
      params=$(echo "$meta" | jq -r '.netboot.cmdline // empty')
      [ -n "$params" ] || params="root=live:$(echo "$meta" | jq -r .netboot.isoURL) rd.live.overlay.overlayfs=1 rd.neednet=1"
      case $params in *console=*) ;; *) params="$params console=ttyS0" ;; esac
      tid=$(api GET "ipxe-template?siteId=$s" | jq -r '[.[] | select(.name == "kernel-initrd")][0].id // empty')
      [ -n "$tid" ] || die "The site has no kernel-initrd iPXE template"
      os=$(api POST operating-system "$(jq -n --arg n "$name" --arg s "$s" --arg t "$tid" \
        --arg p "$params" --arg k "$kernel" --arg i "$initrd" '{
          name: $n, description: "Elemental installer (SLES + RKE2), netboot", siteIds: [$s], ipxeTemplateId: $t,
          ipxeTemplateParameters: [{name: "kernel_params", value: $p}],
          ipxeTemplateArtifacts: [{name: "kernel", url: $k, cacheStrategy: "RemoteOnly"},
                                  {name: "initrd", url: $i, cacheStrategy: "RemoteOnly"}],
          phoneHomeEnabled: false, allowOverride: true}')" | jq -r .id)
      echo "Created operating system $name: $os"
      echo "  kernel  $kernel"
      echo "  initrd  $initrd"
      echo "  params  $params"
    else
      echo "Operating system $name exists: $os"
    fi
    wait_ready "Operating system" "operating-system/$os" 24
    echo "Operating system $name is Ready"
    ;;
  tenant|allow-targeted)
    t=$(api GET tenant/current | jq -r .id)
    acct=$(api GET "tenant/account?tenantId=$t" | jq -r '.[0].id // empty')
    if [ "$1" = allow-targeted ]; then
      # A capability counts on a Ready tenant account: the provider invites the tenant (creates
      # the account), the tenant accepts (names itself the contact), the provider grants it.
      if [ -z "$acct" ]; then
        p=$(api GET infrastructure-provider/current | jq -r .id)
        acct=$(api POST tenant/account "$(jq -n --arg p "$p" --arg t "$t" \
          '{infrastructureProviderId: $p, tenantId: $t}')" | jq -r .id)
        echo "The provider invited the tenant: account $acct"
      fi
      if [ "$(api GET "tenant/account/$acct" | jq -r .status)" = Invited ]; then
        u=$(api GET user/current | jq -r .id)
        api PATCH "tenant/account/$acct" "$(jq -n --arg u "$u" '{tenantContactId: $u}')" >/dev/null
        echo "The tenant accepted, contact $u"
      fi
      api PATCH "tenant/account/$acct" \
        '{"siteCapabilities": [{"siteIds": [], "targetedInstanceCreation": true}]}' >/dev/null
    fi
    [ -n "$acct" ] || { echo "tenant          $t: no account with the provider (nico.sh allow-targeted makes one)"; exit 0; }
    api GET "tenant/account/$acct" | jq -r --arg t "$t" '
      "tenant          \($t) (org \(.tenantOrg))",
      "account         \(.id), \(.status), provider org \(.infrastructureProviderOrg), \(.allocationCount) allocations",
      (.siteCapabilities[]? | "chosen machines \(if .targetedInstanceCreation then "allowed" else "not allowed" end) on \(if (.siteIds | length) == 0 then "every site" else (.siteIds | join(", ")) end)")'
    ;;
  vpc-delete)
    name=${2:?usage: nico.sh vpc-delete <name>}
    s=$(site)
    v=$(vpc_id "$s" "$name")
    [ -n "$v" ] || die "No VPC called $name"
    busy=$(all "instance?vpcId=$v" | jq length)
    [ "$busy" = 0 ] || die "VPC $name has $busy instances: destroy that cluster first"
    bound=$(admin network-segment show | jq -r "$lab_inband | .config.vpc_id // empty")
    [ "$bound" != "$v" ] || die "VPC $name serves the lab network: nico.sh vpc-create <another> first, which moves it"
    api DELETE "vpc/$v" >/dev/null
    wait_gone VPC "vpc/$v"
    echo "Deleted VPC $name ($v)"
    ;;
  os-delete)
    name=${2:?usage: nico.sh os-delete <name>}
    os=$(named operating-system "$name")
    [ -n "$os" ] || die "No operating system called $name"
    api DELETE "operating-system/$os" >/dev/null
    wait_gone "Operating system" "operating-system/$os"
    echo "Deleted operating system $name ($os)"
    ;;
  info)
    s=$(site)
    v=$(vpc_id "$s" "$VPC_NAME")
    os=$(named operating-system "$OS_NAME")
    it=$(type_id "$s" "$TYPE_NAME")
    [ -n "$v" ] || die "No VPC called $VPC_NAME: nico.sh vpc-create $VPC_NAME"
    [ -n "$os" ] || die "No operating system called $OS_NAME: nico.sh os-create $OS_NAME"
    [ -n "$it" ] || die "No instance type called $TYPE_NAME: nico.sh types"
    printf 'NICO_ENDPOINT=%s\nNICO_ORG=%s\nNICO_SITE=%s\nNICO_VPC=%s\nOS_ID=%s\nINSTANCE_TYPE=%s\n' \
      "$API" "$ORG" "$s" "$v" "$os" "$it"
    ;;
  pick)
    n=${2:-3}
    s=$(site)
    it=$(type_id "$s" "$TYPE_NAME")
    [ -n "$it" ] || die "No instance type called $TYPE_NAME: nico.sh types"
    ids=$(all "machine?siteId=$s&instanceTypeId=$it&status=Ready" |
      jq -r '[.[] | select((.instanceId // "") == "")] | sort_by(.labels["lab.nico/server"] // .id) | .[].id')
    have=$(printf '%s' "$ids" | grep -c . || true)
    [ "$have" -ge "$n" ] || die "Only $have Ready machines of instance type $TYPE_NAME are free, not $n"
    printf '%s\n' "$ids" | head -n "$n"
    ;;
  get)
    [ $# -ge 2 ] || usage 1
    api GET "${2#/}" | jq .
    ;;
  *) usage 1 ;;
esac

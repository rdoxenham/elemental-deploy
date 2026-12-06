#!/usr/bin/env bash
# Removes what elemental3-deploy created in an OCI compartment and region: resources tagged
# elemental-managed-by=elemental-deploy (instances and their boot volumes, network load
# balancers, reserved public IPs, build buckets and images, VCNs with everything in them),
# images uploaded by "image upload" (tagged elemental-image), and leftover elemental-upload-*
# buckets. Untagged resources are never touched, so it is safe in a shared compartment.
#
# Usage: oci-cleanup.sh <compartment OCID> [region]           list what would be deleted
#        oci-cleanup.sh <compartment OCID> [region] --delete  delete it (asks for confirmation)
#
# Region: default the profile's. Profile: $OCI_CLI_PROFILE, default DEFAULT; session token
# profiles (oci session authenticate) are detected.
set -uo pipefail

COMPARTMENT=${1:-}
REGION=${2:-}
MODE=${3:-}
if [ "$REGION" = "--delete" ]; then MODE=--delete; REGION=; fi
if [[ "$COMPARTMENT" != ocid1.compartment.* && "$COMPARTMENT" != ocid1.tenancy.* ]] || { [ -n "$MODE" ] && [ "$MODE" != "--delete" ]; }; then
  sed -n '2,14p' "$0" | sed 's/^# \{0,1\}//'
  exit 2
fi

PROFILE=${OCI_CLI_PROFILE:-DEFAULT}
CONFIG=${OCI_CLI_CONFIG_FILE:-$HOME/.oci/config}
profile_value() { # <key>: the profile's value in the OCI config
  awk -v p="[$PROFILE]" -v k="$1" '$0 == p {s = 1; next} /^\[/ {s = 0} s && $0 ~ "^"k"[ ]*=" {sub(/^[^=]*=[ ]*/, ""); print; exit}' "$CONFIG"
}
[ -n "$(profile_value security_token_file)" ] && export OCI_CLI_AUTH=security_token
REGION=${REGION:-$(profile_value region)}
export OCI_CLI_PROFILE=$PROFILE OCI_CLI_REGION=$REGION

# ids <filter> <oci list command...>: the IDs of what the list returns that passes the JMESPath
# filter, space separated. Lists answer data or data.items; empty lists print nothing.
ids() {
  local filter=$1
  shift
  oci "$@" --all --query "join(' ', (data.items || data)[?$filter].id || \`[]\`)" --raw-output 2>/dev/null
}
OURS='"freeform-tags"."elemental-managed-by" == '"'"'elemental-deploy'"'"''
LIVE='!contains(['"'"'TERMINATED'"'"', '"'"'TERMINATING'"'"', '"'"'DELETED'"'"', '"'"'DELETING'"'"'], "lifecycle-state")'
C=(--compartment-id "$COMPARTMENT")

echo "Compartment $COMPARTMENT, region $REGION, profile $PROFILE${OCI_CLI_AUTH:+ (session token)}"
oci iam compartment get --compartment-id "$COMPARTMENT" --query 'data.name' --raw-output >/dev/null 2>&1 \
  || oci iam tenancy get --tenancy-id "$COMPARTMENT" --query 'data.name' --raw-output >/dev/null 2>&1 \
  || { echo "Cannot read the compartment: check the profile and its session (oci session validate)" >&2; exit 1; }

# Each kind: "<label>|<filter>|<list command>|<delete command, the ID appended>"
KINDS=(
  "instances (and their boot volumes)|$OURS && $LIVE|compute instance list|compute instance terminate --preserve-boot-volume false --force --wait-for-state TERMINATED --instance-id"
  "network load balancers|$OURS && $LIVE|nlb network-load-balancer list|nlb network-load-balancer delete --force --wait-for-state SUCCEEDED --network-load-balancer-id"
  "reserved public IPs|$OURS && $LIVE|network public-ip list --scope REGION --lifetime RESERVED|network public-ip delete --force --public-ip-id"
  "images|($OURS || \"freeform-tags\".\"elemental-image\" != \`null\`) && $LIVE|compute image list|compute image delete --force --image-id"
  "boot volumes|$OURS && $LIVE|bv boot-volume list|bv boot-volume delete --force --boot-volume-id"
)

buckets() { # names of our buckets: tagged, or elemental-upload-* (no tags)
  local all name
  all=$(oci os bucket list "${C[@]}" --all --fields tags --query "join(' ', data[?$OURS || starts_with(name, 'elemental-upload-')].name || \`[]\`)" --raw-output 2>/dev/null)
  for name in $all; do echo "$name"; done
}
vcns() { ids "$OURS && $LIVE" network vcn list "${C[@]}"; }

inventory() {
  TOTAL=0
  local kind label filter list n found
  for kind in "${KINDS[@]}"; do
    IFS='|' read -r label filter list _ <<<"$kind"
    # shellcheck disable=SC2086
    found=$(ids "$filter" $list "${C[@]}")
    n=$(wc -w <<<"$found")
    [ "$n" -gt 0 ] && { echo "  $label: $n"; for id in $found; do echo "    $id"; done; }
    TOTAL=$((TOTAL + n))
  done
  found=$(buckets)
  n=$(wc -w <<<"$found")
  [ "$n" -gt 0 ] && { echo "  buckets: $n"; for b in $found; do echo "    $b"; done; }
  TOTAL=$((TOTAL + n))
  found=$(vcns)
  n=$(wc -w <<<"$found")
  [ "$n" -gt 0 ] && { echo "  VCNs (with their subnets, gateways, route tables, security lists and groups): $n"; for v in $found; do echo "    $v"; done; }
  TOTAL=$((TOTAL + n))
}

delete_bucket() {
  local b=$1 par
  for par in $(ids '`true`' os preauth-request list --bucket-name "$b"); do
    oci os preauth-request delete --bucket-name "$b" --par-id "$par" --force >/dev/null 2>&1
  done
  oci os bucket delete --bucket-name "$b" --empty --force >/dev/null 2>&1 || echo "  could not delete bucket $b yet"
}

delete_vcn() {
  local v=$1 id default_rt default_sl
  default_rt=$(oci network vcn get --vcn-id "$v" --query 'data."default-route-table-id"' --raw-output 2>/dev/null)
  default_sl=$(oci network vcn get --vcn-id "$v" --query 'data."default-security-list-id"' --raw-output 2>/dev/null)
  for id in $(ids "$LIVE" network subnet list "${C[@]}" --vcn-id "$v"); do
    oci network subnet delete --subnet-id "$id" --force --wait-for-state TERMINATED >/dev/null 2>&1 || echo "  could not delete subnet $id yet"
  done
  for id in $(ids "$LIVE" network nsg list "${C[@]}" --vcn-id "$v"); do
    oci network nsg delete --nsg-id "$id" --force --wait-for-state TERMINATED >/dev/null 2>&1 || echo "  could not delete NSG $id yet"
  done
  # Route rules point at the gateways: clear the default table, delete the others.
  [ -n "$default_rt" ] && oci network route-table update --rt-id "$default_rt" --route-rules '[]' --force >/dev/null 2>&1
  for id in $(ids "$LIVE" network route-table list "${C[@]}" --vcn-id "$v"); do
    [ "$id" = "$default_rt" ] && continue
    oci network route-table delete --rt-id "$id" --force --wait-for-state TERMINATED >/dev/null 2>&1 || echo "  could not delete route table $id yet"
  done
  for id in $(ids "$LIVE" network security-list list "${C[@]}" --vcn-id "$v"); do
    [ "$id" = "$default_sl" ] && continue
    oci network security-list delete --security-list-id "$id" --force --wait-for-state TERMINATED >/dev/null 2>&1 || echo "  could not delete security list $id yet"
  done
  for id in $(ids "$LIVE" network internet-gateway list "${C[@]}" --vcn-id "$v"); do
    oci network internet-gateway delete --ig-id "$id" --force --wait-for-state TERMINATED >/dev/null 2>&1 || echo "  could not delete internet gateway $id yet"
  done
  for id in $(ids "$LIVE" network nat-gateway list "${C[@]}" --vcn-id "$v"); do
    oci network nat-gateway delete --nat-gateway-id "$id" --force --wait-for-state TERMINATED >/dev/null 2>&1 || echo "  could not delete NAT gateway $id yet"
  done
  for id in $(ids "$LIVE" network service-gateway list "${C[@]}" --vcn-id "$v"); do
    oci network service-gateway delete --service-gateway-id "$id" --force --wait-for-state TERMINATED >/dev/null 2>&1 || echo "  could not delete service gateway $id yet"
  done
  oci network vcn delete --vcn-id "$v" --force --wait-for-state TERMINATED >/dev/null 2>&1 || echo "  could not delete VCN $v yet"
}

echo "Created by elemental3-deploy:"
inventory
if [ "$TOTAL" -eq 0 ]; then
  echo "  none"
  exit 0
fi
if [ "$MODE" != "--delete" ]; then
  echo "Run again with --delete to remove them."
  exit 0
fi
read -r -p "Type 'delete' to remove all of the above: " answer
[ "$answer" = "delete" ] || { echo "Not deleted."; exit 1; }

# Two passes: something still in use when its turn came goes on the second.
for pass in 1 2; do
  for kind in "${KINDS[@]}"; do
    IFS='|' read -r label filter list del <<<"$kind"
    # shellcheck disable=SC2086
    found=$(ids "$filter" $list "${C[@]}")
    [ -z "$found" ] && continue
    echo "Deleting $label (pass $pass)"
    for id in $found; do
      # shellcheck disable=SC2086
      oci $del "$id" >/dev/null 2>&1 || echo "  could not delete $id yet"
    done
  done
  for b in $(buckets); do
    echo "Deleting bucket $b (pass $pass)"
    delete_bucket "$b"
  done
  for v in $(vcns); do
    echo "Deleting VCN $v and its contents (pass $pass)"
    delete_vcn "$v"
  done
done

echo "Left over:"
inventory
if [ "$TOTAL" -eq 0 ]; then
  echo "  none: nothing elemental3-deploy created remains in this compartment and region."
else
  echo "Some resources remain (above): run the script again, or remove them in the console."
  exit 1
fi

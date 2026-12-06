#!/usr/bin/env bash
# Removes every billable Compute Engine and Cloud Storage resource from a Google Cloud project used
# for testing: instances, disks, snapshots, custom images, load balancers, addresses, Cloud NAT,
# firewall rules, networks and buckets. Meant for a dedicated test project: it does not look at
# labels, it deletes everything of those kinds in the project. The "default" network and its
# firewall rules (free) are kept.
#
# Usage: gcp-cleanup.sh <project>          list what would be deleted
#        gcp-cleanup.sh <project> --delete delete it (asks you to type the project ID)
#
# Uses gcloud's configuration, or the one in $CLOUDSDK_CONFIG (for a cloud.profile of
# elemental3-deploy: CLOUDSDK_CONFIG=~/.config/gcloud-<profile>).
set -uo pipefail

PROJECT=${1:-}
MODE=${2:-}
if [ -z "$PROJECT" ] || { [ -n "$MODE" ] && [ "$MODE" != "--delete" ]; }; then
  sed -n '2,12p' "$0" | sed 's/^# \{0,1\}//'
  exit 2
fi

gc() { gcloud --project "$PROJECT" --quiet "$@"; }

echo "Project: $PROJECT (account: $(gcloud config get account 2>/dev/null), config: ${CLOUDSDK_CONFIG:-the default})"
gc projects describe "$PROJECT" --format='value(projectId)' >/dev/null || { echo "Cannot read project $PROJECT" >&2; exit 1; }

# Kinds in deletion order (dependents first): "<label>|<list command>|<delete command>|<list flags>"
KINDS=(
  "forwarding rules|compute forwarding-rules|compute forwarding-rules|"
  "target pools|compute target-pools|compute target-pools|"
  "backend services|compute backend-services|compute backend-services|"
  "health checks|compute health-checks|compute health-checks|"
  "instance groups|compute instance-groups unmanaged|compute instance-groups unmanaged|"
  "instances|compute instances|compute instances|"
  "disks|compute disks|compute disks|"
  "snapshots|compute snapshots|compute snapshots|"
  "images|compute images|compute images|--no-standard-images"
  "addresses|compute addresses|compute addresses|"
  "routers (and Cloud NAT)|compute routers|compute routers|"
  "firewall rules|compute firewall-rules|compute firewall-rules|--filter=-network~/networks/default$"
  "subnets|compute networks subnets|compute networks subnets|--filter=-network~/networks/default$"
  "networks|compute networks|compute networks|--filter=-name=default"
)

list() { # <list command> <flags>
  # shellcheck disable=SC2086
  gc $1 list $2 --format='value(uri())' 2>/dev/null
}

buckets() { gc storage buckets list --format='value(name)' 2>/dev/null; }

# Prints the resources and sets TOTAL to their number.
inventory() {
  local total=0 kind label cmd flags uris n
  for kind in "${KINDS[@]}"; do
    IFS='|' read -r label cmd _ flags <<<"$kind"
    uris=$(list "$cmd" "$flags")
    n=$(printf '%s' "$uris" | grep -c . || true)
    total=$((total + n))
    [ "$n" -gt 0 ] && { echo "  $label: $n"; printf '%s\n' "$uris" | sed 's|.*/projects/[^/]*/|    |'; }
  done
  uris=$(buckets)
  n=$(printf '%s' "$uris" | grep -c . || true)
  total=$((total + n))
  [ "$n" -gt 0 ] && { echo "  buckets: $n"; printf '%s\n' "$uris" | sed 's|^|    gs://|'; }
  TOTAL=$total
}

echo "Billable resources:"
inventory
if [ "$TOTAL" -eq 0 ]; then
  echo "  none"
  exit 0
fi
if [ "$MODE" != "--delete" ]; then
  echo "Run again with --delete to remove them."
  exit 0
fi

read -r -p "Type the project ID to delete all of the above: " answer
[ "$answer" = "$PROJECT" ] || { echo "Not deleted."; exit 1; }

# Two passes: a resource still in use when its turn came (e.g. a disk of an instance being
# deleted) goes on the second.
for pass in 1 2; do
  for kind in "${KINDS[@]}"; do
    IFS='|' read -r label cmd del flags <<<"$kind"
    uris=$(list "$cmd" "$flags")
    [ -z "$uris" ] && continue
    echo "Deleting $label (pass $pass)"
    while read -r uri; do
      # shellcheck disable=SC2086
      gc $del delete "$uri" >/dev/null 2>&1 || echo "  could not delete ${uri##*/} yet"
    done <<<"$uris"
  done
  for b in $(buckets); do
    echo "Deleting gs://$b (pass $pass)"
    gc storage rm --recursive "gs://$b" >/dev/null 2>&1 || echo "  could not delete gs://$b yet"
  done
done

echo "Left over:"
inventory
if [ "$TOTAL" -eq 0 ]; then
  echo "  none: nothing billable remains in $PROJECT."
else
  echo "Some resources remain (above): run the script again, or delete the project:"
  echo "  gcloud projects delete $PROJECT"
  exit 1
fi

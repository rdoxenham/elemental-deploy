#!/usr/bin/env bash
# On the libvirt host: releases servers, as deleting their NICo instances does: the fake NICo
# powers them off, wipes their disks and frees the machines. Servers without an instance are
# powered off and wiped all the same.
#   usage: 07-reset.sh <server> | --all
set -euo pipefail
cd "$(dirname "$0")"
. ./lab.env
VIRSH="virsh -c qemu:///system"
API=$PXE_URL/v2/org/$NICO_ORG/nico
auth=()
[ -n "${NICO_TOKEN:-}" ] && auth=(-H "Authorization: Bearer $NICO_TOKEN")
if [ "${1:?server name or --all}" = --all ]; then
  names=$(awk '{print $1}' "$STATE/hosts.txt")
else
  names=$1
fi
for name in $names; do
  read -r _ _ ip machine _ < <(awk -v n="$name" '$1==n' "$STATE/hosts.txt")
  inst=$(curl -fsS "${auth[@]}" "$API/machine/$machine" 2>/dev/null \
    | python3 -c 'import json,sys; print(json.load(sys.stdin).get("instanceId") or "")' 2>/dev/null || true)
  if [ -n "$inst" ]; then
    curl -fsS "${auth[@]}" -X DELETE "$API/instance/$inst" >/dev/null
    echo -n "$name: deleting instance $inst"
    until [ "$(curl -s -o /dev/null -w '%{http_code}' "${auth[@]}" "$API/instance/$inst")" = 404 ]; do
      echo -n .
      sleep 2
    done
    echo " done, disk wiped"
    continue
  fi
  $VIRSH domstate "$name" | grep running >/dev/null && $VIRSH destroy "$name" >/dev/null
  rm -rf "$STATE/instances/$ip"
  $VIRSH vol-delete --pool default "$name.qcow2" >/dev/null
  $VIRSH vol-create-as default "$name.qcow2" "${HOST_DISK_GB}G" --format qcow2 >/dev/null
  echo "$name ($ip): no instance; powered off, disk wiped"
done

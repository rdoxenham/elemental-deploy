#!/usr/bin/env bash
# On the libvirt host: creates an instance on one server through the fake NICo's REST API, as
# "nicocli instance create --machine-id ... --operating-system-id ... --user-data ..." would: the
# fake stores the user data, arms the one-time custom iPXE and power-cycles the server. It then
# installs Elemental from the netboot installer, reboots, iPXE exits to the disk, and Ignition
# fetches the user data. For one server by hand; elemental3-deploy apply does this per node.
#   usage: 05-instance.sh <server, e.g. nico-host-0> [ignition.json]
# Without an Ignition file, one is generated: hostname, sshd enabled with root login, root's SSH
# key (SSH_PUBKEY, default the first ~/.ssh/*.pub), optionally ROOT_PASSWORD_HASH for the console.
set -euo pipefail
cd "$(dirname "$0")"
. ./lab.env
name=${1:?server name}
read -r _ _ ip machine _ < <(awk -v n="$name" '$1==n' "$STATE/hosts.txt")
[ -n "${machine:-}" ] || { echo "$name is not in $STATE/hosts.txt (04-hosts.sh)" >&2; exit 1; }
API=$PXE_URL/v2/org/$NICO_ORG/nico
auth=()
[ -n "${NICO_TOKEN:-}" ] && auth=(-H "Authorization: Bearer $NICO_TOKEN")

userdata=$(mktemp)
trap 'rm -f "$userdata"' EXIT
if [ -n "${2:-}" ]; then
  cp "$2" "$userdata"
else
  keyfile=${SSH_PUBKEY:-$(ls ~/.ssh/*.pub | head -n 1)}
  python3 - "$name" "$(cat "$keyfile")" "${ROOT_PASSWORD_HASH:-}" >"$userdata" <<'EOF'
import json, sys, urllib.parse
name, key, pwhash = sys.argv[1], sys.argv[2], sys.argv[3]
data = lambda s: {"source": "data:," + urllib.parse.quote(s)}
root = {"name": "root", "sshAuthorizedKeys": [key]}
if pwhash:  # e.g. from: openssl passwd -6
    root["passwordHash"] = pwhash
print(json.dumps({
    "ignition": {"version": "3.3.0"},
    "passwd": {"users": [root]},
    "storage": {"files": [
        {"path": "/etc/hostname", "mode": 0o644, "overwrite": True, "contents": data(name + "\n")},
        {"path": "/etc/ssh/sshd_config.d/root-login.conf", "mode": 0o600, "overwrite": True,
         "contents": data("PermitRootLogin yes\n")},
        {"path": "/root/.bashrc", "mode": 0o644, "append": [data(
            "# Add RKE2 binaries to PATH and set KUBECONFIG\n"
            "export PATH=$PATH:/var/lib/rancher/rke2/bin\n"
            "export KUBECONFIG=/etc/rancher/rke2/rke2.yaml\n")]},
    ]},
    "systemd": {"units": [{"name": "sshd.service", "enabled": True}]},
}))
EOF
fi

request=$(python3 - "$name" "$machine" "$NICO_VPC" "$OS_ID" "$userdata" <<'EOF'
import json, sys
name, machine, vpc, os_id, userdata = sys.argv[1:]
print(json.dumps({"name": name, "tenantId": "lab-tenant", "vpcId": vpc, "machineId": machine,
                  "operatingSystemId": os_id, "autoNetwork": True, "phoneHomeEnabled": False,
                  "userData": open(userdata).read(), "labels": {"lab.nico/manual": "true"}}))
EOF
)
resp=$(curl -sS "${auth[@]}" -H 'Content-Type: application/json' -d "$request" -w '\n%{http_code}' "$API/instance")
code=${resp##*$'\n'}
body=${resp%$'\n'*}
[ "$code" = 201 ] || { echo "Creating the instance failed ($code): $body" >&2; exit 1; }
python3 -c 'import json,sys; i=json.loads(sys.argv[1]); print("Instance", i["id"], "of", i["name"], "on", i["machineId"], i["status"])' "$body"
echo "$name ($ip) power-cycled with a pending custom iPXE. Follow it:"
echo "  tail -f $STATE/events.log      # boot script, kernel, initrd, ISO, then (after the reboot) exit and user-data"
echo "  virsh -c qemu:///system console $name"

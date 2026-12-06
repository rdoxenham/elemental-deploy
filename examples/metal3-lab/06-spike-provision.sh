#!/usr/bin/env bash
# On the libvirt host: provision one available BareMetalHost with the spike image and a small
# Ignition config as user data. If Ignition reads Ironic's config drive, the node comes up
# with that hostname, the marker file, and root's password / SSH key.
#   usage: 06-spike-provision.sh [host] [ssh public key file]
set -euo pipefail
cd "$(dirname "$0")"
. ./lab.env
export KUBECONFIG=$PWD/metal3.kubeconfig
HOST=${1:-lab-host-0}
KEY=$(cat "${2:-$HOME/.ssh/id_ed25519.pub}" 2>/dev/null || true)
HASH=$(openssl passwd -6 elemental)   # console login: root / elemental (lab only)

kubectl get bmh "$HOST" -o jsonpath='{.status.provisioning.state}{"\n"}'

cat >"/tmp/$HOST.ign" <<JSON
{
  "ignition": {"version": "3.4.0"},
  "passwd": {"users": [{"name": "root", "passwordHash": "$HASH"$( [ -n "$KEY" ] && printf ', "sshAuthorizedKeys": ["%s"]' "$KEY")}]},
  "storage": {"files": [
    {"path": "/etc/hostname", "mode": 420, "overwrite": true, "contents": {"source": "data:,spike-$HOST%0A"}},
    {"path": "/var/lib/elemental-spike", "mode": 420, "overwrite": true, "contents": {"source": "data:,read%20from%20the%20config%20drive%0A"}}
  ]}
}
JSON
kubectl create secret generic "$HOST-userdata" --from-file=userData="/tmp/$HOST.ign" --dry-run=client -o yaml | kubectl apply -f -
rm -f "/tmp/$HOST.ign"

kubectl patch bmh "$HOST" --type merge -p "{\"spec\": {
  \"image\": {\"url\": \"http://$HOST_IP:$IMAGES_PORT/elemental-spike.qcow2\", \"checksum\": \"$(cat images/elemental-spike.qcow2.sha256sum)\", \"checksumType\": \"sha256\", \"format\": \"qcow2\"},
  \"userData\": {\"name\": \"$HOST-userdata\", \"namespace\": \"default\"}
}}"
echo "Provisioning $HOST. Follow it with:"
echo "  kubectl get bmh $HOST -w                 # provisioning -> provisioned"
echo "  virsh -c qemu:///system console $HOST    # the node's console (Ctrl-] to leave)"
echo "Then on the node: hostnamectl; cat /var/lib/elemental-spike"

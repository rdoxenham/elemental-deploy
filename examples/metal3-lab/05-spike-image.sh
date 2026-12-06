#!/usr/bin/env bash
# On the libvirt host: the spike image, an Elemental qcow2 with ignition.platform.id=openstack
# (Ignition then reads its config from the config drive Ironic writes), served over HTTP for
# Ironic to fetch. Rootless podman builds it, as image.mode: build does on libvirt.
#   usage: 05-spike-image.sh <release manifest file>
set -euo pipefail
cd "$(dirname "$0")"
. ./lab.env
MANIFEST=${1:?release manifest file}

work=$PWD/images/spike-config
rm -rf "$work" && mkdir -p "$work"
cp "$MANIFEST" "$work/"
# As image build writes it: Kubernetes, and the chart Elemental requires with it (its
# dependencies are enabled automatically).
cat >"$work/release.yaml" <<YAML
manifestURI: file://./$(basename "$MANIFEST")
components:
  kubernetes: {}
  helm:
    - chart: elemental-lifecycle-manager
YAML
cat >"$work/install.yaml" <<YAML
schema: v0
bootloader: grub
kernelCmdLine: console=ttyS0 ignition.platform.id=openstack
raw:
  diskSize: 10G
YAML

podman run --rm --security-opt label=disable -v "$work:/config" "$ELEMENTAL_IMAGE" \
  customize --type qcow2 --platform linux/amd64
mv "$(ls -t "$work"/image-*.qcow2 | head -n 1)" images/elemental-spike.qcow2
podman unshare rm -rf "$work"
sha256sum images/elemental-spike.qcow2 | cut -d' ' -f1 >images/elemental-spike.qcow2.sha256sum

sudo podman rm -f metal3-lab-images >/dev/null 2>&1 || true
sudo podman run -d --name metal3-lab-images -p "$IMAGES_PORT:80" --security-opt label=disable \
  -v "$PWD/images:/usr/share/nginx/html:ro" docker.io/library/nginx:alpine
sleep 2
curl -fsSI "http://$HOST_IP:$IMAGES_PORT/elemental-spike.qcow2" | head -n 1
echo "Image: http://$HOST_IP:$IMAGES_PORT/elemental-spike.qcow2 sha256 $(cat images/elemental-spike.qcow2.sha256sum)"

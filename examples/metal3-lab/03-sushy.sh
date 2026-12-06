#!/usr/bin/env bash
# On the libvirt host: sushy-tools, a Redfish BMC for every libvirt domain (virtual media
# included), on the lab network's host address. Root podman, for the libvirt socket.
set -euo pipefail
cd "$(dirname "$0")"
. ./lab.env

# The lab network's firewalld zone lets the VMs reach only DNS/DHCP on the host by default.
if command -v firewall-cmd >/dev/null; then
  sudo firewall-cmd --zone=libvirt --add-port=$SUSHY_PORT/tcp --add-port=$IMAGES_PORT/tcp
fi

mkdir -p sushy
cat > sushy/sushy.conf <<CONF
SUSHY_EMULATOR_LISTEN_IP = u'0.0.0.0'
SUSHY_EMULATOR_LISTEN_PORT = $SUSHY_PORT
SUSHY_EMULATOR_SSL_CERT = None
SUSHY_EMULATOR_SSL_KEY = None
SUSHY_EMULATOR_OS_CLOUD = None
SUSHY_EMULATOR_LIBVIRT_URI = u'qemu:///system'
SUSHY_EMULATOR_IGNORE_BOOT_DEVICE = False
SUSHY_EMULATOR_VMEDIA_VERIFY_SSL = False
SUSHY_EMULATOR_BOOT_LOADER_MAP = {
    u'UEFI': {u'x86_64': u'$OVMF_CODE'},
    u'Legacy': {u'x86_64': None}
}
CONF

sudo podman rm -f metal3-lab-sushy >/dev/null 2>&1 || true
sudo podman run -d --name metal3-lab-sushy --net host --security-opt label=disable \
  -v "$PWD/sushy:/etc/sushy:ro" -v /run/libvirt:/run/libvirt \
  quay.io/metal3-io/sushy-tools sushy-emulator --config /etc/sushy/sushy.conf
sleep 3
curl -fsS "http://$HOST_IP:$SUSHY_PORT/redfish/v1/Systems" | head -c 600; echo

#!/usr/bin/env bash
# On the libvirt host: the Elemental installer ISO for NICo, with its netboot kernel and initrd,
# built by "elemental3-deploy image build --provider nico", and the operating system the fake NICo
# boots ($OS_ID), as a NICo templated iPXE OS (kernel-initrd template) would hold it.
#   usage: 02-image.sh <release manifest: a file or a URL, e.g. oci://...> [--enable <extension> ...]
# IMAGE_NAME (default elemental-nico-lab) names it; TENANT_CLOUDINIT_URL is where the installed
# system fetches its Ignition (stage B: real nico-pxe, see real/README.md).
#
# The installed system gets ignition.platform.id=metal and ignition.config.url=<tenant
# user-data URL>: one URL for every server, since nico-pxe answers by source address.
set -euo pipefail
cd "$(dirname "$0")"
. ./lab.env
MANIFEST=${1:?release manifest file or URL}
case $MANIFEST in *://*) RELEASE=$MANIFEST ;; *) RELEASE=file://$(realpath "$MANIFEST") ;; esac
shift
[ -x "$ELEMENTAL_DEPLOY" ] || { echo "No elemental3-deploy at $ELEMENTAL_DEPLOY: make build in the repository, or set ELEMENTAL_DEPLOY" >&2; exit 1; }

mkdir -p "$IMAGES" "$STATE"
name=${IMAGE_NAME:-elemental-nico-lab}
if [ -e "$IMAGES/$name.iso" ]; then
  echo "$IMAGES/$name.iso exists: remove it and $IMAGES/$name-netboot/ to rebuild" >&2
  exit 1
fi
"$ELEMENTAL_DEPLOY" image build --provider nico --release "$RELEASE" "$@" \
  --name "$name" -o "$IMAGES" \
  --install-device "$INSTALL_DEVICE" \
  --netboot-url "$PXE_URL/public/blobs/$name.iso" \
  --config-url "${TENANT_CLOUDINIT_URL}user-data" \
  --kernel-arg rd.neednet=1 --kernel-arg ip=dhcp

# The OS definition: NICo's kernel-initrd template takes the kernel and initrd as artifacts
# and kernel_params as a parameter. The netboot command line fetches the ISO (root=live:...).
python3 - "$IMAGES/$name.json" "$STATE/os-$name.json" "$OS_ID" <<'PY'
import json, sys
md = json.load(open(sys.argv[1]))
nb = md["netboot"]
params = nb["cmdline"] or f"root=live:{nb['isoURL']} rd.live.overlay.overlayfs=1 rd.neednet=1"
if "console=" not in params:
    params += " console=ttyS0"
json.dump({"id": sys.argv[3], "kernel": nb["kernel"], "initrd": nb["initrd"], "kernel_params": params},
          open(sys.argv[2], "w"), indent=2)
print(json.dumps(json.load(open(sys.argv[2])), indent=2))
PY
# The fake NICo boots the default image.
[ "$name" = elemental-nico-lab ] && cp "$STATE/os-$name.json" "$STATE/os.json"
chmod -R a+rX "$IMAGES"

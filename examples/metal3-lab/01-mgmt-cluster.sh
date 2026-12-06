#!/usr/bin/env bash
# On your Mac (where elemental3-deploy runs): the Metal3 management cluster, one node on the
# libvirt host, deployed by elemental3-deploy itself. Its network (named after the cluster) is
# the lab network the fake bare-metal servers join. Ironic gets its address from MetalLB, which
# Elemental installs for the managed API address.
#   usage: 01-mgmt-cluster.sh <release manifest file> [build|prebuilt volume:<name>]
set -euo pipefail
cd "$(dirname "$0")"
. ./lab.env
# elemental3-deploy: $ED, else the one built in this repository, else the one in PATH.
ED=${ED:-$(cd ../.. && pwd)/build/elemental3-deploy}
[ -x "$ED" ] || ED=elemental3-deploy
MANIFEST=${1:?release manifest file, e.g. ../manifests/rancher-rke2-1.37.2.yaml}
: "${LIBVIRT_URI:?set LIBVIRT_URI to the libvirt host, e.g. qemu+ssh://user@kvm-host/system}"
MODE=${2:-build}

"$ED" init --provider libvirt --libvirt-uri "$LIBVIRT_URI" --name "$CLUSTER" \
  --release "file://$(cd "$(dirname "$MANIFEST")" && pwd)/$(basename "$MANIFEST")" --enable cert-manager \
  --control-planes 1 --control-plane-type 4x16 --image-mode "${MODE%% *}" mgmt

sed -i.bak "s|vpcCIDR: .*|vpcCIDR: $NET_PREFIX.0/24|" mgmt/deploy.yaml
if [ "${MODE%% *}" = prebuilt ]; then
  sed -i.bak "s|^  # id: volume:.*|  id: ${MODE#* }|" mgmt/deploy.yaml
fi
rm -f mgmt/deploy.yaml.bak

# Ironic's address, as in the SUSE Edge Metal3 quickstart. Applied by Elemental after the
# charts (MetalLB's CRDs).
mkdir -p mgmt/kubernetes/manifests
cat > mgmt/kubernetes/manifests/ironic-ip.yaml <<YAML
apiVersion: metallb.io/v1beta1
kind: IPAddressPool
metadata:
  name: ironic-ip-pool
  namespace: metallb-system
spec:
  addresses:
    - $IRONIC_IP/32
  serviceAllocation:
    priority: 100
    serviceSelectors:
      - matchExpressions:
          - {key: app.kubernetes.io/name, operator: In, values: [metal3-ironic]}
---
apiVersion: metallb.io/v1beta1
kind: L2Advertisement
metadata:
  name: ironic-ip-pool-l2-adv
  namespace: metallb-system
spec:
  ipAddressPools:
    - ironic-ip-pool
YAML

cd mgmt
# The lab network is behind the libvirt host's NAT: the Mac cannot reach the cluster unless it
# routes the network there (sshuttle -r <host> $NET_PREFIX.0/24). Then WATCH=1 follows it from
# here; otherwise follow it from the libvirt host (02-metal3.sh waits for it).
if [ "${WATCH:-0}" = 1 ]; then
  "$ED" apply --yes --watch
else
  "$ED" apply --yes
fi
# Signed with the cluster's CA kept by elemental3-deploy: no access to the cluster needed.
"$ED" kubeconfig -o ../metal3.kubeconfig --force
echo
target=${LIBVIRT_URI#qemu+ssh://}
target=${target%%/*}
echo "Management cluster deployed (it takes ~10 minutes to come up). Copy the lab to the libvirt host:"
echo "  scp -r $(cd .. && pwd) $target:"

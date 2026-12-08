#!/usr/bin/env bash
# On the machine you deploy from (the lab network reachable, e.g. through sshuttle, and Terraform
# installed): the configuration directory of a cluster on the fake NICo, made by
# "elemental3-deploy init --provider nico". Then: cd <directory>, elemental3-deploy plan, apply.
#   usage: 08-cluster.sh <directory> [release manifest file]
# CONTROL_PLANES (default 1) and WORKERS (default 2) size it: at most HOSTS servers in all.
# ENABLE: charts and extensions of the release to enable (default: cert-manager).
# The nodes get root's SSH key (SSH_PUBKEY, default the first ~/.ssh/*.pub of this machine).
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
dir=${1:?configuration directory to create}
manifest=${2:-$here/../manifests/rancher-rke2-1.37.2.yaml}
case $dir in /*) ;; *) dir=$PWD/$dir ;; esac
case $manifest in /*) ;; *) manifest=$PWD/$manifest ;; esac
cd "$here"
. ./lab.env
CONTROL_PLANES=${CONTROL_PLANES:-1}
WORKERS=${WORKERS:-2}
ENABLE=${ENABLE:-cert-manager}
if [ $((CONTROL_PLANES + WORKERS)) -gt "$HOSTS" ]; then
  echo "$CONTROL_PLANES control-plane and $WORKERS worker nodes need more than the $HOSTS servers (HOSTS)" >&2
  exit 1
fi
[ -x "$ELEMENTAL_DEPLOY" ] || { echo "No elemental3-deploy at $ELEMENTAL_DEPLOY: make build in the repository, or set ELEMENTAL_DEPLOY" >&2; exit 1; }
[ -f "$manifest" ] || { echo "No release manifest at $manifest" >&2; exit 1; }

butane=$(mktemp)
trap 'rm -f "$butane"' EXIT
keyfile=${SSH_PUBKEY:-$(ls ~/.ssh/*.pub | head -n 1)}
cat >"$butane" <<EOF
variant: fcos
version: 1.6.0
passwd:
  users:
    - name: root
      ssh_authorized_keys:
        - $(cat "$keyfile")
storage:
  files:
    - path: /etc/ssh/sshd_config.d/root-login.conf
      mode: 0600
      contents:
        inline: PermitRootLogin yes
    - path: /root/.bashrc
      mode: 0644
      append:
        - inline: |
            # Add RKE2 binaries to PATH and set KUBECONFIG
            export PATH=\$PATH:/var/lib/rancher/rke2/bin
            export KUBECONFIG=/etc/rancher/rke2/rke2.yaml
systemd:
  units:
    - name: sshd.service
      enabled: true
EOF

enable=()
for e in ${ENABLE//,/ }; do enable+=(--enable "$e"); done
pools=()
[ "$WORKERS" -gt 0 ] && pools=(--pool "worker=$WORKERS:$INSTANCE_TYPE")
"$ELEMENTAL_DEPLOY" init --provider nico --release "file://$manifest" ${enable[@]+"${enable[@]}"} \
  --nico-endpoint "$NICO_ENDPOINT" --nico-org "$NICO_ORG" --nico-vpc "$NICO_VPC" \
  --api-vip "$API_VIP" --ingress-vip "$INGRESS_VIP" --image-id "$OS_ID" \
  --control-planes "$CONTROL_PLANES" --control-plane-type "$INSTANCE_TYPE" ${pools[@]+"${pools[@]}"} \
  --butane "$butane" "$dir"

# Where the cluster configuration goes when it does not fit NICo's 32 KiB of user data, and
# (real NICo) the instances' subnet and the machines' architecture.
python3 - "$dir/deploy.yaml" "$CLUSTER_CONFIG_URL" "${NICO_SUBNET:-}" "${NICO_ARCH:-}" <<'EOF'
import re, sys
path, url, subnet, arch = sys.argv[1:]
text = open(path).read()
text, n = re.subn(r"(?m)^(\s*)# clusterConfigURL: .*$", lambda m: f"{m.group(1)}clusterConfigURL: {url}", text)
if n != 1:
    sys.exit("deploy.yaml has no clusterConfigURL line to set")
extra = ([f"subnet: {subnet}"] if subnet else []) + ([f"arch: {arch}"] if arch else [])
if extra:
    text, n = re.subn(r"(?m)^(\s*)(vpc: .*)$", lambda m: m.group(0) + "".join(f"\n{m.group(1)}{e}" for e in extra), text)
    if n != 1:
        sys.exit("deploy.yaml has no vpc line to add the subnet and arch after")
open(path, "w").write(text)
EOF
echo
echo "Cluster configuration in $dir. Deploy with:"
echo "  cd $dir && $ELEMENTAL_DEPLOY plan && $ELEMENTAL_DEPLOY apply --watch"

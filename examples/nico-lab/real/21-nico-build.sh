#!/usr/bin/env bash
# On the libvirt host: builds and starts NICo on nico-ctl, in a tmux session there (hours the
# first time). It runs nico-ctl-build.sh on the VM:
#   1. NICo's build-host bootstrap (Docker, Rust, mkosi, submodules), kind, Tilt, Helm, kubectl;
#   2. a kind cluster publishing DHCP, PXE and the API on nico-ctl's address;
#   3. NICo's Tilt stack with the REST profile (it builds its images);
#   4. once the API is up, the images Tilt does not build: NICo Core (for nico-pxe) and the x86
#      boot artifacts (Scout), into the local registry at localhost:5000.
#   usage: 21-nico-build.sh            follow: ssh -t <user>@<nico-ctl> tmux attach -t nico
set -euo pipefail
cd "$(dirname "$0")"
. ../lab.env
. ./real.env
SSH="ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR $NICO_USER@$NICO_IP"
scp -q -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR nico-ctl-build.sh patch-tiltfile.py kind.yaml \
  "$NICO_USER@$NICO_IP:"
$SSH "tmux has-session -t nico 2>/dev/null && { echo 'A build is running already: tmux attach -t nico'; exit 1; }
  tmux new-session -d -s nico -n build \"NICO_REF=$NICO_REF bash ~/nico-ctl-build.sh 2>&1 | tee -a ~/nico-build.log; exec bash\""
echo "Building on $NICO_VM. Follow it:"
echo "  ssh -t $NICO_USER@$NICO_IP tmux attach -t nico      # windows: build, tilt (Ctrl-b n / p)"
echo "  ssh $NICO_USER@$NICO_IP tail -f nico-build.log"

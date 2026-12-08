#!/usr/bin/env bash
# On the libvirt host: stage B, NICo side. Makes nico-ctl the lab's zero-DPU site, in a tmux
# window there (about half an hour: a new kind cluster and Tilt stack, from cached images).
# It runs nico-ctl-site.sh on the VM, after nico-ctl-build.sh has built the Core image and the
# boot artifacts:
#   1. the site config: the lab's /24 as a HostInband network, no DPUs, no machine-a-tron;
#   2. once: a new kind cluster and Tilt stack (NICo seeds its networks at first start);
#   3. nico-pxe with the Scout boot artifacts, and NodePorts for DHCP, PXE and the API;
#   4. checks.
#   usage: 22-nico-site.sh             follow: ssh <user>@<nico-ctl> tail -f nico-site.log
set -euo pipefail
cd "$(dirname "$0")"
. ../lab.env
. ./real.env
OPTS="-o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR"
scp -q $OPTS nico-ctl-site.sh nico-ctl-pki.sh lab-site.py "$NICO_USER@$NICO_IP:"
ssh $OPTS "$NICO_USER@$NICO_IP" "
  tmux has-session -t nico 2>/dev/null || tmux new-session -d -s nico -n shell
  tmux list-windows -t nico -F '#W' | grep -x site >/dev/null && { echo 'nico-ctl-site.sh is running already: tmux attach -t nico'; exit 1; }
  tmux new-window -d -t nico -n site \"bash ~/nico-ctl-site.sh $NET_PREFIX $NICO_IP 2>&1 | tee -a ~/nico-site.log; exec bash\""
echo "Making $NICO_VM the lab's site. Follow it:"
echo "  ssh $NICO_USER@$NICO_IP tail -f nico-site.log"
echo "  ssh -t $NICO_USER@$NICO_IP tmux attach -t nico      # windows: site, tilt"

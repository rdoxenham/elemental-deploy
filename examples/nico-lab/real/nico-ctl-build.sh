#!/usr/bin/env bash
# On nico-ctl (Ubuntu 24.04), started by 21-nico-build.sh in tmux session "nico": builds NICo and
# runs its Tilt stack on kind. Re-runnable: finished steps are skipped (~/.nico-build/<step>).
set -euo pipefail
NICO_REF=${NICO_REF:-main}
SRC=$HOME/infra-controller
DONE=$HOME/.nico-build
mkdir -p "$DONE" "$HOME/.local/bin"
export PATH=$HOME/.local/bin:$HOME/.cargo/bin:$PATH
step() { [ -e "$DONE/$1" ] && { echo "=== $1: done already"; return 1; }; echo "=== $1 ($(date -u +%H:%M:%S))"; }
done_() { touch "$DONE/$1"; }
# Docker group membership arrives with the bootstrap; this session predates it.
dk() { sg docker -c "$(printf '%q ' "$@")"; }
in_repo() { (cd "$SRC" && eval "$(direnv export bash 2>/dev/null)" && sg docker -c "$*"); }

if step clone; then
  git clone --filter=blob:none https://github.com/NVIDIA/infra-controller "$SRC"
  git -C "$SRC" checkout "$NICO_REF"
  git -C "$SRC" submodule update --init --recursive
  done_ clone
fi

if step bootstrap; then
  (cd "$SRC" && ./scripts/setup-build-host.sh)
  sudo sysctl --system >/dev/null   # the userns setting, without a reboot
  done_ bootstrap
fi

if step tools; then
  arch=amd64
  kv=$(curl -fsSL https://dl.k8s.io/release/stable.txt)
  curl -fsSLo "$HOME/.local/bin/kubectl" "https://dl.k8s.io/release/$kv/bin/linux/$arch/kubectl"
  kindv=$(curl -fsSL https://api.github.com/repos/kubernetes-sigs/kind/releases/latest | jq -r .tag_name)
  curl -fsSLo "$HOME/.local/bin/kind" "https://github.com/kubernetes-sigs/kind/releases/download/$kindv/kind-linux-$arch"
  chmod +x "$HOME/.local/bin/kubectl" "$HOME/.local/bin/kind"
  curl -fsSL https://raw.githubusercontent.com/helm/helm/main/scripts/get-helm-3 | HELM_INSTALL_DIR=$HOME/.local/bin USE_SUDO=false bash
  curl -fsSL https://raw.githubusercontent.com/tilt-dev/tilt/master/scripts/install.sh | bash
  grep -q '.local/bin' "$HOME/.bashrc" || echo 'export PATH=$HOME/.local/bin:$HOME/.cargo/bin:$PATH' >>"$HOME/.bashrc"
  done_ tools
fi

if step kind; then
  dk kind create cluster --config "$HOME/kind.yaml" --wait 5m
  done_ kind
fi
kubectl config use-context kind-nico >/dev/null

# nico-api defaults DPF on; Tilt only says so when the dpf profile is on.
python3 "$HOME/patch-tiltfile.py" "$SRC/dev/deployment/tilt/Tiltfile"

# The core charts vendor nico-helm-common from a file:// dependency; Tilt does not build it.
for c in nico-api nico-hardware-health nico-pxe nico-ssh-console-rs; do
  helm dependency build "$SRC/helm/charts/$c" --skip-refresh >/dev/null
done

# Tilt in its own window: it keeps running. REST brings the REST API, Temporal and Keycloak.
if ! tmux list-windows -t nico -F '#W' | grep -x tilt >/dev/null; then
  tmux new-window -d -t nico -n tilt \
    "cd $SRC && eval \"\$(direnv export bash 2>/dev/null)\" && sg docker -c 'tilt up -f dev/deployment/tilt/Tiltfile --stream -- --rest=true --mcp=false' 2>&1 | tee -a $HOME/tilt.log; exec bash"
fi
echo "=== Tilt started (window tilt, ~/tilt.log); waiting for nico-api and the REST API (the first build takes hours)"
until sg docker -c "tilt wait --for=condition=Ready uiresource/nico-api --timeout=10m" >/dev/null 2>&1; do sleep 30; done
until sg docker -c "tilt wait --for=condition=Ready uiresource/nico-rest-api --timeout=10m" >/dev/null 2>&1; do sleep 30; done
echo "=== NICo is up ($(date -u +%H:%M:%S)): REST API on localhost:18388"

# Not built by Tilt: the Core image (nico-pxe runs from it) and the x86 boot artifacts (Scout).
if step images-core; then
  in_repo make images-core NICO_ARCHES=amd64
  done_ images-core
fi
if step images-boot-artifacts; then
  in_repo make images-boot-artifacts BOOT_ARTIFACTS_ARCHES=amd64
  done_ images-boot-artifacts
fi
if step kind-load; then
  for img in nico boot-artifacts-x86_64; do
    dk docker pull "localhost:5000/$img:latest"
    dk kind load docker-image --name nico "localhost:5000/$img:latest"
  done
  done_ kind-load
fi
echo "=== All built ($(date -u +%H:%M:%S)). Next, on the libvirt host: ./22-nico-site.sh"

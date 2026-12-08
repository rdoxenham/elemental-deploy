#!/usr/bin/env bash
# On nico-ctl, started by 22-nico-site.sh: NICo becomes the lab's zero-DPU site (stage B).
#   usage: nico-ctl-site.sh <lab prefix, e.g. 192.168.126> <nico-ctl address>
# 1. lab-site.py: the site config (HostInband lab network, no DPUs, admin network out of the
#    way, DHCP options) and no machine-a-tron.
# 2. Once: a new kind cluster and Tilt stack, because NICo seeds its networks into its database
#    at first start only, and the earlier admin network overlaps the lab's. The images stay in
#    Docker's cache: nothing is compiled again.
# 3. Vault's PKI signs machine certificates with the CA nico-api trusts (nico-ctl-pki.sh).
# 4. What Tilt does not deploy: nico-pxe (with the Scout boot artifacts), and NodePorts that kind
#    publishes on this VM: DHCP 67/udp, PXE 80 and 8080, the API 443 and 1079. They keep the
#    clients' addresses (externalTrafficPolicy Local): nico-pxe tells machines apart by address.
set -euo pipefail
PREFIX=${1:?lab prefix}
NICO_IP=${2:?nico-ctl address}
SRC=$HOME/infra-controller
TILT=$SRC/dev/deployment/tilt
DONE=$HOME/.nico-build
export PATH=$HOME/.local/bin:$HOME/.cargo/bin:$PATH
dk() { sg docker -c "$(printf '%q ' "$@")"; }
kc() { kubectl --context kind-nico "$@"; }

for img in nico boot-artifacts-x86_64; do
  dk docker image inspect "localhost:5000/$img:latest" >/dev/null 2>&1 ||
    { echo "localhost:5000/$img:latest is not built yet: wait for nico-ctl-build.sh (~/nico-build.log)" >&2; exit 1; }
done

python3 "$HOME/lab-site.py" "$TILT/values.yaml" "$TILT/Tiltfile" "$PREFIX" "$NICO_IP"

tilt_window() {
  tmux new-window -d -t nico -n tilt \
    "cd $SRC && eval \"\$(direnv export bash 2>/dev/null)\" && sg docker -c 'tilt up -f dev/deployment/tilt/Tiltfile --stream -- --rest=true --mcp=false' 2>&1 | tee -a $HOME/tilt.log; exec bash"
}
if [ ! -e "$DONE/site-reset" ]; then
  echo "=== A new kind cluster and Tilt stack for the lab's site ($(date -u +%H:%M:%S))"
  tmux kill-window -t nico:tilt 2>/dev/null || true
  dk kind delete cluster --name nico
  dk kind create cluster --config "$HOME/kind.yaml" --wait 5m
  for img in nico boot-artifacts-x86_64; do
    dk kind load docker-image --name nico "localhost:5000/$img:latest"
  done
  tmux has-session -t nico 2>/dev/null || tmux new-session -d -s nico -n shell
  tilt_window
  touch "$DONE/site-reset"
elif ! tmux list-windows -t nico -F '#W' 2>/dev/null | grep -x tilt >/dev/null; then
  tmux has-session -t nico 2>/dev/null || tmux new-session -d -s nico -n shell
  tilt_window
fi
echo "=== Waiting for NICo (Tilt window: tmux attach -t nico; ~/tilt.log)"
for r in nico-api nico-dhcp nico-rest-api rest-integration; do
  until dk tilt wait --for=condition=Ready "uiresource/$r" --timeout=10m >/dev/null 2>&1; do
    echo "  still waiting for $r ($(date -u +%H:%M:%S))"
  done
  echo "  $r ready"
done

echo "=== Machine certificates from the CA nico-api trusts"
bash "$HOME/nico-ctl-pki.sh"

echo "=== NodePorts for the lab"
kc apply -f - <<EOF
apiVersion: v1
kind: Service
metadata: {name: lab-dhcp, namespace: nico-system}
spec:
  type: NodePort
  externalTrafficPolicy: Local
  selector: {app.kubernetes.io/name: nico-dhcp, app.kubernetes.io/component: dhcp}
  ports: [{name: dhcp, protocol: UDP, port: 67, targetPort: 67, nodePort: 30067}]  # the chart names its port udp, but declares it TCP
---
apiVersion: v1
kind: Service
metadata: {name: lab-pxe, namespace: nico-system}
spec:
  type: NodePort
  externalTrafficPolicy: Local
  selector: {app.kubernetes.io/name: nico-pxe, app.kubernetes.io/component: pxe}
  ports: [{name: http, protocol: TCP, port: 8080, targetPort: http, nodePort: 30080}]
---
apiVersion: v1
kind: Service
metadata: {name: lab-api, namespace: nico-system}
spec:
  type: NodePort
  externalTrafficPolicy: Local
  selector: {app.kubernetes.io/name: nico-api, app.kubernetes.io/component: api}
  ports: [{name: grpc, protocol: TCP, port: 1079, targetPort: grpc, nodePort: 31079}]
EOF

echo "=== nico-pxe, with the x86 boot artifacts (Scout)"
values=$(mktemp)
trap 'rm -f "$values"' EXIT
cat >"$values" <<EOF
global:
  image: {repository: localhost:5000/nico, tag: latest, pullPolicy: IfNotPresent}
  certificate:
    issuerRef: {group: cert-manager.io, kind: Issuer, name: local-ca-issuer}
legacyAlias: {enabled: false}
bootArtifactContainers:
  - name: boot-artifacts-x86-64
    repository: localhost:5000/boot-artifacts-x86_64
    tag: latest
    imagePullPolicy: IfNotPresent
    command: ["sh", "-c", "set -e; cp -r /x86_64 /forge-boot-artifacts/blobs/internal; chgrp -R 10001 /forge-boot-artifacts/blobs/internal/x86_64; chmod -R g+rX /forge-boot-artifacts/blobs/internal/x86_64"]
config:
  extraEnvData:
    # What the boot scripts tell the servers: names the lab's DNS resolves to nico-ctl.
    CARBIDE_PXE_URL: http://carbide-pxe.forge
    CARBIDE_STATIC_PXE_URL: http://carbide-pxe.forge
    CARBIDE_API_URL: https://carbide-api.forge
EOF
helm --kube-context kind-nico upgrade --install nico-pxe "$SRC/helm/charts/nico-pxe" \
  --namespace nico-system -f "$values" --wait --timeout 10m

echo "=== Checks"
ok=1
check() { if eval "$2" >/dev/null 2>&1; then echo "  ok:   $1"; else echo "  FAIL: $1"; ok=0; fi; }
check "nico-pxe serves NICo's iPXE (http://$NICO_IP:8080/public/blobs/internal/x86_64/ipxe.efi)" \
  "curl -fsS -o /dev/null http://$NICO_IP:8080/public/blobs/internal/x86_64/ipxe.efi"
check "nico-pxe answers on port 80" "curl -sS -o /dev/null http://$NICO_IP/"
check "nico-api answers TLS on 443" "timeout 5 openssl s_client -connect $NICO_IP:443 </dev/null"
check "Kea is behind 67/udp" "kc -n nico-system get endpoints lab-dhcp -o jsonpath='{.subsets[0].addresses[0].ip}' | grep ."
seg=$(kc -n nico-system exec deploy/nico-api -c nico-api -- nico-admin-cli --format json \
  -a https://nico-api.nico-system.svc.cluster.local:1079 --root-ca-path /var/run/secrets/spiffe.io/ca.crt \
  --client-cert-path /var/run/secrets/spiffe.io/tls.crt --client-key-path /var/run/secrets/spiffe.io/tls.key \
  network-segment show 2>/dev/null | jq -r '[.network_segments[] | select(any(.. | objects; .name? == "lab-inband"))][0] | .id // empty' || true)
check "NICo has the HostInband network lab-inband ($PREFIX.0/24)" "[ -n '$seg' ]"
[ $ok = 1 ] || { echo "Some checks failed: see above" >&2; exit 1; }
echo "=== nico-ctl is the lab's site ($(date -u +%H:%M:%S)). Next, on the libvirt host: ./23-relay.sh"

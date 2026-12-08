#!/usr/bin/env bash
# Stage B, where you deploy from: a fresh cluster configuration on machines you choose, listed in
# deploy.yaml by NICo machine ID (targeted instance creation) instead of drawn from the instance
# type. Everything it needs comes from NICo (nico.sh info, nico.sh pick).
#   usage: 35-cluster-demo.sh <directory> [release manifest file]
#   MACHINES="<id> <id> <id>"   the machines, control plane first (default: nico.sh pick)
#   CONTROL_PLANES (1) and WORKERS (2) size it.
#   VPC_NAME, OS_NAME, TYPE_NAME   the VPC, operating system and instance type, by name (default
#                                  elemental-bm; e.g. what nico.sh vpc-create and os-create made)
# Then: cd <directory> && elemental3-deploy plan && elemental3-deploy apply --watch
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
dir=${1:?configuration directory to create}
shift
CONTROL_PLANES=${CONTROL_PLANES:-1}
WORKERS=${WORKERS:-2}
n=$((CONTROL_PLANES + WORKERS))

echo "=== What deploy.yaml needs, from NICo"
info=$("$here/nico.sh" info)
echo "$info" | sed 's/^/  /'
eval "$info"

if [ -n "${MACHINES:-}" ]; then
  read -r -a machines <<<"$MACHINES"
else
  machines=()
  while read -r m; do machines+=("$m"); done < <("$here/nico.sh" pick "$n")
fi
[ "${#machines[@]}" -eq "$n" ] || { echo "$n machines needed ($CONTROL_PLANES control plane, $WORKERS workers), got ${#machines[@]}" >&2; exit 1; }
echo "=== The machines: control plane ${machines[*]:0:$CONTROL_PLANES}, workers ${machines[*]:$CONTROL_PLANES}"

echo "=== The cluster configuration in $dir"
export NICO_ENDPOINT NICO_ORG NICO_VPC OS_ID INSTANCE_TYPE CONTROL_PLANES WORKERS
export NICO_SUBNET= NICO_ARCH= HOSTS=$n
"$here/../08-cluster.sh" "$dir" "$@" >/dev/null

# Each pool's instanceType becomes its machines: the control plane's first, then the workers'.
case $dir in /*) ;; *) dir=$PWD/$dir ;; esac
python3 - "$dir/deploy.yaml" "$CONTROL_PLANES" "${machines[@]}" <<'EOF'
import re, sys
path, cps, ids = sys.argv[1], int(sys.argv[2]), sys.argv[3:]
text = open(path).read()
groups = iter([ids[:cps], ids[cps:]])
def hosts(m):
    indent = m.group(1)
    lines = "\n".join(f"{indent}  - machine: {i}" for i in next(groups))
    return f"{indent}hosts:\n{lines}\n"
text, n = re.subn(r"(?m)^(\s*)instanceType: .*\n", hosts, text)
if n != (2 if len(ids) > cps else 1):
    sys.exit(f"deploy.yaml has {n} instanceType lines, expected one per pool")
open(path, "w").write(text)
EOF

echo "=== deploy.yaml: NICo and the nodes"
sed -n '/^  nico:/,/^[a-z]/p' "$dir/deploy.yaml" | grep -v -E '^\s*#|^[a-z]' | sed 's/^/  /'
sed -n '/^controlPlane:/,/^image:/p' "$dir/deploy.yaml" | grep -v -E '^\s*#|^image:|^$' | sed 's/^/  /'
echo
echo "Next: cd $dir && elemental3-deploy plan && elemental3-deploy apply --watch"

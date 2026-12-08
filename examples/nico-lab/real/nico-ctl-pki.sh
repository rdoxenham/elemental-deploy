#!/usr/bin/env bash
# On nico-ctl: machine certificates signed by the CA nico-api trusts. The dev stack's Vault PKI
# (certs/, role nico-cluster) generates a CA of its own, while nico-api, nico-pxe and the other
# services trust the local CA cert-manager signs with (secret nico-local-ca). Scout, once a
# machine is discovered, connects with the certificate Vault issued it, and nico-api refuses it
# (UnknownCA). This imports the local CA into Vault's PKI and makes it the default issuer, as a
# site with one root would have. The dev Vault keeps no state: run it again after it restarts
# (nico-ctl-site.sh does). Safe to run again.
#   usage: nico-ctl-pki.sh             (ssh <nico-ctl> bash -s < nico-ctl-pki.sh, or on nico-ctl)
set -euo pipefail
export PATH=$HOME/.local/bin:$PATH
kc() { kubectl --context kind-nico -n nico-system "$@"; }
# The dev Vault's root token. Only vault_in reads standard input (this script may come on it).
vault() { kc exec nico-vault-0 -- env VAULT_ADDR=http://127.0.0.1:8200 VAULT_TOKEN=root vault "$@" </dev/null; }
vault_in() { kc exec -i nico-vault-0 -- env VAULT_ADDR=http://127.0.0.1:8200 VAULT_TOKEN=root vault "$@"; }

ca=$(kc get secret nico-local-ca -o jsonpath='{.data.tls\.crt}' | base64 -d)
key=$(kc get secret nico-local-ca -o jsonpath='{.data.tls\.key}' | base64 -d)
fingerprint() { openssl x509 -noout -fingerprint -sha256 | cut -d= -f2; }
want=$(printf '%s\n' "$ca" | fingerprint)

issuer_with_ca() {
  local id
  for id in $(vault list -format=json certs/issuers | jq -r '.[]'); do
    if [ "$(vault read -format=json "certs/issuer/$id" | jq -r .data.certificate | fingerprint)" = "$want" ]; then
      echo "$id"
      return
    fi
  done
}

id=$(issuer_with_ca)
if [ -z "$id" ]; then
  printf '%s\n%s\n' "$ca" "$key" | vault_in write -format=json certs/config/ca pem_bundle=- >/dev/null
  id=$(issuer_with_ca)
fi
[ -n "$id" ] || { echo "Vault did not import the local CA" >&2; exit 1; }
vault write certs/config/issuers default="$id" >/dev/null

# Check: a certificate from role nico-cluster verifies against the CA nico-api trusts.
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
printf '%s\n' "$ca" >"$tmp/ca.crt"
vault write -format=json certs/issue/nico-cluster uri_sans=spiffe://nico.local/nico-system/machine/pki-check ttl=5m |
  jq -r .data.certificate >"$tmp/leaf.crt"
openssl verify -CAfile "$tmp/ca.crt" "$tmp/leaf.crt" >/dev/null ||
  { echo "Vault's machine certificates still do not verify against the local CA" >&2; exit 1; }
echo "Vault PKI signs machine certificates with the local CA (issuer $id): nico-api accepts them"

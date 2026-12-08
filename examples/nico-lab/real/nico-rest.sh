# Sourced by the scripts that use NICo's REST API from where you deploy (curl, jq, awk).
# Needs: API (the REST API's URL), ORG, CREDS (the credentials file, README: "Credentials for
# the real REST API"). Signs in at once; then api, named and wait_ready.
base=$API/v2/org/$ORG/nico
for t in curl jq awk; do command -v $t >/dev/null || { echo "$t is required" >&2; exit 1; }; done
[ -f "$CREDS" ] || { echo "No credentials file at $CREDS" >&2; exit 1; }
v() { awk -v k="$1:" '$1==k{print $2}' "$CREDS"; }
# Keycloak's tokens last 5 minutes: get a new one when the API says 401.
login() {
  TOKEN=$(curl -sS -d grant_type=password -d client_id="$(v clientID)" -d client_secret="$(v clientSecret)" \
    --data-urlencode username="$(v username)" --data-urlencode password="$(v password)" "$(v tokenURL)" |
    jq -r '.access_token // empty')
  [ -n "$TOKEN" ] || { echo "Keycloak refused the sign-in: check $CREDS and the tunnel to port 18082" >&2; exit 1; }
}
login

# api METHOD PATH [JSON]: the response body; exits with it on an HTTP error.
api() {
  local out code try
  for try in 1 2; do
    local args=(-sS -w '\n%{http_code}' -X "$1" -H "Authorization: Bearer $TOKEN"
      -H 'Content-Type: application/json' -H 'Accept: application/json')
    [ $# -lt 3 ] || args+=(-d "$3")
    out=$(curl "${args[@]}" "$base/$2")
    code=${out##*$'\n'}
    out=${out%$'\n'*}
    [ "$code" = 401 ] && [ $try = 1 ] && { login; continue; }
    break
  done
  if [ "$code" -ge 300 ]; then
    echo "$1 /$2: HTTP $code" >&2
    echo "$out" | jq . >&2 2>/dev/null || echo "$out" >&2
    exit 1
  fi
  printf '%s' "$out"
}
# named PATH NAME: the ID of the object called NAME in the list at PATH, or nothing.
named() { api GET "$1" | jq -r --arg n "$2" '[.[] | select(.name == $n)][0].id // empty'; }
# wait_ready KIND PATH [TRIES]: poll every 5 seconds until status is Ready (default 5 minutes).
wait_ready() {
  local s i
  for i in $(seq "${3:-60}"); do
    s=$(api GET "$2" | jq -r .status)
    case $s in Ready) return ;; Error|Failed) echo "$1 is $s" >&2; api GET "$2" | jq '.statusHistory' >&2; exit 1 ;; esac
    sleep 5
  done
  echo "$1 still $s after $(( ${3:-60} * 5 / 60 )) minutes" >&2
  exit 1
}


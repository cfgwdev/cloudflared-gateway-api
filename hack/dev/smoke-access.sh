#!/usr/bin/env bash
# Read-only check that a hostname is protected by Cloudflare Access.
#
# It prints the AccessPolicy conditions in a namespace, then asserts that the
# public response is the Access login redirect (302 to /cdn-cgi/access/login)
# instead of the application's own response. It creates and deletes nothing.
#
# Run it from outside the cluster: Access is enforced at the Cloudflare edge, so
# an in-cluster curl to the proxy Service proves nothing about protection.
#
# Requires: kubectl with access to the cluster, curl.
#
# Usage: hack/dev/smoke-access.sh <hostname> [namespace]
set -euo pipefail

LOGIN_PATH=/cdn-cgi/access/login

usage() {
  echo "usage: $0 <hostname> [namespace]" >&2
  exit 2
}

if [ "$#" -lt 1 ]; then
  usage
fi

HOST=$1
HOST=${HOST#*://}
HOST=${HOST%%/*}
HOST=${HOST%%\?*}
# Strip a trailing :port, keeping a bracketed IPv6 literal intact: only the
# final ":digits" is a port.
if [[ $HOST =~ ^(.*):([0-9]+)$ ]]; then
  HOST=${BASH_REMATCH[1]}
fi
NS=${2:-default}

case "$HOST" in
  "" | *[[:space:]]*)
    echo "not a hostname: $1" >&2
    usage
    ;;
esac

for tool in kubectl curl; do
  command -v "$tool" >/dev/null || { echo "$tool is required" >&2; exit 1; }
done

echo "==> AccessPolicies in namespace $NS"
if ! policies=$(kubectl -n "$NS" get accesspolicies.cfgw.dev -o name); then
  echo "FAIL: cannot list AccessPolicies in namespace $NS — the kubectl error above says why;" >&2
  echo "      a missing accesspolicies.cfgw.dev CRD means this cluster predates Access support" >&2
  exit 1
fi
if [ -z "$policies" ]; then
  echo "    none — no hostname in $NS opts into Access"
else
  while IFS= read -r policy; do
    [ -n "$policy" ] || continue
    echo "    ${policy#*/}"
    if ! kubectl -n "$NS" get "$policy" \
      -o jsonpath='{range .status.conditions[*]}      {.type}={.status} reason={.reason}{"\n"}{end}'; then
      echo "FAIL: cannot read the status of ${policy#*/} in namespace $NS" >&2
      exit 1
    fi
  done <<<"$policies"
fi

echo "==> GET https://$HOST/"
# curl writes header lines CRLF-terminated; strip CR so the parsed values do not
# carry a trailing \r into the comparison below.
if ! headers=$(curl -sS -o /dev/null -D - --max-time 20 "https://$HOST/" | tr -d '\r'); then
  echo "FAIL: could not reach https://$HOST/ (see the curl error above)" >&2
  exit 1
fi

# Take the last HTTP status line: a CONNECT proxy prepends its own
# "HTTP/1.1 200 Connection established" to the header block.
status=$(printf '%s\n' "$headers" | awk 'tolower($1) ~ /^http\// {code=$2} END {print code}')
location=$(printf '%s\n' "$headers" | awk 'tolower($1) == "location:" {sub(/^[^:]*:[[:space:]]*/, ""); print; exit}')

if [ "$status" = "302" ] && [[ "$location" == *"$LOGIN_PATH"* ]]; then
  echo "OK: $HOST is protected — 302 to the Access login"
  echo "    location: $location"
  exit 0
fi

echo "FAIL: expected 302 to $LOGIN_PATH, got HTTP ${status:-<no response>}" >&2
if [ -n "$location" ]; then
  echo "      location: $location" >&2
fi
echo "      A 200 (or the application's own body) means the edge served the app" >&2
echo "      unauthenticated. Check the AccessPolicy conditions above, then the" >&2
echo "      controller log: kubectl -n <controller-ns> logs deploy/cfgw-gateway-controller" >&2
exit 1

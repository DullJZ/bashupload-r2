#!/usr/bin/env bash
set -euo pipefail
chart=$(cd "$(dirname "$0")/.." && pwd)
render() {
  helm template bashupload "$chart" -n bashupload --set namespace.create=false "$@"
}
reject() {
  local message=$1 output
  shift
  if output=$(render "$@" 2>&1) || [[ $output != *"$message"* ]]; then
    printf 'Expected rejection containing %s for %s\n' "$message" "$*" >&2
    exit 1
  fi
}
count() {
  local actual
  actual=$(grep -Ec "$2" <<<"$manifest" || :)
  if [[ $actual != "$1" ]]; then
    printf 'Expected %s matches of %s, got %s\n' "$1" "$2" "$actual" >&2
    exit 1
  fi
}

public=metrics.enabled=true,networkPolicy.enabled=true,networkPolicy.allowPublicWeb=true
reject 'conflicts with metrics' --set "$public,config.port=9090"
reject 'conflicts with metrics' --set metrics.enabled=true,networkPolicy.enabled=false --set-string config.port=9090
for port in 80 443; do
  reject 'conflicts with nginx' --set config.port="$port"
done
for port in 0 65536 09090 bad; do
  reject 'config.port must be' --set-string config.port="$port"
done
reject 'metrics.enabled must be' --set-string metrics.enabled=false
reject 'set networkPolicy.enabled' --set metrics.enabled=true
reject 'set networkPolicy.allowPublicWeb' --set metrics.enabled=true,networkPolicy.enabled=true
reject 'set networkPolicy.allowPublicWeb' --set metrics.enabled=true,networkPolicy.enabled=true --set-string networkPolicy.allowPublicWeb=false
reject 'omit networkPolicy.allowPublicWeb' --set metrics.enabled=true,networkPolicy.enabled=false,networkPolicy.allowPublicWeb=true

manifest=$(render)
count 2 'image: .*bashupload-go:0\.2\.2'
count 0 'NetworkPolicy|METRICS_ADDR|name: metrics|bashupload.io/role|9090'
manifest=$(render --is-upgrade --set config.port=9090,networkPolicy.enabled=true,networkPolicy.allowPublicWeb=true)
count 0 'NetworkPolicy|METRICS_ADDR|name: metrics|bashupload.io/role'
count 1 'containerPort: 9090$'
manifest=$(render --set "$public")
count 2 '^kind: NetworkPolicy$'
count 2 'name: METRICS_ADDR$'
count 2 'containerPort: 9090$'
count 2 'app.kubernetes.io/name: metrics-alloy$'
count 2 '^          port: (80|443)$'
count 0 'hostPort: 9090|targetPort: (metrics|9090)'
manifest=$(render --set metrics.enabled=true,networkPolicy.enabled=true,networkPolicy.allowPublicWeb=false,cleanup.enabled=false)
count 1 '^kind: NetworkPolicy$'
count 1 'name: METRICS_ADDR$'
count 0 '^          port: (80|443)$|bashupload.io/role: cleanup'
manifest=$(render --set metrics.enabled=true,networkPolicy.enabled=false)
count 0 '^kind: NetworkPolicy$'
count 2 'name: METRICS_ADDR$'
printf 'Helm metrics checks passed\n'

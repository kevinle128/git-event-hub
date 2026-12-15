#!/usr/bin/env bash
# Render deploy/k8s with kustomize and assert the properties that a live hub depends on.
# Needs kubectl (or kustomize) and yq. Run from anywhere: bash deploy/k8s/check.sh
set -euo pipefail

dir="$(cd "$(dirname "$0")" && pwd)"
if command -v kustomize >/dev/null 2>&1; then
  render() { kustomize build "$dir"; }
else
  render() { kubectl kustomize "$dir"; }
fi

out="$(mktemp)"
trap 'rm -f "$out"' EXIT
render >"$out"

fail=0
# expect <description> <yq expression that selects documents and prints a boolean>
expect() {
  local got
  # sed, not grep -v: grep exits 1 on empty input, which set -e and pipefail turn into a silent abort.
  got="$(yq eval-all "$2" "$out" | sed '/^---$/d' | sort -u | tr '\n' ' ')"
  if [ "$got" != "true " ]; then
    echo "FAIL: $1 (got: ${got:-nothing})" >&2
    fail=1
  else
    echo "ok:   $1"
  fi
}

hub='select(.kind == "Deployment" and .metadata.name == "hub")'
pg='select(.kind == "StatefulSet" and .metadata.name == "postgres")'
cfg='select(.kind == "ConfigMap" and .metadata.name == "git-event-hub-config")'

expect "hub runs one replica" "$hub | .spec.replicas == 1"
expect "hub strategy is Recreate" "$hub | .spec.strategy.type == \"Recreate\""
expect "hub image is ghcr.io/kevinle128/git-event-hub with a 7-character tag" \
  "$hub | .spec.template.spec.containers[0].image | test(\"^ghcr.io/kevinle128/git-event-hub:[0-9a-f]{7}\$\")"
expect "hub mounts the config volume as a directory (no subPath)" \
  "$hub | .spec.template.spec.containers[0].volumeMounts | map(select(.mountPath == \"/etc/git-event-hub\")) | (length == 1 and (.[0] | has(\"subPath\") | not))"
expect "hub config volume is the ConfigMap git-event-hub-config" \
  "$hub | .spec.template.spec.volumes | map(select(.configMap.name == \"git-event-hub-config\")) | length == 1"
expect "hub probes /healthz" \
  "$hub | .spec.template.spec.containers[0] | (.readinessProbe.httpGet.path == \"/healthz\" and .livenessProbe.httpGet.path == \"/healthz\")"
expect "hub publishes the webhook port on the tailnet address only" \
  "$hub | .spec.template.spec.containers[0].ports | map(select(.hostPort == 8099 and .hostIP == \"100.88.18.71\" and .containerPort == 8080)) | length == 1"
expect "ConfigMap keeps a fixed name (no content hash)" "$cfg | .metadata.name == \"git-event-hub-config\""
expect "ConfigMap holds config.yaml" "$cfg | .data | has(\"config.yaml\")"
expect "Service hub exposes port 8080" \
  "select(.kind == \"Service\" and .metadata.name == \"hub\") | .spec.ports[0].port == 8080"
expect "Postgres is a StatefulSet on postgres:16-alpine" "$pg | .spec.template.spec.containers[0].image == \"postgres:16-alpine\""
expect "Postgres sets PGDATA below the volume mount" \
  "$pg | .spec.template.spec.containers[0].env | map(select(.name == \"PGDATA\" and .value == \"/var/lib/postgresql/data/pgdata\")) | length == 1"
expect "Service postgres exposes port 5432" \
  "select(.kind == \"Service\" and .metadata.name == \"postgres\") | .spec.ports[0].port == 5432"
expect "backup CronJob exists" "select(.kind == \"CronJob\" and .metadata.name == \"postgres-backup\") | .spec.schedule != \"\""
hs='select(.kind == "CronJob" and .metadata.name == "gitlab-hook-sync")'
expect "hook sync runs every 2 hours without overlap" \
  "$hs | (.spec.schedule == \"0 */2 * * *\" and .spec.concurrencyPolicy == \"Forbid\")"
expect "hook sync image is git-event-hub-hook-sync with a 7-character tag" \
  "$hs | .spec.jobTemplate.spec.template.spec.containers[0].image | test(\"^ghcr.io/kevinle128/git-event-hub-hook-sync:[0-9a-f]{7}\$\")"
expect "hook sync reads both tokens from the Secret git-event-hub-env and never rotates the secret" \
  "$hs | .spec.jobTemplate.spec.template.spec.containers[0] | ((.env | map(select(.valueFrom.secretKeyRef.name == \"git-event-hub-env\" and (.name == \"GITLAB_ADMIN_TOKEN\" or .name == \"GITLAB_WEBHOOK_TOKEN\") and .valueFrom.secretKeyRef.key == .name)) | length == 2) and (.args | contains([\"--apply\"]) and (map(select(. == \"--rotate-secret\")) | length == 0)))"
expect "every resource is in namespace git-event-hub" "select(.kind != \"Namespace\") | .metadata.namespace == \"git-event-hub\""
if grep -q '^kind: Secret$' "$out"; then echo "FAIL: a Secret is rendered (values are created by hand)" >&2; fail=1; else echo "ok:   no Secret is rendered"; fi

exit "$fail"

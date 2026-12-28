#!/usr/bin/env bash
set -euo pipefail

source .agents/skills/kindctl/bin/kindctl

KINDCTL_STORE="$(mktemp -d)"
trap 'rm -rf "$KINDCTL_STORE"' EXIT

docker() { :; }
kubectl() { return 1; }
kind() { printf '%s\n' "$live_name"; }

kindctl_derive abcdefghij-klmnopq
live_name="$KINDCTL_NAME"
printf 'fixture\n' > "$KINDCTL_KUBECONFIG"
(kindctl_registry_upsert "$live_name" "$KINDCTL_ROOT" "$KINDCTL_KUBECONFIG" "$KINDCTL_CONTEXT" "$KINDCTL_TAG")
output="$(kindctl_main doctor)"
if [[ "$output" == *name-drift:* || "$output" != *'doctor: ok'* ]]; then
  printf '%s\n' "$output" >&2
  exit 1
fi

(kindctl_registry_upsert "$live_name" "$KINDCTL_ROOT" "$KINDCTL_KUBECONFIG" "$KINDCTL_CONTEXT" other)
output="$(kindctl_main doctor)"
if [[ "$output" != *"name-drift: $live_name "* ]]; then
  printf '%s\n' "$output" >&2
  exit 1
fi

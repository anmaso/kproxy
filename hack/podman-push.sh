#!/usr/bin/env bash
# Builds the kproxy and kproxy-mitm images for linux/amd64 and linux/arm64 with
# Podman and pushes them as multi-arch manifest lists.
#
#   podman login docker.io
#   hack/podman-push.sh                          # docker.io/anmaso/*:latest
#   REPO=docker.io/me TAG=v0.1.0 hack/podman-push.sh
set -euo pipefail
cd "$(dirname "$0")/.."

REPO=${REPO:-docker.io/anmaso}
TAG=${TAG:-latest}
PLATFORMS=${PLATFORMS:-linux/amd64,linux/arm64}

build_and_push() {
  local name=$1 context=$2
  local ref="$REPO/$name:$TAG"
  # --manifest appends to an existing local list, so start from a clean one.
  podman manifest rm "$ref" >/dev/null 2>&1 || true
  podman build --platform "$PLATFORMS" --manifest "$ref" "$context"
  podman manifest push --all "$ref" "docker://$ref"
}

build_and_push kproxy .
build_and_push kproxy-mitm images/mitm

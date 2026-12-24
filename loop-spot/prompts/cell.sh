#!/bin/sh
# Prints the core's memory cell that holds the system prompt (instruction.md):
#   loop-spot/prompts/cell.sh | kubectl -n <core namespace> apply -f -
# The cell name is <id>-<first 8 hex of sha1(id)>, as the core names its own.
set -eu
id=${1:-spot-instruction}
now=$(date -u +%Y-%m-%dT%H:%M:%SZ)
cat <<EOF
apiVersion: xray.triageagent.dev/v1
kind: MemoryCell
metadata:
  name: $id-$(printf %s "$id" | shasum | cut -c1-8)
  labels:
    xray.triageagent.dev/kind: spot_system_identity
    xray.triageagent.dev/managed: "true"
spec:
  id: $id
  kind: spot_system_identity
  scope: system
  status: active
  title: "Spot system prompt"
  confidence: "1.0"
  createdAt: "$now"
  updatedAt: "$now"
  content: |
EOF
sed 's/^/    /' "$(dirname "$0")/instruction.md"

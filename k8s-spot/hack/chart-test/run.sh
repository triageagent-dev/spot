#!/usr/bin/env bash
# Renders the chart with the defaults and with typed-values.yaml and validates
# every object against the Kubernetes schemas, so a value the API would refuse
# (a boolean where a string is required) fails here and not at install.
set -euo pipefail
cd "$(dirname "$0")/../.."

chart=charts/k8s-spot
helm lint "$chart"
for values in "" hack/chart-test/typed-values.yaml; do
  echo "== render ${values:-defaults}"
  helm template chart-test "$chart" ${values:+-f "$values"} \
    | kubeconform -strict -summary -ignore-missing-schemas -kubernetes-version 1.30.0
done

# The image with eBPF: beside k8s-spot it is k8s-spot-ebpf; a release upgraded
# with the values it had keeps agent and agent-obi, which are still there.
for pair in k8s-spot:k8s-spot-ebpf agent:agent-obi; do
  helm template chart-test "$chart" --set ebpf.enabled=true --set-string image.tag=1 \
    --set image.repository="r/${pair%%:*}" | grep -q "image: \"r/${pair##*:}:1\"" \
    || { echo "image.repository r/${pair%%:*} must bring r/${pair##*:}"; exit 1; }
done

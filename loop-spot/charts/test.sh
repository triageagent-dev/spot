#!/usr/bin/env bash
# Lints and renders the chart with every values file in ci/ and checks the result.
set -eu
cd "$(dirname "$0")"
chart=loop-spot
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

helm lint $chart
helm lint $chart -f $chart/ci/enabled-values.yaml
helm lint $chart -f $chart/ci/key-values.yaml
helm lint $chart -f $chart/ci/federation-values.yaml
helm lint $chart -f $chart/ci/vertex-values.yaml
helm lint $chart -f $chart/ci/gemini-key-values.yaml
helm lint $chart -f $chart/ci/gemini-vertex-values.yaml
helm lint $chart -f $chart/ci/telemetry-values.yaml
helm lint $chart -f $chart/ci/serviceaccount-values.yaml
helm lint $chart -f $chart/ci/connectors-values.yaml
helm lint $chart -f $chart/ci/card-values.yaml
helm lint $chart -f $chart/ci/enroll-values.yaml
test -z "$(helm template t $chart)" || { echo "spot.enabled=false must render nothing"; exit 1; }
helm template t $chart -f $chart/ci/enabled-values.yaml > $tmp/loop-spot-key.yaml
helm template t $chart -f $chart/ci/key-values.yaml > $tmp/loop-spot-keyset.yaml
helm template t $chart -f $chart/ci/federation-values.yaml > $tmp/loop-spot-fed.yaml
helm template t $chart -f $chart/ci/vertex-values.yaml > $tmp/loop-spot-vertex.yaml
helm template t $chart -f $chart/ci/gemini-key-values.yaml > $tmp/loop-spot-gmkey.yaml
helm template t $chart -f $chart/ci/gemini-vertex-values.yaml > $tmp/loop-spot-gmvertex.yaml
helm template t $chart -f $chart/ci/telemetry-values.yaml > $tmp/loop-spot-tel.yaml
helm template t $chart -f $chart/ci/serviceaccount-values.yaml > $tmp/loop-spot-sa.yaml
helm template t $chart -f $chart/ci/connectors-values.yaml > $tmp/loop-spot-conn.yaml
helm template t $chart -f $chart/ci/enabled-values.yaml --set agent.maxTasks=5 | grep -q -e --max-tasks=5 || { echo "agent.maxTasks must pass --max-tasks"; exit 1; }
helm template t $chart -f $chart/ci/card-values.yaml > $tmp/loop-spot-card.yaml
grep -q -- '- "--description=The hands: live pods' $tmp/loop-spot-card.yaml && grep -q -- '- "--skills-json=\[{' $tmp/loop-spot-card.yaml || { echo "spot.description and spot.skills must render as one quoted argument each"; exit 1; }
helm template t $chart -f $chart/ci/enroll-values.yaml > $tmp/loop-spot-enroll.yaml
grep -q 'name: example-spot-enroll-key' $tmp/loop-spot-enroll.yaml && grep -q 'key: "tak_example_one_time_key"' $tmp/loop-spot-enroll.yaml && grep -q -- '--enroll-key-file=/secrets/enroll/key' $tmp/loop-spot-enroll.yaml && grep -q 'secretName: example-spot-enroll-key' $tmp/loop-spot-enroll.yaml || { echo "core.enrollKey must make the Secret the spot mounts"; exit 1; }
! grep -q 'enroll-key' $tmp/loop-spot-key.yaml || { echo "no enrollment Secret without core.enrollKey"; exit 1; }
! helm template t $chart -f $chart/ci/enabled-values.yaml --set engine.type=temporal >/dev/null 2>&1 || { echo "engine.type: temporal must fail to render"; exit 1; }
helm template t $chart -f $chart/ci/enabled-values.yaml --set engine.type=temporal 2>&1 | grep -q 'ADR-106' || { echo "the failure for engine.type: temporal must name ADR-106"; exit 1; }
for f in key keyset fed vertex gmkey gmvertex tel sa conn; do \
  ! grep -qiE 'sandbox|hostUsers|Unconfined|procMount|--run-dir|permission-mode|--persistent|--allowed-tools|claude-bin|medium: Memory' $tmp/loop-spot-$f.yaml || { echo "the pod carries nothing for a shell, a sandbox or a rendered config ($f)"; exit 1; }; \
  grep -q 'type: RuntimeDefault' $tmp/loop-spot-$f.yaml && grep -q 'readOnlyRootFilesystem: true' $tmp/loop-spot-$f.yaml && grep -q 'allowPrivilegeEscalation: false' $tmp/loop-spot-$f.yaml || { echo "the pod keeps its runtime seccomp profile, a read-only root and no privilege escalation ($f)"; exit 1; }; \
  ! grep -qE '^[[:space:]]+env(From)?:' $tmp/loop-spot-$f.yaml || { echo "the pod must carry no env ($f)"; exit 1; }; \
  ! grep -qE 'resources:.*secrets' $tmp/loop-spot-$f.yaml || { echo "no RBAC rule may name secrets ($f)"; exit 1; }; \
  ! grep -qE 'kind: (ClusterRole|ClusterRoleBinding)' $tmp/loop-spot-$f.yaml || { echo "the spot holds no cluster RBAC; a cluster is reached through a connector ($f)"; exit 1; }; \
  grep -q 'automountServiceAccountToken: false' $tmp/loop-spot-$f.yaml || { echo "the ServiceAccount token must not be mounted ($f)"; exit 1; }; \
  grep -q -- '--llm-provider=' $tmp/loop-spot-$f.yaml && grep -q -- '--llm-auth=' $tmp/loop-spot-$f.yaml && grep -q -- '--effort=' $tmp/loop-spot-$f.yaml && grep -q -- '--max-steps=' $tmp/loop-spot-$f.yaml && grep -q -- '--tool-timeout=' $tmp/loop-spot-$f.yaml && grep -q -- '--tool-result-max-bytes=' $tmp/loop-spot-$f.yaml || { echo "the provider, auth and loop flags are always passed ($f)"; exit 1; }; \
done
grep -q -- '--connectors-file=' $tmp/loop-spot-conn.yaml && grep -q 'connectors.json' $tmp/loop-spot-conn.yaml && grep -q 'Connector example-kube' $tmp/loop-spot-conn.yaml || { echo "connectors: the flag, a ConfigMap and an egress rule each"; exit 1; }
! grep -q -- '--connectors-file' $tmp/loop-spot-key.yaml || { echo "no connectors, no flag"; exit 1; }
! sed -n '/kind: ConfigMap/,/^---/p' $tmp/loop-spot-conn.yaml | grep -qiE 'token|authorization|secret' || { echo "the connectors ConfigMap must hold no credential"; exit 1; }
! helm template t $chart -f $chart/ci/connectors-values.yaml --set 'connectors[0].tools=null' >/dev/null 2>&1 || { echo "a connector without named tools must fail"; exit 1; }
! helm template t $chart -f $chart/ci/connectors-values.yaml --set 'connectors[0].egress=null' >/dev/null 2>&1 || { echo "a connector without an egress target must fail"; exit 1; }
grep -q -- '--otel-tenant-attr=triage.tenant' $tmp/loop-spot-tel.yaml && ! grep -q -- '--otel-tenant=' $tmp/loop-spot-tel.yaml && ! grep -q -- '--otel-tenant-attr' $tmp/loop-spot-key.yaml || { echo "telemetry: the label attribute is always passed, the label itself only when set (default: the spot's name)"; exit 1; }
grep -q -- '--otel-content=true' $tmp/loop-spot-tel.yaml && ! grep -q -- '--otel-content' $tmp/loop-spot-key.yaml && ! grep -q -- '--otel-tool-details' $tmp/loop-spot-tel.yaml || { echo "telemetry: the content flag is passed with telemetry, on by default, and the old tool-details flag is gone"; exit 1; }
helm template t $chart -f $chart/ci/telemetry-values.yaml --set telemetry.content=false | grep -q -- '--otel-content=false' || { echo "telemetry: telemetry.content=false reaches the flag"; exit 1; }
helm template t $chart -f $chart/ci/telemetry-values.yaml --set telemetry.tenant=example --set 'telemetry.tenantName=Example workspace' | grep -q -- '--otel-tenant-name=Example workspace' || { echo "telemetry: a set tenant name reaches the flag"; exit 1; }
! grep -q -- '--model=' $tmp/loop-spot-key.yaml && ! grep -q -- '--model=' $tmp/loop-spot-gmkey.yaml && grep -q -- '--model=gemini-3-pro-preview' $tmp/loop-spot-gmvertex.yaml || { echo "an empty llm.model passes no --model (the provider's default); a set one reaches the flag"; exit 1; }
grep -q -- '--llm-provider=anthropic' $tmp/loop-spot-key.yaml && grep -q -- '--llm-provider=anthropic' $tmp/loop-spot-vertex.yaml && grep -q -- '--llm-provider=gemini' $tmp/loop-spot-gmkey.yaml && ! grep -q -- '--gemini' $tmp/loop-spot-key.yaml || { echo "llm.provider reaches the flag, anthropic by default"; exit 1; }
grep -q -- '--llm-auth=key' $tmp/loop-spot-key.yaml && grep -q -- '--anthropic-key-file=/secrets/anthropic/key' $tmp/loop-spot-key.yaml && ! grep -q 'serviceAccountToken' $tmp/loop-spot-key.yaml && ! grep -q -- '--vertex' $tmp/loop-spot-key.yaml || { echo "key mode: key file, no projected token, no Vertex flags"; exit 1; }
grep -q -- '--model=claude-opus-5-5' $tmp/loop-spot-keyset.yaml && grep -q -- '--effort=high' $tmp/loop-spot-keyset.yaml && grep -q -- '--max-steps=25' $tmp/loop-spot-keyset.yaml && grep -q -- '--tool-timeout=30s' $tmp/loop-spot-keyset.yaml && grep -q -- '--tool-result-max-bytes=16384' $tmp/loop-spot-keyset.yaml && grep -q -- '--anthropic-key-file=/secrets/anthropic/api-key' $tmp/loop-spot-keyset.yaml || { echo "the llm and agent values reach the flags"; exit 1; }
grep -q -- '--llm-auth=federation' $tmp/loop-spot-fed.yaml && grep -q 'serviceAccountToken' $tmp/loop-spot-fed.yaml && ! grep -q -- '--anthropic-key-file' $tmp/loop-spot-fed.yaml && ! grep -q -- '--vertex' $tmp/loop-spot-fed.yaml && [ "$(grep -c 'secretName:' $tmp/loop-spot-fed.yaml)" = 1 ] || { echo "federation mode: projected token, no key Secret"; exit 1; }
grep -q -- '--llm-auth=vertex' $tmp/loop-spot-vertex.yaml && grep -q -- '--vertex-project=example-project' $tmp/loop-spot-vertex.yaml && grep -q -- '--vertex-region=europe-west1' $tmp/loop-spot-vertex.yaml && ! grep -q -- '--anthropic' $tmp/loop-spot-vertex.yaml && ! grep -q 'anthropic.com' $tmp/loop-spot-vertex.yaml && ! grep -q 'secretName:' $tmp/loop-spot-vertex.yaml && grep -q 'iam.gke.io/gcp-service-account' $tmp/loop-spot-vertex.yaml && grep -q '199.36.153.8/30' $tmp/loop-spot-vertex.yaml && grep -q '169.254.169.254/32' $tmp/loop-spot-vertex.yaml && ! grep -q '160.79.104.0/23' $tmp/loop-spot-vertex.yaml || { echo "vertex mode: project and region, the pod's Workload Identity, Google egress, no Anthropic key or token"; exit 1; }
grep -q '160.79.104.0/23' $tmp/loop-spot-key.yaml && ! grep -q '199.36.153.8/30' $tmp/loop-spot-key.yaml || { echo "key mode: egress to the Anthropic API only"; exit 1; }
grep -q -- '--llm-auth=key' $tmp/loop-spot-gmkey.yaml && grep -q -- '--gemini-key-file=/secrets/gemini/api-key' $tmp/loop-spot-gmkey.yaml && grep -q 'mountPath: /secrets/gemini' $tmp/loop-spot-gmkey.yaml && grep -q 'secretName: example-spot-gemini-key' $tmp/loop-spot-gmkey.yaml && ! grep -q -- '--anthropic' $tmp/loop-spot-gmkey.yaml && ! grep -q -- '--vertex' $tmp/loop-spot-gmkey.yaml && ! grep -q 'serviceAccountToken' $tmp/loop-spot-gmkey.yaml && [ "$(grep -c 'secretName:' $tmp/loop-spot-gmkey.yaml)" = 2 ] || { echo "gemini key mode: the key file and its Secret, no Anthropic or Vertex flags"; exit 1; }
grep -q '199.36.153.8/30' $tmp/loop-spot-gmkey.yaml && ! grep -q '160.79.104.0/23' $tmp/loop-spot-gmkey.yaml && ! grep -q '169.254.169.254/32' $tmp/loop-spot-gmkey.yaml || { echo "gemini key mode: egress to the Google APIs only, no metadata server"; exit 1; }
grep -q -- '--llm-auth=vertex' $tmp/loop-spot-gmvertex.yaml && grep -q -- '--vertex-project=example-project' $tmp/loop-spot-gmvertex.yaml && grep -q -- '--vertex-region=europe-west1' $tmp/loop-spot-gmvertex.yaml && ! grep -q -- '--gemini-key-file' $tmp/loop-spot-gmvertex.yaml && ! grep -q 'secretName:' $tmp/loop-spot-gmvertex.yaml && grep -q 'iam.gke.io/gcp-service-account' $tmp/loop-spot-gmvertex.yaml && grep -q '199.36.153.8/30' $tmp/loop-spot-gmvertex.yaml && grep -q '169.254.169.254/32' $tmp/loop-spot-gmvertex.yaml && ! grep -q '160.79.104.0/23' $tmp/loop-spot-gmvertex.yaml || { echo "gemini vertex mode: project and region, the pod's Workload Identity, Google egress, no key Secret"; exit 1; }
grep -q 'audience: triage-core' $tmp/loop-spot-sa.yaml && grep -q 'resourceNames:' $tmp/loop-spot-sa.yaml && grep -q 'triageagent.dev/managed: "true"' $tmp/loop-spot-sa.yaml && [ "$(grep -c 'secretName:' $tmp/loop-spot-sa.yaml)" = 1 ] || { echo "serviceAccount identity: projected core token, Role with resourceNames, one Secret (the Anthropic key)"; exit 1; }
grep -q 'resourceNames:' $tmp/loop-spot-key.yaml && { echo "secret identity must render no core Role"; exit 1; } || true
! helm template t $chart -f $chart/ci/serviceaccount-values.yaml --set core.identity=token >/dev/null 2>&1 || { echo "unknown core identity must fail"; exit 1; }
! helm template t $chart -f $chart/ci/enabled-values.yaml --set core.tokenSecret.name= >/dev/null 2>&1 || { echo "secret identity needs a core Secret name"; exit 1; }
! helm template t $chart -f $chart/ci/serviceaccount-values.yaml --set networkPolicy.telemetry.namespaceSelector=null --set networkPolicy.telemetry.podSelector=null >/dev/null 2>&1 || { echo "telemetry egress needs a target"; exit 1; }
! grep -q 'namespaceSelector: {}' $tmp/loop-spot-sa.yaml || { echo "an empty namespaceSelector would match every namespace"; exit 1; }
! helm template t $chart -f $chart/ci/federation-values.yaml --set llm.federation.ruleId= >/dev/null 2>&1 || { echo "federation needs a rule id"; exit 1; }
! helm template t $chart -f $chart/ci/federation-values.yaml --set llm.federation.orgId= >/dev/null 2>&1 || { echo "federation needs an organization id"; exit 1; }
! helm template t $chart -f $chart/ci/enabled-values.yaml --set llm.keySecret.name= >/dev/null 2>&1 || { echo "key mode needs a key Secret name"; exit 1; }
! helm template t $chart -f $chart/ci/vertex-values.yaml --set llm.vertex.project= >/dev/null 2>&1 || { echo "vertex mode needs a project"; exit 1; }
! helm template t $chart -f $chart/ci/vertex-values.yaml --set networkPolicy.google.cidrs=null >/dev/null 2>&1 || { echo "vertex mode needs egress addresses for the Google APIs"; exit 1; }
! helm template t $chart -f $chart/ci/gemini-key-values.yaml --set networkPolicy.google.cidrs=null >/dev/null 2>&1 || { echo "the gemini provider needs egress addresses for the Google APIs"; exit 1; }
! helm template t $chart -f $chart/ci/gemini-key-values.yaml --set llm.geminiKeySecret.name= >/dev/null 2>&1 || { echo "gemini key mode needs a key Secret name"; exit 1; }
! helm template t $chart -f $chart/ci/gemini-key-values.yaml --set llm.auth=federation >/dev/null 2>&1 || { echo "federation is an Anthropic auth mode"; exit 1; }
! helm template t $chart -f $chart/ci/gemini-vertex-values.yaml --set llm.vertex.project= >/dev/null 2>&1 || { echo "gemini vertex mode needs a project"; exit 1; }
! helm template t $chart -f $chart/ci/enabled-values.yaml --set llm.provider=openai >/dev/null 2>&1 || { echo "unknown provider must fail"; exit 1; }
helm template t $chart -f $chart/ci/federation-values.yaml --set llm.geminiKeySecret.name= >/dev/null || { echo "the Gemini key Secret is only needed for gemini key mode"; exit 1; }
! helm template t $chart -f $chart/ci/enabled-values.yaml --set llm.auth=oauth >/dev/null 2>&1 || { echo "unknown auth mode must fail"; exit 1; }
helm template t $chart -f $chart/ci/federation-values.yaml --set llm.keySecret.name= >/dev/null || { echo "federation must not need a key Secret"; exit 1; }
echo "chart ok"

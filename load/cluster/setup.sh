#!/usr/bin/env bash
# Creates the cluster for the load test: a real control plane in kind, and nodes
# simulated by KWOK. Takes the operator images to load as arguments.
# Delete it with: kind delete cluster --name load
set -euo pipefail
cd "$(dirname "$0")"
kwok=https://github.com/kubernetes-sigs/kwok/releases/download/v0.8.0
kind() { go run sigs.k8s.io/kind@v0.33.0 "$@"; }

kind create cluster --name load --config kind.yaml --wait 180s \
  --image kindest/node:v1.36.4@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed
for image in "$@"; do
  kind load docker-image "$image" --name load
done

# More workers than the default of 4, so that the simulated nodes keep up, and
# the handlers that serve container logs.
curl -sSfL "$kwok/kwok.yaml" |
  sed 's/^\( *\)podPlayStageParallelism: 4$/\1podPlayStageParallelism: 32\n\1enableDebuggingHandlers: true/' | kubectl apply -f -
kubectl wait --for=condition=Established crd/stages.kwok.x-k8s.io crd/clusterlogs.kwok.x-k8s.io --timeout=60s
kubectl apply -f "$kwok/stage-fast.yaml" -f stages.yaml -f logs.yaml
kubectl patch stage pod-ready --type=json -p '[{"op":"add","path":"/spec/selector/matchExpressions/-",
  "value":{"key":".spec.containers.[].image","operator":"NotIn","values":["registry.invalid/app:broken"]}}]'

log=$(mktemp)
for i in $(seq 1 200); do
  printf '2027-01-01T00:00:00.000000000Z stderr F time="2027-01-01T00:00:00Z" level=error msg="query failed" attempt=%d error="dial tcp 10.96.14.7:5432: connect: connection refused"\n' "$i"
done > "$log"
kubectl --namespace kube-system create configmap load-logs --from-file=app.log="$log"
rm "$log"
kubectl --namespace kube-system patch deployment kwok-controller --patch '
spec:
  template:
    spec:
      containers:
        - name: kwok-controller
          volumeMounts:
            - {name: load-logs, mountPath: /load}
      volumes:
        - name: load-logs
          configMap: {name: load-logs}
'
kubectl --namespace kube-system rollout status deployment/kwok-controller --timeout=180s

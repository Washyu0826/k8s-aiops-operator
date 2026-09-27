# AI Operator

A Go-based Kubernetes operator that observes Pod failures and records reviewable
`FixSuggestion` resources. This release is a **rule-based, advisory-only baseline**:
it does not call an LLM, delete Pods, change workloads, or report a repair as successful.

## What works

- Detects image pull failures, crash loops, OOM termination, container configuration
  errors, failed Pods, init-container failures, and unschedulable Pods.
- Collects events by Pod UID and bounded current/previous logs for the affected
  container. Collection has a 10-second deadline. Raw logs and event messages are
  neither persisted in suggestions nor printed to the operator log.
- Deduplicates by namespace, Pod UID, container, and normalized failure reason.
  `ErrImagePull` and `ImagePullBackOff` share one diagnosis. Controller restarts do
  not create another suggestion for the same fingerprint.
- Reconciles suggestion status separately, so an interrupted create/status sequence
  can recover even if the original Pod has disappeared.
- Uses namespace-scoped RBAC, leader election, health probes, graceful shutdown,
  a non-root container, and a paginated JSON API.

## Architecture

```mermaid
flowchart LR
    P[Pod watch] --> D[Detect failure]
    D --> F[Check durable fingerprint]
    F --> E[Collect bounded evidence]
    E --> R[Rule diagnosis]
    R --> C[Create FixSuggestion]
    C --> S[Suggestion controller]
    S --> T[Proposed status]
    C --> A[Read-only JSON API]
```

`main.go` wires the manager. `internal/controller` owns observation and status
reconciliation. `ai` currently contains only deterministic diagnostic rules.
`api/v1` defines the CRD types and deep-copy implementations. `web` serves the API.

## Build and test

Prerequisite: the Go version declared in `go.mod` (currently 1.26.5).

```sh
go test ./...
go vet ./...
go build -o bin/operator .
docker build -t ai-operator:dev .
```

The Docker build compiles a Linux binary from source; the old `operator.exe` is not
used. Both Dockerfiles produce a non-root scratch image with CA certificates.
CI runs race-enabled tests, static analysis, and a container build/entry-point check.
CI does not yet run a Kubernetes cluster integration test.

## Run in an isolated local cluster

Prerequisites: a running Docker engine, `kind`, and `kubectl`. These commands create
a dedicated cluster rather than deploy into the current kubeconfig context.

```sh
kind create cluster --name ai-operator-demo
docker build -t ai-operator:dev .
kind load docker-image ai-operator:dev --name ai-operator-demo
kubectl --context kind-ai-operator-demo apply -f crd.yaml
kubectl --context kind-ai-operator-demo wait --for=condition=Established crd/fixsuggestions.ai-operator.io --timeout=60s
kubectl --context kind-ai-operator-demo apply -f rbac.yaml -f deployment.yaml
kubectl --context kind-ai-operator-demo rollout status deployment/ai-operator --timeout=120s
kubectl --context kind-ai-operator-demo apply -f examples/image-pull-failure.yaml
kubectl --context kind-ai-operator-demo get fixsuggestions -w
```

The example uses the reserved `.invalid` domain to trigger image pull failure.
A suggestion should appear with `source: rules`, `phase: Proposed`, and
`applied: false`. Image pull retries should not create duplicate suggestions for
that Pod and container. The original Pod must remain present with the same UID.
Its failure is intentional and will not be repaired by this release.

Inspect the result and open the API in a second terminal:

```sh
kubectl --context kind-ai-operator-demo get fixsuggestions -o yaml
kubectl --context kind-ai-operator-demo port-forward deployment/ai-operator 8081:8081
```

Then open `http://127.0.0.1:8081/suggestions`.
Use a different local port if 8081 is occupied, for example `8083:8081`.

The API has no application authentication. It is intended for trusted internal
access through Kubernetes-authorized port forwarding; do not publish it through
an unauthenticated public ingress. Local execution binds the API to loopback.

## API and configuration

`GET /suggestions` returns at most 100 objects from the configured namespace:

```json
{"items": [], "continue": "optional-opaque-token"}
```

For another page, pass the URL-encoded token as `?continue=...`. An expired token
returns HTTP 410; restart from the first page. Requests for another namespace are
rejected. Other HTTP methods return 405. This replaces the prototype's bare array.

| Flag | Default | Purpose |
| --- | --- | --- |
| `--namespace` | `default` | The single namespace to observe |
| `--http-address` | `127.0.0.1:8081` | Suggestion API listen address |
| `--probe-address` | `:8082` | `/healthz` and `/readyz` |
| `--leader-elect` | `true` | Namespace-scoped coordination lease |

In the Deployment, the namespace comes from the downward API and the HTTP listener
binds to `:8081` for port forwarding. No AI API key or `AI_MODE` is required.
For another namespace, update metadata namespaces and the RoleBinding subject
namespace together. Keep the watched namespace and Role scope aligned.

## Upgrading the prototype

Apply the new CRD and namespace-scoped RBAC before rolling out the new image.
The old `ClusterRoleBinding/ai-operator-binding` still grants cluster-wide access
if left installed. In the intended cluster, remove that legacy binding and role
after checking that they belong to this prototype:

```sh
kubectl --context YOUR_CONTEXT get clusterrolebinding ai-operator-binding -o yaml
kubectl --context YOUR_CONTEXT delete clusterrolebinding ai-operator-binding
kubectl --context YOUR_CONTEXT delete clusterrole ai-operator-role
```

Existing suggestions are retained and are not relabeled or automatically adopted.
The old Pod `ai-operator/restart-count` annotation is no longer read or written.
After rebuilding the mutable local `:dev` tag, reload it into kind and restart the
Deployment. Use immutable version tags/digests for shared deployments.

## Current limits and next milestones

`Proposed` is a historical diagnosis, not a statement that the Pod is still faulty
or has recovered. Suggestions are not automatically expired or garbage-collected.
The same failure recurring on the same Pod UID remains one record; a replacement
Pod UID creates a new record. Workload-level incident grouping and distinct fault
episodes are planned. Evidence is captured once; a collection failure is recorded
as a warning and does not prevent a status-based diagnosis.

The rules consume structured status. Logs/events are collected for the future
diagnostic interface, but this release records only their availability and does
not claim to infer a root cause from their contents. OOMKilled does not establish
that increasing a container limit is appropriate. All proposed actions require
human investigation and have no executor in this release.

Next: workload-level incidents and lifecycle state; one bounded, approved repair
with post-change verification; then an optional LLM provider and a fault benchmark.
See [the development roadmap](docs/ROADMAP.md) for acceptance criteria.

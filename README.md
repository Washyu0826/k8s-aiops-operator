# k8s-aiops-operator

A Kubernetes operator that diagnoses workload failures from collected evidence
and applies **human-approved** fixes with **rollout verification**.

![Review page](docs/review-page.png)

*The review page with sample data. Try it without a cluster: `go run ./web/demo`.*

## Why

Kubernetes already restarts failed containers. This project is about the
failures a restart does **not** fix: a wrong image tag, a memory limit that is
too small, a missing ConfigMap. For those, someone has to gather the same
scattered evidence every time, decide what is wrong, change the owning workload,
and then check that the change actually worked.

The operator gathers the evidence and makes the fix a controlled, recorded step
instead of an ad-hoc `kubectl edit`.

## Design principles

- **Rules decide, a model may explain.** The proposed action comes from
  Kubernetes status alone. An optional model (Zhipu GLM or Alibaba Cloud Qwen) can
  say why a container crashes. It must quote the evidence, every quote is looked
  up in the original text, and nothing acts on its answer.
- **Humans approve, the operator executes.** A person supplies the exact image or
  memory limit. There is no automatic mode.
- **Re-check before acting.** Immediately before a change, the operator confirms
  that the failure still exists and the target is still the same object.
- **Verify, don't assume.** A successful API call is not a successful repair. The
  operator follows the rollout, and restores the old value if the change did not
  help, unless somebody else has changed the workload since.
- **Least privilege.** Rights in one namespace, and none to delete anything.

## Status

| Area | Status |
|---|---|
| Detection, incidents per workload, evidence collection | Done, run on kind |
| `fix_image` and `increase_memory` with verification and rollback | Done, run on kind |
| Correct under crashes, stale caches, concurrent edits and two leaders | 134,000 runs in simulation, 28 fault cases on a real cluster (kind) in CI. See [how](docs/correctness.md) |
| Metrics, alerts with runbooks, dashboard, leader failover | Done, run on kind |
| Review page with incident reports | Done; reading real container output from the page is not yet tried on a cluster |
| Model explanation of crashes | Built and tested against a stand-in; quality with real models not measured yet |
| Evaluation on reproducible faults | 45 development cases run with rules only, [provisional](eval/results/dev-2026-10-25.md); 15 held-out cases not run |
| Alibaba Cloud (ACK) deployment with Terraform | Planned |
| Load tests, login for the review page | Planned |

## What works

- Detects image pull failures, crash loops, OOM termination, container configuration
  errors, failed Pods, init-container failures, and unschedulable Pods.
- Collects events by Pod UID and bounded current/previous logs for the affected
  container. Collection has a 10-second deadline. Raw logs and event messages are
  neither persisted in suggestions nor printed to the operator log.
- Groups failures into workload-level incidents: the fingerprint is the Pod's
  nearest controller (Deployment via its ReplicaSet, StatefulSet, DaemonSet, Job;
  the Pod itself when bare), its template revision (`pod-template-hash` /
  `controller-revision-hash`), the container, and a failure family. Replicas of
  one revision share one suggestion that lists the affected Pods and their
  restarts; `Error` and `CrashLoopBackOff` (or `ErrImagePull` and
  `ImagePullBackOff`) are one incident. A new revision that fails again is a new
  incident. Controller restarts do not create another suggestion.
- A recurrence within 30 minutes after a suggestion closes is merged into it; after
  that a new numbered suggestion is opened. If an approved change is followed by a
  new failure on the same Deployment, the new suggestion records `causedBy`, the
  original change is rolled back, and the review page says it did not work.
- Reconciles suggestion status separately, so an interrupted create/status sequence
  can recover even if the original Pod has disappeared.
- Persists a fault-handling state machine per suggestion (`Proposed` → `Approved`/
  `Rejected` → `Executing` → `Verifying` → `Resolved`/`RolledBack`/`Failed`, plus `Obsolete` when
  the workload is gone or someone else replaced the approved value) that survives an
  operator restart at any point. Each change to a Deployment carries a mark naming the
  suggestion, so after a restart the operator knows whether the change was made and by
  whom. See [Staying correct when things fail](docs/correctness.md).
- Supports two controlled remediation actions end to end, `fix_image` and
  `increase_memory`. A human reviews the evidence in the web UI and supplies the
  exact image reference or memory limit to apply; the operator re-checks that the Deployment is the same object (UID)
  and still has the Pod template that failed, and that a Pod of it still shows the diagnosed failure (currently, or as a
  termination in the last 10 minutes that the container restarted from, so a
  crash-looping container is not mistaken for a recovered one while it is
  briefly running), patches only that container,
  then polls the Deployment's own rollout status (not just "the PATCH returned
  200") before marking the suggestion `Resolved`. A bare Pod with no Deployment
  owner, or a failure that already cleared, cause the operator to abstain rather
  than guess.
- `increase_memory` is proposed only when the container was `OOMKilled`, has a
  memory limit in its template, and runs on a node reporting
  `MemoryPressure=False` (reading the Node needs the optional
  `examples/node-reader-rbac.yaml`; without it, or if the read fails, OOM failures
  are only offered `investigate`). The approved limit must be 1.25-2x the
  diagnosed one and fit every Container LimitRange maximum and the namespace
  ResourceQuotas across all replicas; the form pre-fills 1.5x and an explicit
  request scales with the limit. The policy is checked at approval and again
  before the patch. The change counts as `Resolved` only after the rollout and an
  observation window (`--memory-soak`, default 10 minutes) without a new
  `OOMKilled`.
- If verification fails (deadline, progress deadline, a follow-up failure, or a
  new OOM during the window), the operator restores exactly the values it changed
  (phase `RolledBack`), but only if the Deployment's generation is still the one
  its own patch produced. If anyone else changed the Deployment since, it stops at
  `Failed` and leaves the decision to a human. After two failed or rolled-back
  changes on a workload within 24 hours, further approvals fail before any
  mutation.
- Exports Prometheus metrics for detection delay, human decisions, how approved
  changes ended and model cost, with tested alerts, a runbook for each, and a Grafana
  dashboard. See [Monitoring](#monitoring).
- Uses namespace-scoped RBAC, leader election, health probes, graceful shutdown,
  a non-root container, and a paginated JSON API plus a [review page](#review-page).

## Architecture

```mermaid
flowchart LR
    P[Pod watch] --> D[Detect failure]
    D --> F[Check durable fingerprint]
    F --> E[Collect bounded evidence]
    E --> R[Rule diagnosis]
    R --> C[Create FixSuggestion: Proposed]
    C --> UI[Web review UI]
    UI -->|approve with image or limit| AP[Approved]
    UI -->|reject| RJ[Rejected, terminal]
    AP --> EX[Executing: patch the Deployment]
    EX --> V[Verifying: poll rollout status]
    V -->|ready, no new failure| OK[Resolved]
    V -->|timeout or new failure| RB[RolledBack]
    V -->|same, but someone else changed the Deployment| FA[Failed]
```

`main.go` wires the manager and its controllers: `PodReconciler` (detection),
`SuggestionReconciler` (Proposed status), `RemediationReconciler` (Approved →
Executing → Verifying → terminal) and, when a model is configured,
`DiagnosisReconciler` (root-cause explanation). `ai` contains the diagnostic rules and
the model client, and `internal/metrics` the operator's own metrics. `api/v1` defines the CRD types and deep-copy implementations.
`web` serves the JSON API, the review page with its reports, and the approve/reject endpoints.

## Build and test

Prerequisite: the Go version declared in `go.mod` (currently 1.26.5).

```sh
go test ./...
go vet ./...
go build -o bin/operator .
docker build -t ai-operator:dev .
```

The Docker build compiles a Linux binary from source. Both Dockerfiles produce a non-root scratch image with CA certificates.
CI runs race-enabled tests, static analysis, and a container build/entry-point check.
It also explores crashes, stale reads and concurrent writers at every API call, and
compares the simulated API server used for that with a real one
([details](docs/correctness.md)). A second job creates a kind cluster and repeats the
faults on it.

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
A suggestion should appear with `phase: Proposed` and `applied: false`. Image pull retries should not create duplicate suggestions for
that Pod and container. The original Pod must remain present with the same UID.
Its failure is intentional and will not be repaired by this release.

Inspect the result and open the review UI in a second terminal:

```sh
kubectl --context kind-ai-operator-demo get fixsuggestions -o yaml
kubectl --context kind-ai-operator-demo port-forward deployment/ai-operator 8081:8081
```

Then open `http://127.0.0.1:8081/` (the review page) or `http://127.0.0.1:8081/suggestions`
(the JSON API). Use a different local port if 8081 is occupied, for example `8083:8081`.

The API/UI has no application authentication. It is intended for trusted internal
access through Kubernetes-authorized port forwarding; do not publish it through
an unauthenticated public ingress. Local execution binds the API to loopback.

### Demo: approve a real fix and watch it verify

`image-pull-failure.yaml` above is a bare Pod with no owner — a deliberate
**negative case**: the operator can only detect and diagnose it, never patch it,
because there is no Deployment to safely mutate. To see the full
Approved → Executing → Verifying → Resolved path, apply the Deployment-owned
demo case instead:

```sh
kubectl --context kind-ai-operator-demo apply -f examples/deployment-bad-image.yaml
kubectl --context kind-ai-operator-demo get fixsuggestions -w
```

Once a `Proposed` suggestion appears for `web-bad-image`, open the review page,
enter a real, pullable image reference (e.g. `nginx:1.27`) in the Approve form,
and submit. Watch the phase progress with:

```sh
kubectl --context kind-ai-operator-demo get fixsuggestion -w -o custom-columns=NAME:.metadata.name,PHASE:.status.phase,MESSAGE:.status.message
kubectl --context kind-ai-operator-demo rollout status deployment/web-bad-image
```

It should reach `Resolved` once the new Pod is `Ready`. If you approve an image
that also fails to pull, the rollout creates a new template revision: a second
suggestion appears with `causedBy` pointing at the first, and the first change is
rolled back without waiting for its verification deadline.

## API and configuration

`GET /suggestions` returns at most 100 objects from the configured namespace:

```json
{"items": [], "continue": "optional-opaque-token"}
```

For another page, pass the URL-encoded token as `?continue=...`. An expired token
returns HTTP 410; restart from the first page. Requests for another namespace are
rejected. Other HTTP methods return 405.

`GET /` and `GET /incidents/{name}` render the review page. `POST /suggestions/{name}/approve` (form
fields `image`, `approvedBy`) moves a `Proposed` suggestion to `Approved`;
`POST /suggestions/{name}/reject` (form field `reason`) moves it to the terminal
`Rejected` phase. Both return 409 if the suggestion is no longer `Proposed`
(already decided, or already picked up by the remediation controller), and 400
if `fix_image` is approved without an image reference.

| Flag | Default | Purpose |
| --- | --- | --- |
| `--namespace` | `default` | The single namespace to observe |
| `--http-address` | `127.0.0.1:8081` | Suggestion API listen address |
| `--probe-address` | `:8082` | `/healthz` and `/readyz` |
| `--metrics-address` | `127.0.0.1:8083` | Prometheus `/metrics`; `0` disables it |
| `--leader-elect` | `true` | Namespace-scoped coordination lease |
| `--memory-soak` | `10m` | OOM-free window a memory increase must survive after rollout |

In the Deployment, the namespace comes from the downward API and the HTTP listener
binds to `:8081` for port forwarding. No AI API key is required.
For another namespace, update metadata namespaces and the RoleBinding subject
namespace together. Keep the watched namespace and Role scope aligned.

## Review page

- **One line per incident, whoever must act first.** Detection, explanation, decision,
  change and check are shown with their times, and the page follows the operator without
  a reload.
- **Every conclusion leads to its evidence.** Clicking a line the model quoted opens the
  container's output at that line. The output is read live, redacted and not stored; when
  the Pod is gone or the read fails, the page says so instead of showing an empty log.
- **An approval states its consequences first:** which field changes, how long the operator
  watches, and when it rolls back. The form is not offered where the executor is certain to
  refuse, for example for a StatefulSet.
- **A report per incident**, to print, save as PDF or download as Markdown
  (`/incidents/{name}/report` and `report.md`). It ends with what it leaves out, such as
  events that could not be read or quotes that were dropped.

The page is rendered in Go and compiled into the binary, without a build step or anything
loaded from the internet, because it is used through `kubectl port-forward`. It works
without JavaScript, except for the live updates. Logs and model answers are untrusted: they
are escaped, and a Content-Security-Policy forbids foreign scripts. Approvals posted by
another website are refused. There is no login yet, so the name of the approver is what was
typed.

## Monitoring

![Dashboard during a fault-injection run](docs/dashboard.png)

*Injected faults on a local kind cluster, with a stand-in for the model that was
switched off halfway through.*

With the Prometheus Operator installed, or Managed Service for Prometheus on Alibaba
Cloud ACK:

```sh
kubectl apply -f monitoring/podmonitor.yaml -f monitoring/alerts.yaml
kubectl apply -f monitoring/networkpolicy.yaml   # set your monitoring namespace first
```

Import `monitoring/dashboard.json` into Grafana. On ACK, the Prometheus agent
(`arms-prometheus-*` in `arms-prom`) reads alert rules from the cluster only when it is
started with `--alert=true`.
[docs/monitoring.md](docs/monitoring.md) lists the metrics, explains the design and has
a runbook for every alert.

The NetworkPolicy matters beyond metrics: without it, any Pod in the cluster can reach
the review API, which has no login, and approve a change.

## Current limits and next milestones

`Proposed` is a historical diagnosis, not a statement that the Pod is still faulty
or has recovered — the remediation controller re-checks this itself before acting.
Suggestions are not automatically expired or garbage-collected. Evidence and the
diagnosis come from the first Pod of an incident and are not refreshed as more
Pods are affected, so what a reviewer approves does not change underneath them.
The 30-minute cooldown is fixed. A recurrence merged into a closed suggestion
updates its affected Pods but does not reopen it.

Executors only patch Deployments; StatefulSets, DaemonSets, and bare Pods are
refused, not guessed at. Each suggestion gets one execution attempt and is never
retried automatically. A rollback is not itself verified beyond the API accepting
it. After a rollback, the follow-up suggestion for the abandoned revision stays
`Proposed`; approving it fails safely because the Deployment is no longer on that
revision. Any other change to the Deployment after the approved one prevents a
rollback, including an autoscaler changing the replica count. A memory limit that comes from a LimitRange default rather
than the template is not patched.

The rules consume structured status. They record only whether logs and events were
available and do not infer a root cause from their contents; the optional model
below does that for crashes. OOMKilled alone does not
establish that a larger limit is appropriate, which is why `increase_memory`
needs the node and limit preconditions above and a human-chosen value.

### Optional root-cause explanation

For most failures Kubernetes status already names the problem. A crash is the
exception: `CrashLoopBackOff` says that a container keeps exiting, not why, and
`RunContainerError` that it cannot start. With an API key, a separate controller asks a model that one question and writes the
answer to `status.diagnosis`:

- The model picks one cause from a fixed list (`app_bad_command`,
  `app_missing_env`, `app_exits_error`, `invalid_probe`,
  `init_container_failure`) or answers `undetermined`.
- It must quote the logs or events. The operator looks each quote up in the text
  it sent; an answer without a single real quote is rejected. "Back-off restarting"
  events are not sent, because a symptom must not pass as evidence.
- It cannot affect a fix. The answer has no field for an action, and no controller
  reads `status.diagnosis`.
- It cannot slow down detection. The rule-based suggestion is created first, and
  the model has its own queue, a 15 s timeout and at most two attempts.
- Every attempt's outcome, tokens and latency are recorded.

**What leaves the cluster:** the last 8 KB of the current and previous container
logs, plus Pod events. Credentials, email addresses and private IPv4 addresses are
replaced with `[REDACTED]` first. Redaction works from patterns and can miss a
secret that is printed without a telling name or format, so the feature is off
unless a key is configured. Up to three verified, redacted quotes are stored in
the `FixSuggestion`.

| Provider | Secret (key `api-key`) | Default model |
|---|---|---|
| `zhipu` | `zhipu-api` | `glm-4.5` |
| `qwen` | `dashscope-api` | `qwen3.8-flash` |

```sh
kubectl create secret generic dashscope-api --from-literal=api-key=<key>
kubectl set env deployment/ai-operator LLM_PROVIDER=qwen
```

| Variable | Meaning |
|---|---|
| `LLM_PROVIDER` | `zhipu` or `qwen`; required only when both Secrets exist |
| `LLM_MODEL` | Model id, if not the default |
| `LLM_ENDPOINT` | Full `https` chat completions URL. Model Studio keys are bound to a region; the default is Beijing |
| `LLM_THINKING` | `off` (default) or `on`. GLM-5.3 and later reject `off` |

A contradictory setting, such as a provider without its key, stops the operator
at startup instead of silently running rules only.

Next: running the fault benchmark in `eval/` to compare rule-only vs. LLM-assisted diagnosis. See
[the development roadmap](docs/ROADMAP.md) for acceptance criteria.

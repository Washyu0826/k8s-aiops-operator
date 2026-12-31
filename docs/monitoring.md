# Monitoring the operator

The operator repairs other workloads, so its own failures are easy to miss: when it
stops, nothing breaks, and Pods simply stay broken. These metrics and alerts exist
to make that visible.

| File | What it is |
| --- | --- |
| `monitoring/podmonitor.yaml` | Scrape configuration (Prometheus Operator CRD) |
| `monitoring/alerts.yaml` | Eight alerts (PrometheusRule) |
| `monitoring/alerts_test.yaml` | `promtool` tests that each alert fires, and stays quiet, when it should |
| `monitoring/dashboard.json` | Grafana dashboard |
| `monitoring/networkpolicy.yaml` | Lets only the monitoring namespace reach the operator |

Metrics are served over plain HTTP on `--metrics-address` (`127.0.0.1:8083` by
default, `:8083` in `deployment.yaml`; `0` turns them off). They contain no Pod names,
log text or secrets. Checking a token on every scrape would need cluster-wide
permission to create TokenReviews, which this operator otherwise does without, so
access is limited by the NetworkPolicy instead.

## Metrics

| Metric | Type | Labels |
| --- | --- | --- |
| `ai_operator_incidents_total` | counter | `family`, `action` |
| `ai_operator_detection_delay_seconds` | histogram | `family` |
| `ai_operator_decisions_total` | counter | `action`, `decision` |
| `ai_operator_decision_wait_seconds` | histogram | `action` |
| `ai_operator_remediations_total` | counter | `action`, `outcome` |
| `ai_operator_remediation_duration_seconds` | histogram | `action`, `outcome` |
| `ai_operator_diagnoses_total` | counter | `provider`, `model`, `outcome` |
| `ai_operator_diagnosis_duration_seconds` | histogram | `provider`, `model` |
| `ai_operator_diagnosis_tokens_total` | counter | `provider`, `model`, `direction` |
| `ai_operator_suggestions` | gauge | `phase`, `action` |
| `ai_operator_oldest_suggestion_timestamp_seconds` | gauge | `phase`, `action` |

controller-runtime adds reconcile, work queue, API client and leader election metrics.

Remediation outcomes: `resolved`, `rolled_back`, `failed` (changed and left that
way), `refused` (a safety check stopped it before any change), `not_needed` (the
failure had already cleared) and `obsolete` (the workload is gone, or someone else
replaced the approved value before it was verified).

Design choices:

- **Gauges are read from the objects at scrape time.** A restart cannot leave them
  wrong. Only the leader reports them, because a sum over two replicas would count
  every suggestion twice.
- **Durations start from timestamps in the object**, so a restart in the middle of a
  fix does not shorten its measured time.
- **Every counter starts at 0.** `increase()` sees no change in a counter whose first
  value is already 1, so without this the first rollback after a start would never
  alert. An event before the first scrape of a new process is still missed.
- **No Pod, workload or namespace labels.** They grow without bound, and the
  `FixSuggestion` objects already say which workload is affected. Failure reasons
  outside the known families are counted as `other`.
- **Detection delay covers crashes and OOM kills only.** Kubernetes records when a
  container exited, but not when an image first failed to pull. A failure that returns after its
  suggestion closed is not measured either: the time since its last exit is the
  kubelet's backoff.

## Alerts

Alerts fire only for something a person can act on. There is deliberately none for
suggestions waiting for approval: a suggestion stays `Proposed` when its failure
clears by itself, so that alert would never go quiet. The dashboard shows the number.

### AIOperatorDown

No replica has led for 3 minutes. The process is down, cannot renew its lease, or is
not being scraped. New failures are not detected and running fixes are not verified.

1. `kubectl get pods -l app=ai-operator` and `kubectl logs deploy/ai-operator --previous`.
2. If the Pod is healthy, check the scrape: the target in Prometheus, the NetworkPolicy
   namespace, and the lease with `kubectl get lease ai-operator.ai-operator.io -o yaml`.

Nothing is lost: state lives in the `FixSuggestion` objects, and failures that are still
present are picked up at the next start. The alert also fires with `--leader-elect=false`,
which exports no leader metric.

### AIOperatorWorkerStuck

A controller has spent over 2 minutes on one object. Each controller handles one object
at a time, so its whole queue is waiting. All external calls have deadlines (10 s for
evidence, 15 s for the model), so this points to an API server that accepts requests
without answering, or to a bug.

1. Check API server latency and the operator's log for its last line.
2. Restarting the Pod is safe at any point of a fix.

### AIOperatorReconcileErrors

Over 10% of a controller's reconciles fail. Failed objects are retried with backoff.
Common causes are missing RBAC after an upgrade (`forbidden` in the log), an old CRD, and
an overloaded API server.

### AIOperatorDetectionSlow

At least three crashes in 30 minutes took over 10 seconds to get a suggestion. Look for an
operator restart in that period, then at `workqueue_depth{name="pod-detection"}`. A deep
queue usually means that reading events and logs is slow.

### AIOperatorChangeFailed

An approved change was applied, did not work, and was **not** rolled back, because
someone else changed the Deployment afterwards or a restart left it unclear whether the
change landed. This is the one case where the operator leaves a workload modified.

1. `kubectl get fixsuggestions | grep Failed`, then read `status.message`.
2. `status.target` holds the previous image or memory. Compare it with
   `kubectl rollout history` and decide which value is right.

### AIOperatorChangeRolledBack

An approved change did not work and its previous values were restored. The original failure
is still there. After two such results on a workload within 24 hours the operator refuses
further changes to it.

### AIOperatorRemediationStuck

An approved change has made no progress: over 2 minutes before the patch, or over 20
minutes in verification. The normal maximum is the 3-minute rollout deadline plus
`--memory-soak`. Raise the threshold together with that flag. Check
AIOperatorReconcileErrors and the log for the suggestion's name.

### AIOperatorModelFailing

Over half of at least four root-cause calls in 30 minutes gave no usable answer. Detection
and fixes are not affected.

- `Failed`: no usable response. `status.diagnosis.message` says whether it was a timeout, a
  certificate, the key or the quota.
- `Rejected`: the model answered but quoted text that is not in the logs. Try another model.

## Testing the alerts

`promtool` reads plain rule files, not the CRD form, so extract the rules first:

```sh
yq '.spec' monitoring/alerts.yaml > monitoring/rules.yaml
promtool test rules monitoring/alerts_test.yaml
```

`go test ./internal/metrics` also checks that every `ai_operator_` selector in the alerts
and the dashboard matches a series the operator exports. A misspelled label is not an
error in Prometheus. It returns no data, and the alert never fires.

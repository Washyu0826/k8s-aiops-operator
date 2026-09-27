# Development roadmap

## 1. Reproducible advisory baseline

- Source compiles; custom objects implement runtime.Object correctly.
- Source-built Linux container, namespace RBAC, probes, leader lease, CI.
- Persistent suggestion identity and independent status reconciliation.
- Tests for duplicate observation, retryable API failures, status recovery, OOM
  evidence, init containers, bounded previous logs, and API scope/cancellation.
- Acceptance: the image-pull example produces one Proposed suggestion and does
  not mutate the failing Pod. Run this in an isolated real cluster in addition to
  unit tests; fake clients do not validate RBAC, CRD pruning, or scheduling.

## 2. One complete controlled repair

- Resolve owner chains and group incidents by workload UID, rollout revision,
  container, and failure fingerprint. Keep separate failure episodes.
- Persist Detected, Diagnosing, Proposed, Approved, Executing, Verifying, Resolved,
  Failed, and rollback states. Use optimistic concurrency for transitions.
- Start with an explicit image change to a user-approved, verified image reference.
- Recheck target UID/revision and incident state immediately before the mutation.
- Persist attempt IDs, cooldowns, and attempt budgets outside the affected Pod.
- Verify rollout and sustained readiness, then record results. A successful PATCH
  is not a successful repair. On conflict, stop rather than overwrite user changes.
- Acceptance: controller restart/repeated events do not execute twice; validation
  failure is observable; rollback only runs against the expected revision.

## 3. Evidence-based AI assistance

- Introduce a diagnosis-provider interface only when a second provider is added.
- Keep rule mode as the test baseline. Add structured LLM output, evidence IDs,
  redaction, deadlines, cancellation, bounded retries, and a cost budget.
- Treat logs/runbooks as untrusted evidence. Validate proposed actions against
  policy; never execute generated shell commands.
- Add a review workbench with incident timeline, evidence, proposed diff,
  approve/reject commands, and post-change results.
- Acceptance: model outages do not block other incidents; malformed output is
  rejected; evidence-poor cases abstain; sensitive data is not sent unredacted.

## 4. Measured outcomes

- Reproducible scenarios: wrong image, registry auth failure, OOM, missing
  configuration, application crash, scheduling failure, and healthy controls.
- Separate development and held-out scenarios; compare rules, LLM, and hybrid.
- Measure root-cause accuracy, incorrect-action rate, abstention, diagnosis latency,
  recovery time, and model cost. Account for Kubernetes' own recovery behavior.
- Publish commands, environment, sample size, failure cases, and actual results.
- Acceptance: another engineer can reproduce the report without private data.

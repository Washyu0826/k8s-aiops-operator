# Development roadmap

## 1. Reproducible advisory baseline

Status: **done**, including a live-cluster run (kind v1.32.2, 2026-10-23).

- [x] Source compiles; custom objects implement runtime.Object correctly.
- [x] Source-built Linux container, namespace RBAC, probes, leader lease, CI.
- [x] Persistent suggestion identity and independent status reconciliation.
- [x] Tests for duplicate observation, retryable API failures, status recovery, OOM
      evidence, init containers, bounded previous logs, and API scope/cancellation.
- [x] Acceptance: the image-pull example produces one Proposed suggestion and does
      not mutate the failing Pod, run in an isolated real cluster. Verified on kind
      with the six scenarios in `chaos/`; the run also found a duplicate-incident
      bug for crash loops that fake clients could not show (fixed in section 2).

## 2. One complete controlled repair

Status: **core path done** (`fix_image` only); grouping/rollback explicitly deferred (see below).

- [x] Resolve the owner chain (Pod -> ReplicaSet -> Deployment) at execution time;
      refuse (fail closed) for any workload kind that doesn't resolve to a Deployment.
- [x] Group incidents by workload UID/rollout revision across Pod replacements,
      with failure families, a fixed 30-minute recurrence cooldown, and `causedBy`
      links from a failure that follows an approved change. Verified live: three
      failing replicas produce one suggestion; a wrong approved image produces a
      linked follow-up and fails the original within seconds.
- [x] Persist Proposed, Approved, Rejected, Executing, Verifying, Resolved, Failed.
      Use optimistic concurrency (`MergeFromWithOptimisticLock`) for every status
      transition. `Obsolete` and `RolledBack` were added later as terminal phases.
- [x] Start with an explicit image change to a human-approved, verified image
      reference (`ApprovalInfo.Image`, entered via the web review UI, never
      invented by the operator).
- [x] Recheck the Deployment UID, the diagnosed failure on any of its Pods, and the
      container's live image
      immediately before mutating anything, and again on every re-entry into
      `execute()` (crash/restart safe: re-checks before ever re-patching).
- [x] Attempt budgets: two failed or rolled-back changes per workload within
      24 hours lock automated remediation for it. Each suggestion still gets one
      attempt and is never retried automatically.
- [x] Second action, `increase_memory`, with node/limit preconditions, a
      1.25-2x bound checked against LimitRanges and ResourceQuotas at approval
      and before the patch, proportional requests, and a 10-minute OOM-free
      observation window after rollout. Verified live on kind (2026-10-24).
- [x] Verify rollout and sustained readiness (`ObservedGeneration`, `UpdatedReplicas`,
      `ReadyReplicas`, and the Deployment's own `ProgressDeadlineExceeded`
      condition) before declaring `Resolved`. A successful PATCH alone never marks
      `Resolved`. On an Update conflict, the reconciler backs off and re-reads
      rather than overwriting a concurrent change.
- [x] Conditional rollback: on failed verification, restore exactly the values
      recorded before the patch, only if the Deployment's generation is still the
      one our patch produced; otherwise stop at `Failed` for a human.
- Acceptance (met): controller restart/repeated reconciles do not execute twice
  (`TestExecuteResumingFromExecutingDoesNotDoublePatch`); an unowned Pod or a
  cleared failure fails closed/abstains rather than guessing
  (`TestExecuteFailsWhenPodHasNoDeploymentOwner`,
  `TestExecuteAbstainsWhenFailureNoLongerObserved`); a missed rollout deadline or
  an explicit `ProgressDeadlineExceeded` both fail rather than hang
  (`TestVerificationFailureRollsBackUnchangedDeployment`); rollback only runs
  against the expected revision
  (`TestVerificationFailureDoesNotRollBackAfterAnotherChange`).
- [x] Crash, lost response, stale cache, concurrent writer and second leader at every
      API call of the repair path: [correctness.md](correctness.md).
- [x] The same faults on a real cluster, in CI (`e2e/`).
- [ ] Decide rollback by the Pod template instead of the generation, so that an
      autoscaler does not prevent it.

## 3. Evidence-based AI assistance

- Introduce a diagnosis-provider interface only when a second provider is added.
- Keep rule mode as the test baseline. Add structured LLM output, evidence IDs,
  redaction, deadlines, cancellation, bounded retries, and a cost budget.
- Treat logs/runbooks as untrusted evidence. Validate proposed actions against
  policy; never execute generated shell commands.
- [x] Review workbench with incident timeline, evidence linked to the live output, the
      proposed change, approve/reject, post-change results and a report per incident.
- [ ] Login for the review page (TokenReview and SubjectAccessReview).
- Acceptance: model outages do not block other incidents; malformed output is
  rejected; evidence-poor cases abstain; sensitive data is not sent unredacted.

## 4. Operating the operator

Status: **monitoring done**, cloud deployment and load tests next.

- [x] Metrics, eight alerts with runbooks and `promtool` tests, a Grafana dashboard and a
      NetworkPolicy. Verified on kind with Prometheus 2.54: the outage, rollback,
      failed-change and model-failure alerts fired for injected faults, and a standby
      replica took over 17 s after the leader was killed.
- [ ] Terraform for an Alibaba Cloud ACK cluster and image registry, deployment from CI,
      and one command to tear everything down.
- [ ] Load and failure tests with published numbers: many failing Pods, a killed leader,
      a slow API server and an unreachable model.
- [ ] Close a `Proposed` suggestion when its failure clears, and expire finished ones.
      Until then the number waiting for approval is too noisy to alert on.

## 5. Measured outcomes

- Reproducible scenarios: wrong image, registry auth failure, OOM, missing
  configuration, application crash, scheduling failure, and healthy controls.
- Separate development and held-out scenarios; compare rules, LLM, and hybrid.
- Measure root-cause accuracy, incorrect-action rate, abstention, diagnosis latency,
  recovery time, and model cost. Account for Kubernetes' own recovery behavior.
- Publish commands, environment, sample size, failure cases, and actual results.
- Acceptance: another engineer can reproduce the report without private data.
- Progress: `eval/runner` runs the cases against a live operator and probes
  approvals end to end. First dev-split result (rules only, provisional until the
  cases are human-reviewed): [eval/results/dev-2026-10-25.md](../eval/results/dev-2026-10-25.md).
  Not yet run: the holdout split, the LLM arms, and a control arm without the
  operator.

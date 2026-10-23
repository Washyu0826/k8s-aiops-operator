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
      transition. Rollback state is intentionally NOT implemented (see below).
- [x] Start with an explicit image change to a human-approved, verified image
      reference (`ApprovalInfo.Image`, entered via the web review UI, never
      invented by the operator).
- [x] Recheck the Deployment UID, the diagnosed failure on any of its Pods, and the
      container's live image
      immediately before mutating anything, and again on every re-entry into
      `execute()` (crash/restart safe: re-checks before ever re-patching).
- [ ] Persist attempt IDs, cooldowns, and attempt budgets. Not implemented: each
      suggestion gets exactly one execution attempt; a `Failed` remediation
      requires a new human decision, it is not automatically retried. This is a
      deliberate scope cut, not an oversight — see README "Current limits".
- [x] Verify rollout and sustained readiness (`ObservedGeneration`, `UpdatedReplicas`,
      `ReadyReplicas`, and the Deployment's own `ProgressDeadlineExceeded`
      condition) before declaring `Resolved`. A successful PATCH alone never marks
      `Resolved`. On an Update conflict, the reconciler backs off and re-reads
      rather than overwriting a concurrent change.
- [ ] Rollback on failure. Not implemented. A `Failed` suggestion is terminal and
      left for a human; automatic rollback against "the expected revision" needs
      more design (what counts as a safe revision to roll back to when another
      actor may have since changed the Deployment) than this phase's time budget
      allowed. Tracked as follow-up work, not silently skipped.
- Acceptance (met): controller restart/repeated reconciles do not execute twice
  (`TestExecuteResumingFromExecutingDoesNotDoublePatch`); an unowned Pod or a
  cleared failure fails closed/abstains rather than guessing
  (`TestExecuteFailsWhenPodHasNoDeploymentOwner`,
  `TestExecuteAbstainsWhenFailureNoLongerObserved`); a missed rollout deadline or
  an explicit `ProgressDeadlineExceeded` both fail rather than hang
  (`TestVerifyFailsAfterDeadline`, `TestVerifyFailsOnProgressDeadlineExceeded`).
  Acceptance NOT met: "rollback only runs against the expected revision" — there
  is no rollback at all yet.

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

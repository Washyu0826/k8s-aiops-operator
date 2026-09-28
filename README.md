# k8s-aiops-operator

A Kubernetes operator that diagnoses workload failures from collected evidence
and applies **human-approved** fixes with **rollout verification**.

> **Status: work in progress.** Source code will be published with the first
> public release. This page describes the design and tracks progress.

## Why

Kubernetes already restarts failed containers. This project is about the
failures a restart does **not** fix: a wrong image tag, a memory limit that is
too small, a missing ConfigMap. For those, someone has to gather the same
scattered evidence every time — Pod status, events, current and previous
container logs — decide what is wrong, change the owning workload, and then
check that the change actually worked.

This operator automates the evidence gathering and diagnosis, and makes the
fix a controlled, auditable step instead of an ad-hoc `kubectl edit`.

## Design principles

- **Evidence first.** Every diagnosis is backed by collected Kubernetes
  evidence. When an LLM is involved, the evidence it quotes is checked against
  the original text; unverifiable claims are rejected.
- **Rules first, LLM when needed.** Clear-cut failures (image pull errors,
  OOM kills) are classified by deterministic rules. The LLM is only consulted
  when rules cannot decide, and it can only choose from a fixed set of actions.
- **Humans approve, the operator executes.** Model confidence never triggers a
  change. A human reviews the evidence and supplies the exact parameter to apply
  (for example, the image reference).
- **Re-check before acting.** Immediately before a change, the operator
  confirms the failure still exists and the target is still the same object.
- **Verify, don't assume.** A successful API call is not a successful repair.
  The operator follows the workload's own rollout status before declaring
  success, and only rolls back if nobody else has modified the workload since.
- **Least privilege.** Namespace-scoped RBAC; no permission to delete Pods.

## Incident lifecycle

```mermaid
stateDiagram-v2
    [*] --> Proposed: failure detected, evidence collected, diagnosed
    Proposed --> Approved: human approves with parameters
    Proposed --> Rejected: human rejects
    Approved --> Executing: re-check target and failure
    Executing --> Verifying: workload patched
    Verifying --> Resolved: rollout healthy
    Verifying --> Failed: deadline exceeded
    Failed --> RolledBack: planned, only if no concurrent change
    Rejected --> [*]
    Resolved --> [*]
    RolledBack --> [*]
```

Each step is persisted in the custom resource's status, so the operator
resumes from live cluster state after a restart without repeating a change.

## Roadmap

| Area | Status |
|---|---|
| Failure detection and bounded evidence collection (status, events, current/previous logs) | Done |
| Persistent incident state machine, crash-safe and idempotent | Done |
| `fix_image` remediation with Deployment rollout verification | Done (unit-tested); live-cluster demo in progress |
| Workload-level fault identity (owner + template revision) with cooldown | Planned |
| LLM-assisted diagnosis with verified evidence citations (Zhipu GLM, Alibaba Cloud Qwen) | Planned |
| `increase_memory` remediation, conditional rollback, retry budget | Planned |
| Deployment on Alibaba Cloud (ACK, ECS, ACR) | Planned |
| Evaluation on 60 reproducible fault cases: rules vs. rules + LLM vs. LLM only, recovery time net of Kubernetes' own recovery | Planned |

# Staying correct when things fail

The operator changes somebody else's Deployment. It can crash between any two API
calls, read a cache that is behind, lose the response to a write that succeeded, or
share the Deployment with a person, an autoscaler and, for a moment, a second leader.
This page says what must hold in all of those cases, how the operator achieves it, and
how that is tested.

## What must hold

1. Only the approved field changes, only to the approved value or back to the recorded
   one, and only on the revision that was diagnosed.
2. The approved change is made at most once, and rolled back at most once.
3. A value somebody else set is never overwritten.
4. The record matches what happened: no fix is claimed that the operator did not make,
   and none is left out. Where it cannot know, it says so.
5. Without interference from others, every fault still ends the way it would have
   without the fault.

## How

**The change and its record are one write.** The Deployment and the suggestion are two
objects, and Kubernetes has no transaction across them. So the operator adds an
annotation, `ai-operator.io/last-change`, in the same update that changes the
container. It names the suggestion, the step (applied or rolled back) and the
generation this write produces. That generation is known in advance: the update carries
a `resourceVersion`, so it succeeds only on the exact object it was computed from, and
raises its generation by one.

After a restart in the middle of a change there are three cases:

| Deployment | Meaning | Next |
|---|---|---|
| carries this suggestion's mark | the change is there | continue with verification, from the marked time and generation |
| still at the recorded generation | nobody has changed it | make the change |
| moved on, without the mark | somebody else changed it | stop and say so |

**An approval is for one revision.** Before the change, the Deployment's Pod template
must still equal that of the ReplicaSet that failed. If somebody has edited it since,
the approval no longer applies; a new revision that fails gets its own suggestion.

**A cache that is behind is not evidence.** A generation older than the operator's own
write means "look again", not "someone else changed it".

**Old conditions do not count.** `ProgressDeadlineExceeded` stays on a Deployment until
the next rollout makes progress. It is held against a change only if it was set after
that change and by a controller that had seen it.

## How it is tested

`internal/controller/explore_test.go` runs the real reconcilers and the real approval
handler against a simulated cluster, from a broken Deployment to a closed suggestion,
in seven scenarios. It records the API calls of a run without faults and then repeats
the run with a fault at every one of them:

- the process dies before or after the call, or the response is lost;
- the cache of one kind stops for the rest of the round, or for one or three rounds;
- somebody else changes the image, the environment or the replica count, scales to
  zero, runs `kubectl rollout undo` (which also removes the operator's mark), or
  deletes or recreates the Deployment.

Pairs of faults are explored where they can matter: failures at writes, foreign changes
and stale reads at calls that look at the workload. The second one is placed in the run
that already contains the first. `interleave_test.go` runs two operators and a third writer
at once and tries the orders of their API calls with up to two preemptions, because
leader election
[does not guarantee a single leader](https://pkg.go.dev/k8s.io/client-go/tools/leaderelection).
After every run, a checker that does not use the operator's code compares the record
with what was written to the Deployment.

To check the tests themselves, 18 safeguards were removed one at a time. Each removal
makes a test fail: 14 in the exploration, 4 only in direct unit tests.

The approach follows [Sieve (OSDI '22)](https://www.usenix.org/conference/osdi22/presentation/sun),
which perturbs what a controller sees and compares the outcome with an undisturbed run.
Sieve does this for unmodified controllers of any kind. This is a small version for one
controller, fast enough to run on every push.

| Explored | Runs | Before the fixes | Now |
|---|---:|---|---|
| no fault | 7 | 2 scenarios wrong | 0 violations |
| one fault at every call | 12,611 | violations in every scenario | 0 violations |
| two faults | 51,556 | not measured | 0 violations |
| two leaders and a third writer | 69,720 | violations in every scenario | 0 violations |

```sh
go test ./internal/controller    # one fault at a time
EXPLORE=all go test ./internal/controller -run 'TestOperator|TestTwoLeaders' -timeout 30m
```

### On a real cluster

The simulation decides what the Deployment controller and the kubelet do, so its
findings were repeated on Kubernetes 1.36 in kind. `e2e/` runs the real binary, with the
permissions from `rbac.yaml`, behind a small proxy. The proxy can kill the operator
before or after an exact write, delay a request, fail a read or hold back watch events,
without any change to the operator. The 28 cases are:

- a crash before and after every write of a repair and of a rollback;
- somebody else setting an image, scaling, or running `kubectl rollout undo` at the
  worst moment;
- a late approval with an up-to-date cache, with a cache that is behind, and with the
  Deployment controller stopped;
- a former leader whose change arrives after its successor has finished;
- a failed read of the Node, a Deployment scaled to zero, and the shipped manifests with
  the operator's Pod deleted right after the approval.

All 28 pass. The version before the fixes fails 13 of the 27 it was run on; in two of
those it did nothing wrong and only names the outcome differently. CI repeats this on every push.

```sh
kind create cluster
for i in busybox:1.36 busybox:1.37; do docker exec kind-control-plane crictl pull docker.io/library/$i; done
go test -tags e2e ./e2e -parallel 8
```

## What it found

All of these were in code with passing unit tests. All except the one about two leaders
were also reproduced on the real cluster.

- **A correct fix could be rolled back if the reviewer took longer than the progress
  deadline**, ten minutes by default. By then the broken rollout had missed it, and the
  operator could read that old condition as the result of the new change. It needs no
  fault, only a Deployment controller that is slightly slower than the operator: 6 of 40
  late approvals on the real cluster were rolled back, and 0 of 40 after the fix. (The
  deadline was set to 20 seconds for this, with ten repairs running at a time.)
- A crash right after a rollback was recorded as "not rolled back because the
  Deployment changed". The change it had noticed was its own.
- An image that somebody set between approval and execution was overwritten.
- If somebody else had already made the approved change, the operator claimed it, and
  could later roll it back.
- While two leaders overlapped, the change could be applied twice, the second time over
  an edit somebody had made in between.
- A Deployment scaled to zero counted as fixed, with "0/0 replicas ready".
- With a lagging cache, the operator took its own change for somebody else's and gave up.
- One failed read of a Node ruled out a memory change for that incident for good.

## What it does not show

- The simulated API server is compared with a real one
  (`TestSimulationMatchesARealAPIServer`), but the simulated Deployment controller and
  kubelet only follow the Kubernetes source. The real cluster covers 28 chosen cases, not
  every combination, on one node and one Kubernetes version.
- Applying a change twice while two leaders overlap was seen only in the simulation. The
  one order tried on the real cluster was already safe before the fixes.
- If somebody removes the mark while the operator is down, for example with
  `kubectl rollout undo`, the operator cannot tell what it did. It then stops, and the
  record says that the change may have been made.
- The exploration is exhaustive for the listed faults, scenarios and bounds, not for
  everything. Three independent faults, or more preemptions, are not covered.
- The simulated Deployment has one replica and one container. If two containers of a Pod
  are broken, fixing one is rolled back, because the Pod is still not healthy.
- Any later change to the Deployment prevents a rollback, including an autoscaler
  changing the replica count. That is safe, but stricter than necessary.

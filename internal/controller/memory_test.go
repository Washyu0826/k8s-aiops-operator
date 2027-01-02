package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	v1 "ai-operator/api/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func memoryResources(limit, request string) corev1.ResourceRequirements {
	r := corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(limit)}}
	if request != "" {
		r.Requests = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(request)}
	}
	return r
}

func oomPod(name, uid string, finished time.Time) *corev1.Pod {
	pod := deploymentPod(name, uid, "web-abc", "abc", waiting("CrashLoopBackOff"))
	pod.Spec.NodeName = "node-1"
	pod.Spec.Containers = []corev1.Container{{Name: "app", Resources: memoryResources("32Mi", "16Mi")}}
	pod.Status.ContainerStatuses[0].LastTerminationState = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
		Reason: "OOMKilled", ExitCode: 137, FinishedAt: metav1.NewTime(finished),
	}}
	return pod
}

func node(pressure corev1.ConditionStatus) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}
	if pressure != "" {
		n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeMemoryPressure, Status: pressure}}
	}
	return n
}

func TestOOMProposesMemoryIncreaseOnlyWhenPreconditionsHold(t *testing.T) {
	for _, tc := range []struct {
		name       string
		node       *corev1.Node
		noNodes    bool
		noLimit    bool
		wantAction string
		wantWhy    string
	}{
		{name: "all preconditions", node: node(corev1.ConditionFalse), wantAction: "increase_memory"},
		{name: "node under pressure", node: node(corev1.ConditionTrue), wantAction: "investigate", wantWhy: "MemoryPressure=True"},
		{name: "pressure not reported", node: node(""), wantAction: "investigate", wantWhy: "MemoryPressure=Unknown"},
		{name: "node unreadable", wantAction: "investigate", wantWhy: "could not be read"},
		{name: "no node access configured", noNodes: true, wantAction: "investigate", wantWhy: "not configured"},
		{name: "no memory limit", node: node(corev1.ConditionFalse), noLimit: true, wantAction: "investigate", wantWhy: "no memory limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := oomPod("web-abc-1", "pod-1", time.Now())
			if tc.noLimit {
				pod.Spec.Containers[0].Resources = corev1.ResourceRequirements{}
			}
			c := testClient(t, replicaSetFixture("default", "web-abc", "web", "deploy-1"), pod)
			r := &PodReconciler{Client: c}
			if !tc.noNodes {
				var objects []client.Object
				if tc.node != nil {
					objects = append(objects, tc.node)
				}
				r.Nodes = testClient(t, objects...)
			}
			reconcilePod(t, r, pod)
			items := suggestions(t, c)
			if len(items) != 1 {
				t.Fatalf("got %d suggestions", len(items))
			}
			spec := items[0].Spec
			if spec.Action != tc.wantAction {
				t.Fatalf("action=%q, want %q; evidence=%v", spec.Action, tc.wantAction, spec.Evidence)
			}
			if tc.wantAction == "increase_memory" {
				if spec.Memory == nil || spec.Memory.Limit != "32Mi" || spec.Memory.Request != "16Mi" {
					t.Fatalf("baseline not recorded: %+v", spec.Memory)
				}
				return
			}
			if spec.Memory != nil || !strings.Contains(strings.Join(spec.Evidence, " "), tc.wantWhy) {
				t.Fatalf("memory=%+v evidence=%v, want reason %q", spec.Memory, spec.Evidence, tc.wantWhy)
			}
		})
	}
}

func memoryDeployment(limit, request string) *appsv1.Deployment {
	d := deploymentFixture("default", "web", 3, "app:v1")
	d.Spec.Template.Spec.Containers[0].Resources = memoryResources(limit, request)
	return d
}

// diagnosedReplicaSet is the ReplicaSet of the revision approvedMemorySuggestion
// was diagnosed on, with the template deployment has now.
func diagnosedReplicaSet(deployment *appsv1.Deployment) *appsv1.ReplicaSet {
	rs := replicaSetFixture("default", "web-abc", "web", "deploy-1")
	rs.Labels[appsv1.DefaultDeploymentUniqueLabelKey] = "abc"
	rs.Spec.Template = *deployment.Spec.Template.DeepCopy()
	rs.Spec.Template.Labels[appsv1.DefaultDeploymentUniqueLabelKey] = "abc"
	return rs
}

func approvedMemorySuggestion() *v1.FixSuggestion {
	return &v1.FixSuggestion{
		ObjectMeta: metav1.ObjectMeta{Name: "fix-mem-1", Namespace: "default", Labels: map[string]string{ManagedByLabel: ManagedByValue, WorkloadUIDLabel: "deploy-1"}},
		Spec: v1.FixSuggestionSpec{
			Action: "increase_memory", ContainerName: "app", FailureReason: "OOMKilled", FailureFamily: "oom",
			Workload: v1.WorkloadRef{Kind: "Deployment", Name: "web", UID: "deploy-1", Revision: "abc"},
			Memory:   &v1.MemoryResources{Limit: "32Mi", Request: "16Mi"},
		},
		Status: v1.FixSuggestionStatus{
			Phase:    v1.PhaseApproved,
			Approval: &v1.ApprovalInfo{Memory: &v1.MemoryResources{Limit: "48Mi", Request: "24Mi"}, By: "tester"},
		},
	}
}

func reconcileFix(t *testing.T, r *RemediationReconciler, fix *v1.FixSuggestion) *v1.FixSuggestion {
	t.Helper()
	ctx := context.Background()
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fix)}); err != nil {
		t.Fatal(err)
	}
	got := &v1.FixSuggestion{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(fix), got); err != nil {
		t.Fatal(err)
	}
	return got
}

func liveMemory(t *testing.T, c client.Client) v1.MemoryResources {
	t.Helper()
	d := &appsv1.Deployment{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "web"}, d); err != nil {
		t.Fatal(err)
	}
	return memoryOf(d.Spec.Template.Spec.Containers[0])
}

func TestExecuteIncreasesLimitAndScaledRequest(t *testing.T) {
	c := testClient(t, memoryDeployment("32Mi", "16Mi"), diagnosedReplicaSet(memoryDeployment("32Mi", "16Mi")),
		oomPod("web-abc-1", "pod-1", time.Now()), approvedMemorySuggestion())
	got := reconcileFix(t, &RemediationReconciler{Client: c, Live: c}, approvedMemorySuggestion())
	if got.Status.Phase != v1.PhaseVerifying {
		t.Fatalf("phase=%s: %s", got.Status.Phase, got.Status.Message)
	}
	if prev := got.Status.Target.PreviousMemory; prev == nil || prev.Limit != "32Mi" || prev.Request != "16Mi" {
		t.Fatalf("rollback point not recorded: %+v", prev)
	}
	if live := liveMemory(t, c); live.Limit != "48Mi" || live.Request != "24Mi" {
		t.Fatalf("Deployment memory = %+v, want 48Mi/24Mi", live)
	}
}

// Found by the live eval: approval landed while the crash-looping container
// was briefly running between OOM kills, and the change was skipped as
// "no longer observed" and marked Resolved.
func TestRunningBetweenOOMKillsStillCountsAsFailing(t *testing.T) {
	now := time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		killed    time.Duration
		wantPhase string
	}{
		{"killed 20s ago", 20 * time.Second, v1.PhaseVerifying},
		{"running for 11 minutes", 11 * time.Minute, v1.PhaseResolved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := oomPod("web-abc-1", "pod-1", now.Add(-tc.killed))
			pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
			c := testClient(t, memoryDeployment("32Mi", "16Mi"), diagnosedReplicaSet(memoryDeployment("32Mi", "16Mi")),
				pod, approvedMemorySuggestion())
			got := reconcileFix(t, &RemediationReconciler{Client: c, Live: c, Now: func() time.Time { return now }}, approvedMemorySuggestion())
			if got.Status.Phase != tc.wantPhase {
				t.Fatalf("phase=%s (%s), want %s", got.Status.Phase, got.Status.Message, tc.wantPhase)
			}
		})
	}
}

func TestExecuteRefusesMemoryChangeThatNoLongerApplies(t *testing.T) {
	quota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "team", Namespace: "default"},
		Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourceLimitsMemory: resource.MustParse("40Mi")}},
		Status:     corev1.ResourceQuotaStatus{Used: corev1.ResourceList{corev1.ResourceLimitsMemory: resource.MustParse("32Mi")}},
	}
	for name, tc := range map[string]struct {
		deployment *appsv1.Deployment
		extra      []client.Object
		want       string
	}{
		"limit edited since diagnosis": {deployment: memoryDeployment("40Mi", "16Mi"), want: "changed from 32Mi to 40Mi"},
		"quota now too small":          {deployment: memoryDeployment("32Mi", "16Mi"), extra: []client.Object{quota}, want: "ResourceQuota team"},
	} {
		t.Run(name, func(t *testing.T) {
			before := memoryOf(tc.deployment.Spec.Template.Spec.Containers[0])
			objects := append([]client.Object{tc.deployment, replicaSetFixture("default", "web-abc", "web", "deploy-1"),
				oomPod("web-abc-1", "pod-1", time.Now()), approvedMemorySuggestion()}, tc.extra...)
			c := testClient(t, objects...)
			got := reconcileFix(t, &RemediationReconciler{Client: c, Live: c}, approvedMemorySuggestion())
			if got.Status.Phase != v1.PhaseFailed || !strings.Contains(got.Status.Message, tc.want) {
				t.Fatalf("got %s: %s, want Failed mentioning %q", got.Status.Phase, got.Status.Message, tc.want)
			}
			if live := liveMemory(t, c); live != before {
				t.Fatalf("Deployment was mutated: %+v", live)
			}
		})
	}
}

func TestFailureBudgetLocksWorkload(t *testing.T) {
	now := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	failed := func(name, phase string, ago time.Duration) *v1.FixSuggestion {
		completed := metav1.NewTime(now.Add(-ago))
		return &v1.FixSuggestion{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Labels: map[string]string{WorkloadUIDLabel: "deploy-1"}},
			Status:     v1.FixSuggestionStatus{Phase: phase, Applied: true, CompletedAt: &completed},
		}
	}
	for _, tc := range []struct {
		name    string
		history []client.Object
		locked  bool
	}{
		{"two recent failures", []client.Object{failed("a", v1.PhaseFailed, time.Hour), failed("b", v1.PhaseRolledBack, 2*time.Hour)}, true},
		{"one recent, one expired", []client.Object{failed("a", v1.PhaseFailed, time.Hour), failed("b", v1.PhaseRolledBack, 25*time.Hour)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects := append([]client.Object{memoryDeployment("32Mi", "16Mi"), replicaSetFixture("default", "web-abc", "web", "deploy-1"),
				oomPod("web-abc-1", "pod-1", now), approvedMemorySuggestion()}, tc.history...)
			c := testClient(t, objects...)
			got := reconcileFix(t, &RemediationReconciler{Client: c, Live: c, Now: func() time.Time { return now }}, approvedMemorySuggestion())
			if locked := got.Status.Phase == v1.PhaseFailed && strings.Contains(got.Status.Message, "locked"); locked != tc.locked {
				t.Fatalf("locked=%v, want %v (%s: %s)", locked, tc.locked, got.Status.Phase, got.Status.Message)
			}
			if tc.locked && liveMemory(t, c).Limit != "32Mi" {
				t.Fatal("a locked workload was mutated")
			}
		})
	}
}

func verifyingMemorySuggestion(readyAt *time.Time) *v1.FixSuggestion {
	fix := approvedMemorySuggestion()
	fix.Status.Phase = v1.PhaseVerifying
	fix.Status.Applied = true
	fix.Status.Target = &v1.RemediationTarget{
		Kind: "Deployment", Name: "web", Namespace: "default", UID: "deploy-1", Generation: 3,
		Container: "app", PreviousMemory: &v1.MemoryResources{Limit: "32Mi", Request: "16Mi"},
	}
	if readyAt != nil {
		t := metav1.NewTime(*readyAt)
		fix.Status.RolloutReadyAt = &t
	}
	return fix
}

func readyMemoryDeployment() *appsv1.Deployment {
	d := memoryDeployment("48Mi", "24Mi")
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: 3, UpdatedReplicas: 1, ReadyReplicas: 1, Replicas: 1}
	return d
}

func TestMemoryChangeResolvesOnlyAfterObservationWindow(t *testing.T) {
	start := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	healthy := deploymentPod("web-abc-2", "pod-2", "web-abc", "abc", corev1.ContainerState{Running: &corev1.ContainerStateRunning{}})
	c := testClient(t, readyMemoryDeployment(), replicaSetFixture("default", "web-abc", "web", "deploy-1"), healthy, verifyingMemorySuggestion(nil))
	now := start
	r := &RemediationReconciler{Client: c, Live: c, Now: func() time.Time { return now }}

	got := reconcileFix(t, r, verifyingMemorySuggestion(nil))
	if got.Status.Phase != v1.PhaseVerifying || got.Status.RolloutReadyAt == nil {
		t.Fatalf("a ready rollout must start the observation window, got %s", got.Status.Phase)
	}
	now = start.Add(5 * time.Minute)
	if got = reconcileFix(t, r, got); got.Status.Phase != v1.PhaseVerifying {
		t.Fatalf("resolved before the window ended: %s", got.Status.Phase)
	}
	now = start.Add(defaultMemorySoak + time.Second)
	if got = reconcileFix(t, r, got); got.Status.Phase != v1.PhaseResolved {
		t.Fatalf("expected Resolved after a quiet window, got %s: %s", got.Status.Phase, got.Status.Message)
	}
}

func TestOOMDuringObservationRollsBackMemory(t *testing.T) {
	readyAt := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	// Killed again two minutes into the window, then restarted.
	pod := oomPod("web-abc-2", "pod-2", readyAt.Add(2*time.Minute))
	pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	c := testClient(t, readyMemoryDeployment(), replicaSetFixture("default", "web-abc", "web", "deploy-1"), pod, verifyingMemorySuggestion(&readyAt))
	r := &RemediationReconciler{Client: c, Live: c, Now: func() time.Time { return readyAt.Add(3 * time.Minute) }}

	got := reconcileFix(t, r, verifyingMemorySuggestion(&readyAt))
	if got.Status.Phase != v1.PhaseRolledBack || !strings.Contains(got.Status.Message, "OOMKilled again") {
		t.Fatalf("got %s: %s", got.Status.Phase, got.Status.Message)
	}
	if live := liveMemory(t, c); live.Limit != "32Mi" || live.Request != "16Mi" {
		t.Fatalf("memory not restored: %+v", live)
	}
}

func TestOOMBeforeObservationWindowIsIgnored(t *testing.T) {
	readyAt := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	// The kill that triggered the change, on a Pod that has since recovered.
	pod := oomPod("web-abc-1", "pod-1", readyAt.Add(-time.Minute))
	pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	c := testClient(t, readyMemoryDeployment(), replicaSetFixture("default", "web-abc", "web", "deploy-1"), pod, verifyingMemorySuggestion(&readyAt))
	r := &RemediationReconciler{Client: c, Live: c, Now: func() time.Time { return readyAt.Add(time.Minute) }}
	if got := reconcileFix(t, r, verifyingMemorySuggestion(&readyAt)); got.Status.Phase != v1.PhaseVerifying {
		t.Fatalf("an OOM from before the window must not fail verification, got %s: %s", got.Status.Phase, got.Status.Message)
	}
}

// Found on a live cluster: a template without a memory request shows a
// defaulted request on its Pods. Writing that request into the template and
// later rolling back only the limit would leave request > limit.
func TestTemplateWithoutRequestStaysWithoutRequestThroughRollback(t *testing.T) {
	ctx := context.Background()
	deployment := memoryDeployment("32Mi", "")
	fix := approvedMemorySuggestion()
	fix.Spec.Memory = &v1.MemoryResources{Limit: "32Mi", Request: "32Mi"} // as seen on the Pod
	fix.Status.Approval.Memory = &v1.MemoryResources{Limit: "48Mi", Request: "48Mi"}
	c := testClient(t, deployment, diagnosedReplicaSet(deployment), oomPod("web-abc-1", "pod-1", time.Now()), fix)
	r := &RemediationReconciler{Client: c, Live: c}

	got := reconcileFix(t, r, fix)
	if got.Status.Phase != v1.PhaseVerifying {
		t.Fatalf("phase=%s: %s", got.Status.Phase, got.Status.Message)
	}
	if live := liveMemory(t, c); live.Limit != "48Mi" || live.Request != "" {
		t.Fatalf("after apply: %+v, want limit 48Mi and no explicit request", live)
	}

	// Verification fails: the rollback must restore exactly the old template.
	base := got.DeepCopy()
	past := metav1.NewTime(time.Now().Add(-time.Minute))
	got.Status.VerifyDeadline = &past
	if err := c.Status().Patch(ctx, got, client.MergeFrom(base)); err != nil {
		t.Fatal(err)
	}
	if got = reconcileFix(t, r, got); got.Status.Phase != v1.PhaseRolledBack {
		t.Fatalf("phase=%s: %s", got.Status.Phase, got.Status.Message)
	}
	if live := liveMemory(t, c); live.Limit != "32Mi" || live.Request != "" {
		t.Fatalf("after rollback: %+v, want limit 32Mi and no explicit request", live)
	}
}

func TestLimitFromLimitRangeDefaultIsNotPatched(t *testing.T) {
	deployment := deploymentFixture("default", "web", 3, "app:v1") // no resources in the template
	c := testClient(t, deployment, replicaSetFixture("default", "web-abc", "web", "deploy-1"), oomPod("web-abc-1", "pod-1", time.Now()), approvedMemorySuggestion())
	got := reconcileFix(t, &RemediationReconciler{Client: c, Live: c}, approvedMemorySuggestion())
	if got.Status.Phase != v1.PhaseFailed || !strings.Contains(got.Status.Message, "LimitRange default") {
		t.Fatalf("got %s: %s", got.Status.Phase, got.Status.Message)
	}
}

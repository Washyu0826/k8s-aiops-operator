package controller

import (
	"context"
	"testing"
	"time"

	v1 "ai-operator/api/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func deploymentPod(name, uid, rsName, hash string, state corev1.ContainerState) *corev1.Pod {
	pod := podOwnedBy("default", name, uid, rsName, "")
	pod.Labels = map[string]string{appsv1.DefaultDeploymentUniqueLabelKey: hash}
	pod.Status.ContainerStatuses[0].State = state
	return pod
}

func waiting(reason string) corev1.ContainerState {
	return corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}}
}

func reconcilePod(t *testing.T, r *PodReconciler, pod *corev1.Pod) ctrl.Result {
	t.Helper()
	result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(pod)})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func suggestions(t *testing.T, c client.Client) []v1.FixSuggestion {
	t.Helper()
	list := &v1.FixSuggestionList{}
	if err := c.List(context.Background(), list); err != nil {
		t.Fatal(err)
	}
	return list.Items
}

// Regression for the live-cluster finding: the first exit reports Error, the
// backoff afterwards reports CrashLoopBackOff, and both are one incident.
func TestCrashLoopStateTransitionKeepsOneIncident(t *testing.T) {
	ctx := context.Background()
	rs := replicaSetFixture("default", "web-abc", "web", "deploy-1")
	pod := deploymentPod("web-abc-1", "pod-1", "web-abc", "abc",
		corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 1}})
	c := testClient(t, rs, pod)
	r := &PodReconciler{Client: c, Collector: &countingCollector{}}
	reconcilePod(t, r, pod)

	pod.Status.ContainerStatuses[0].State = waiting("CrashLoopBackOff")
	pod.Status.ContainerStatuses[0].RestartCount = 2
	if err := c.Status().Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
	reconcilePod(t, r, pod)

	items := suggestions(t, c)
	if len(items) != 1 {
		t.Fatalf("got %d suggestions, want one crash incident", len(items))
	}
	if items[0].Spec.FailureFamily != "crash" || items[0].Spec.Workload.Kind != "Deployment" || items[0].Spec.Workload.UID != "deploy-1" {
		t.Fatalf("unexpected identity: family=%q workload=%+v", items[0].Spec.FailureFamily, items[0].Spec.Workload)
	}
}

func TestReplicasOfOneRevisionShareAnIncident(t *testing.T) {
	ctx := context.Background()
	rs := replicaSetFixture("default", "web-abc", "web", "deploy-1")
	first := deploymentPod("web-abc-1", "pod-1", "web-abc", "abc", waiting("ErrImagePull"))
	second := deploymentPod("web-abc-2", "pod-2", "web-abc", "abc", waiting("ImagePullBackOff"))
	collector := &countingCollector{}
	c := testClient(t, rs, first, second)
	r := &PodReconciler{Client: c, Collector: collector}

	reconcilePod(t, r, first)
	items := suggestions(t, c)
	if _, err := (&SuggestionReconciler{Client: c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&items[0])}); err != nil {
		t.Fatal(err)
	}
	reconcilePod(t, r, second)
	reconcilePod(t, r, first)

	items = suggestions(t, c)
	if len(items) != 1 || collector.calls != 1 {
		t.Fatalf("suggestions=%d collections=%d, want one of each", len(items), collector.calls)
	}
	status := items[0].Status
	if status.Phase != v1.PhaseProposed || status.Occurrences != 2 || len(status.AffectedPods) != 2 {
		t.Fatalf("phase=%s occurrences=%d affected=%d, want Proposed/2/2", status.Phase, status.Occurrences, len(status.AffectedPods))
	}

	// Observing an unchanged Pod again must not rewrite status.
	version := items[0].ResourceVersion
	reconcilePod(t, r, second)
	if got := suggestions(t, c)[0].ResourceVersion; got != version {
		t.Fatal("an unchanged observation rewrote status")
	}
}

func TestNewTemplateRevisionOpensNewIncident(t *testing.T) {
	oldRS := replicaSetFixture("default", "web-abc", "web", "deploy-1")
	newRS := replicaSetFixture("default", "web-def", "web", "deploy-1")
	newRS.UID = "rs-2"
	oldPod := deploymentPod("web-abc-1", "pod-1", "web-abc", "abc", waiting("ErrImagePull"))
	newPod := deploymentPod("web-def-1", "pod-2", "web-def", "def", waiting("ErrImagePull"))
	c := testClient(t, oldRS, newRS, oldPod, newPod)
	r := &PodReconciler{Client: c, Collector: &countingCollector{}}
	reconcilePod(t, r, oldPod)
	reconcilePod(t, r, newPod)

	if items := suggestions(t, c); len(items) != 2 {
		t.Fatalf("got %d suggestions, want one per template revision", len(items))
	}
}

func TestRecurrenceIsMergedOnlyWithinCooldown(t *testing.T) {
	rs := replicaSetFixture("default", "web-abc", "web", "deploy-1")
	pod := deploymentPod("web-abc-1", "pod-1", "web-abc", "abc", waiting("CrashLoopBackOff"))
	closedAt := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name    string
		elapsed time.Duration
		want    int
	}{
		{"merged inside cooldown", 10 * time.Minute, 1},
		{"new incident after cooldown", 40 * time.Minute, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testClient(t, rs, pod.DeepCopy())
			now := closedAt
			r := &PodReconciler{Client: c, Collector: &countingCollector{}, Now: func() time.Time { return now }}
			reconcilePod(t, r, pod)
			items := suggestions(t, c)
			first := &items[0]
			base := first.DeepCopy()
			completed := metav1.NewTime(closedAt)
			first.Status.Phase = v1.PhaseRejected
			first.Status.CompletedAt = &completed
			if err := c.Status().Patch(context.Background(), first, client.MergeFrom(base)); err != nil {
				t.Fatal(err)
			}

			now = closedAt.Add(tc.elapsed)
			reconcilePod(t, r, pod)
			items = suggestions(t, c)
			if len(items) != tc.want {
				t.Fatalf("got %d suggestions, want %d", len(items), tc.want)
			}
			if tc.want == 2 {
				names := map[string]bool{items[0].Name: true, items[1].Name: true}
				if !names[suggestionName(items[0].Spec.Fingerprint, 2)] {
					t.Fatalf("second incident was not numbered 2: %v", names)
				}
			}
		})
	}
}

func TestFailureAfterApprovedChangeIsLinkedToIt(t *testing.T) {
	ctx := context.Background()
	executedAt := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
	newRS := replicaSetFixture("default", "web-def", "web", "deploy-1")
	newPod := deploymentPod("web-def-1", "pod-2", "web-def", "def", waiting("ErrImagePull"))
	newPod.CreationTimestamp = metav1.NewTime(executedAt.Add(time.Second))
	executed := metav1.NewTime(executedAt)
	original := &v1.FixSuggestion{
		ObjectMeta: metav1.ObjectMeta{Name: "fix-original-1", Namespace: "default", Labels: map[string]string{WorkloadUIDLabel: "deploy-1"}},
		Spec:       v1.FixSuggestionSpec{Workload: v1.WorkloadRef{Kind: "Deployment", Name: "web", UID: "deploy-1", Revision: "abc"}},
		Status:     v1.FixSuggestionStatus{Phase: v1.PhaseVerifying, Applied: true, ExecutedAt: &executed},
	}
	c := testClient(t, newRS, newPod, original)
	r := &PodReconciler{Client: c, Collector: &countingCollector{}, Now: func() time.Time { return executedAt.Add(time.Minute) }}
	reconcilePod(t, r, newPod)

	var followUp *v1.FixSuggestion
	for _, item := range suggestions(t, c) {
		if item.Name != original.Name {
			followUp = item.DeepCopy()
		}
	}
	if followUp == nil || followUp.Spec.CausedBy != original.Name || followUp.Labels[CausedByLabel] != original.Name {
		t.Fatalf("follow-up incident not linked to the approved change: %+v", followUp)
	}
	got := &v1.FixSuggestion{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(original), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1.PhaseVerifying {
		t.Fatal("the detector must not change another suggestion's phase")
	}
}

func TestWorkloadIdentityByControllerKind(t *testing.T) {
	isController := true
	for _, tc := range []struct {
		kind, revisionLabel, wantRevision string
	}{
		{"StatefulSet", appsv1.ControllerRevisionHashLabelKey, "db-7c9"},
		{"DaemonSet", appsv1.ControllerRevisionHashLabelKey, "agent-5f4"},
		{"Job", "", ""},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			pod := failingPod()
			pod.OwnerReferences = []metav1.OwnerReference{{Kind: tc.kind, Name: "owner", UID: "owner-1", Controller: &isController}}
			if tc.revisionLabel != "" {
				pod.Labels = map[string]string{tc.revisionLabel: tc.wantRevision}
			}
			got, err := resolveWorkload(context.Background(), testClient(t), pod)
			if err != nil {
				t.Fatal(err)
			}
			if got.Kind != tc.kind || got.UID != "owner-1" || got.Revision != tc.wantRevision {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

func TestPodWaitsForItsReplicaSetToBeObserved(t *testing.T) {
	pod := deploymentPod("web-abc-1", "pod-1", "web-abc", "abc", waiting("ErrImagePull"))
	c := testClient(t, pod)
	result := reconcilePod(t, &PodReconciler{Client: c, Collector: &countingCollector{}}, pod)
	if result.RequeueAfter <= 0 || len(suggestions(t, c)) != 0 {
		t.Fatalf("requeue=%v suggestions=%d, want a retry and no partial incident", result.RequeueAfter, len(suggestions(t, c)))
	}
}

// A command that does not exist: the kubelet shows RunContainerError, then
// CrashLoopBackOff over a StartError termination, for one and the same fault.
func TestContainerThatCannotStartIsOneIncident(t *testing.T) {
	started := metav1.NewTime(time.Now().Add(-15 * time.Second))
	startError := &corev1.ContainerStateTerminated{ExitCode: 128, Reason: "StartError", FinishedAt: started}
	pod := deploymentPod("web-pod", "pod-1", "web-rs", "rev-1", waiting("RunContainerError"))
	c := testClient(t, deploymentFixture("default", "web", 1, "app:v1"), replicaSetFixture("default", "web-rs", "web", "deploy-1"), pod)
	r := &PodReconciler{Client: c, Collector: &countingCollector{}}
	crash := map[string]string{"family": "crash"}
	before, _ := metric(t, "ai_operator_detection_delay_seconds", crash)

	for _, status := range []corev1.ContainerStatus{
		{State: waiting("RunContainerError")},
		{State: corev1.ContainerState{Terminated: startError}},
		{State: waiting("CrashLoopBackOff"), LastTerminationState: corev1.ContainerState{Terminated: startError}},
	} {
		status.Name = pod.Status.ContainerStatuses[0].Name
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{status}
		if err := c.Status().Update(context.Background(), pod); err != nil {
			t.Fatal(err)
		}
		reconcilePod(t, r, pod)
	}
	got := suggestions(t, c)
	if len(got) != 1 || got[0].Spec.FailureReason != "RunContainerError" || got[0].Spec.FailureFamily != "config" {
		t.Fatalf("expected one config incident, got %+v", got)
	}
	if after, _ := metric(t, "ai_operator_detection_delay_seconds", crash); after != before {
		t.Error("the kubelet's backoff was recorded as a slow detection")
	}
	fix := &got[0]
	fix.Status.Phase = v1.PhaseProposed
	if !wantsDiagnosis(fix) {
		t.Error("the model must be asked why the container cannot start")
	}
}

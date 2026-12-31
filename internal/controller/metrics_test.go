package controller

import (
	"context"
	"testing"
	"time"

	"ai-operator/ai"
	v1 "ai-operator/api/v1"
	"ai-operator/internal/metrics"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// metric returns a counter's value, or a histogram's count and sum.
func metric(t *testing.T, name string, labels map[string]string) (value, sum float64) {
	t.Helper()
	families, err := ctrlmetrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
	series:
		for _, m := range family.Metric {
			for _, label := range m.Label {
				if want, ok := labels[label.GetName()]; ok && want != label.GetValue() {
					continue series
				}
			}
			if m.Histogram != nil {
				return float64(m.Histogram.GetSampleCount()), m.Histogram.GetSampleSum()
			}
			return m.Counter.GetValue(), 0
		}
	}
	t.Fatalf("no series %s%v", name, labels)
	return 0, 0
}

func TestIncidentIsCountedOnceWithItsDetectionDelay(t *testing.T) {
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)
	pod := podOwnedBy("default", "web-pod", "pod-1", "web-rs", "CrashLoopBackOff")
	pod.Status.ContainerStatuses[0].LastTerminationState.Terminated = &corev1.ContainerStateTerminated{
		ExitCode: 1, Reason: "Error", FinishedAt: metav1.NewTime(now.Add(-4 * time.Second)),
	}
	c := testClient(t, deploymentFixture("default", "web", 1, "app:v1"), replicaSetFixture("default", "web-rs", "web", "deploy-1"), pod)
	clock := now
	r := &PodReconciler{Client: c, Collector: &countingCollector{}, Now: func() time.Time { return clock }}
	incident := map[string]string{"family": "crash", "action": "investigate"}
	crash := map[string]string{"family": "crash"}
	incidents, _ := metric(t, "ai_operator_incidents_total", incident)
	delays, seconds := metric(t, "ai_operator_detection_delay_seconds", crash)
	reconcile := func() {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(pod)}); err != nil {
			t.Fatal(err)
		}
	}

	reconcile()
	reconcile()
	if got, _ := metric(t, "ai_operator_incidents_total", incident); got-incidents != 1 {
		t.Errorf("two observations of one failure counted as %v incidents", got-incidents)
	}
	if n, sum := metric(t, "ai_operator_detection_delay_seconds", crash); n-delays != 1 || sum-seconds != 4 {
		t.Errorf("expected one 4s delay, got %v totalling %vs", n-delays, sum-seconds)
	}

	// The failure outlives a closed suggestion: a new incident, but the time
	// since the last exit is the kubelet's backoff, not the operator's delay.
	list := &v1.FixSuggestionList{}
	if err := c.List(ctx, list); err != nil {
		t.Fatal(err)
	}
	closed := metav1.NewTime(now)
	list.Items[0].Status.Phase, list.Items[0].Status.CompletedAt = v1.PhaseRejected, &closed
	if err := c.Status().Update(ctx, &list.Items[0]); err != nil {
		t.Fatal(err)
	}
	clock = now.Add(incidentCooldown + time.Minute)
	reconcile()
	if got, _ := metric(t, "ai_operator_incidents_total", incident); got-incidents != 2 {
		t.Errorf("expected a second incident after the cooldown, got %v", got-incidents)
	}
	if n, _ := metric(t, "ai_operator_detection_delay_seconds", crash); n-delays != 1 {
		t.Errorf("a reopened failure was recorded as a slow detection")
	}
}

func TestRollbackIsCountedWithItsDuration(t *testing.T) {
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)
	deployment := deploymentFixture("default", "web", 1, "registry.example/new:v2")
	deployment.Generation = 2
	deployment.Status.ObservedGeneration = 2
	deployment.Status.Conditions = []appsv1.DeploymentCondition{{
		Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded", LastUpdateTime: metav1.NewTime(now),
	}}
	approved, executed := metav1.NewTime(now.Add(-90*time.Second)), metav1.NewTime(now.Add(-80*time.Second))
	fix := &v1.FixSuggestion{
		ObjectMeta: metav1.ObjectMeta{Name: "fix", Namespace: "default"},
		Spec:       v1.FixSuggestionSpec{Action: "fix_image"},
		Status: v1.FixSuggestionStatus{
			Phase: v1.PhaseVerifying, Applied: true, ExecutedAt: &executed,
			Approval: &v1.ApprovalInfo{Image: "registry.example/new:v2", At: &approved},
			Target: &v1.RemediationTarget{Name: "web", Namespace: "default", Generation: 2,
				Container: deployment.Spec.Template.Spec.Containers[0].Name, PreviousImage: "registry.example/old:v1"},
		},
	}
	labels := map[string]string{"action": "fix_image", "outcome": "rolled_back"}
	before, _ := metric(t, "ai_operator_remediations_total", labels)
	seen, total := metric(t, "ai_operator_remediation_duration_seconds", labels)
	r := &RemediationReconciler{Client: testClient(t, deployment, fix), Now: func() time.Time { return now }}
	for range 2 {
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fix)}); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := metric(t, "ai_operator_remediations_total", labels); got-before != 1 {
		t.Errorf("expected one rollback, counted %v", got-before)
	}
	if n, sum := metric(t, "ai_operator_remediation_duration_seconds", labels); n-seen != 1 || sum-total != 90 {
		t.Errorf("expected 90s since the approval, got %v observations totalling %vs", n-seen, sum-total)
	}
}

func TestPaidModelCallIsCountedWhenItsResultCannotBeSaved(t *testing.T) {
	c := testClient(t, crashedPod(), crashSuggestion())
	h := newDiagnosisHarness(c, &scriptedModel{answers: []ai.Diagnosis{answered()}})
	h.Client = failingStatusClient{c}
	metrics.InitModel(h.Provider, h.ModelName)
	labels := map[string]string{"provider": h.Provider, "model": h.ModelName, "direction": "input"}
	before, _ := metric(t, "ai_operator_diagnosis_tokens_total", labels)
	if _, err := h.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(crashSuggestion())}); err == nil {
		t.Fatal("the failed status write must be retried")
	}
	if after, _ := metric(t, "ai_operator_diagnosis_tokens_total", labels); after-before != 300 {
		t.Errorf("300 input tokens were spent, %v were counted", after-before)
	}
}

// staleListClient answers lists from a cache that has not seen any suggestion.
type staleListClient struct{ client.Client }

func (staleListClient) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return nil
}

func TestIncidentThatAlreadyExistsIsNotCountedAgain(t *testing.T) {
	pod := podOwnedBy("default", "web-pod", "pod-1", "web-rs", "ErrImagePull")
	c := testClient(t, deploymentFixture("default", "web", 1, "app:v1"), replicaSetFixture("default", "web-rs", "web", "deploy-1"), pod)
	labels := map[string]string{"family": "image-pull", "action": "fix_image"}
	before, _ := metric(t, "ai_operator_incidents_total", labels)
	r := &PodReconciler{Client: staleListClient{c}, Collector: &countingCollector{}}
	reconcilePod(t, r, pod)
	reconcilePod(t, r, pod)
	if got, _ := metric(t, "ai_operator_incidents_total", labels); got-before != 1 {
		t.Errorf("a create that lost the race was counted: %v incidents", got-before)
	}
}

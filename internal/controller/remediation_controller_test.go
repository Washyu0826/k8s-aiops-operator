package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	v1 "ai-operator/api/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func int32Ptr(i int32) *int32 { return &i }

func metaUID(s string) types.UID { return types.UID(s) }

func deploymentFixture(namespace, name string, generation int64, image string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: "deploy-1", Generation: generation},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(1),
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: image}}},
			},
		},
	}
}

func replicaSetFixture(namespace, name, deploymentName, deploymentUID string) *appsv1.ReplicaSet {
	isController := true
	return &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: namespace, UID: "rs-1",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "Deployment", Name: deploymentName, UID: metaUID(deploymentUID), Controller: &isController,
			}},
		},
	}
}

func podOwnedBy(namespace, name, podUID, rsName string, reason string) *corev1.Pod {
	isController := true
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: namespace, UID: metaUID(podUID),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "ReplicaSet", Name: rsName, UID: "rs-1", Controller: &isController,
			}},
		},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name: "app", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}},
		}}},
	}
}

func approvedSuggestion(podUID string) *v1.FixSuggestion {
	return &v1.FixSuggestion{
		ObjectMeta: metav1.ObjectMeta{Name: "fix-1", Namespace: "default", Labels: map[string]string{ManagedByLabel: ManagedByValue}},
		Spec: v1.FixSuggestionSpec{
			Problem: "bad image", Action: "fix_image", Reason: "Kubernetes reported ImagePullBackOff or ErrImagePull.",
			PodName: "web-pod", PodNamespace: "default", PodUID: podUID, ContainerName: "app", FailureReason: "ImagePullFailure",
			FailureFamily: "image-pull", Workload: v1.WorkloadRef{Kind: "Deployment", Name: "web", UID: "deploy-1"},
		},
		Status: v1.FixSuggestionStatus{
			Phase:    v1.PhaseApproved,
			Approval: &v1.ApprovalInfo{Image: "registry.example/good:v1", By: "tester"},
		},
	}
}

func TestExecuteAppliesApprovedImageAndMovesToVerifying(t *testing.T) {
	ctx := context.Background()
	deployment := deploymentFixture("default", "web", 3, "registry.invalid/bad:missing")
	rs := replicaSetFixture("default", "web-rs", "web", "deploy-1")
	pod := podOwnedBy("default", "web-pod", "pod-1", "web-rs", "ErrImagePull")
	fix := approvedSuggestion("pod-1")
	c := testClient(t, deployment, rs, pod, fix)
	r := &RemediationReconciler{Client: c}

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fix)}); err != nil {
		t.Fatal(err)
	}

	got := &v1.FixSuggestion{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(fix), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1.PhaseVerifying || !got.Status.Applied || got.Status.Target == nil {
		t.Fatalf("unexpected status: %+v", got.Status)
	}
	if got.Status.Target.Name != "web" || got.Status.Target.Generation != 3 {
		t.Fatalf("unexpected target: %+v", got.Status.Target)
	}
	if got.Status.VerifyDeadline == nil {
		t.Fatal("expected a verification deadline to be recorded")
	}

	updatedDeployment := &appsv1.Deployment{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(deployment), updatedDeployment); err != nil {
		t.Fatal(err)
	}
	if updatedDeployment.Spec.Template.Spec.Containers[0].Image != "registry.example/good:v1" {
		t.Fatalf("image was not updated: %+v", updatedDeployment.Spec.Template.Spec.Containers)
	}
}

func TestExecuteResumingFromExecutingDoesNotDoublePatch(t *testing.T) {
	ctx := context.Background()
	// Simulate a crash that happened AFTER the Deployment image was already
	// patched but BEFORE the FixSuggestion status moved to Verifying.
	deployment := deploymentFixture("default", "web", 3, "registry.example/good:v1")
	rs := replicaSetFixture("default", "web-rs", "web", "deploy-1")
	pod := podOwnedBy("default", "web-pod", "pod-1", "web-rs", "ErrImagePull")
	fix := approvedSuggestion("pod-1")
	fix.Status.Phase = v1.PhaseExecuting
	fix.Status.Target = &v1.RemediationTarget{Kind: "Deployment", Name: "web", Namespace: "default", UID: "deploy-1", Container: "app", PreviousImage: "registry.invalid/bad:missing"}
	c := testClient(t, deployment, rs, pod, fix)
	r := &RemediationReconciler{Client: c}

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fix)}); err != nil {
		t.Fatal(err)
	}

	got := &v1.FixSuggestion{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(fix), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1.PhaseVerifying {
		t.Fatalf("expected resumed execution to reach Verifying, got %s: %s", got.Status.Phase, got.Status.Message)
	}
	if got.Status.Target.PreviousImage != "registry.invalid/bad:missing" {
		t.Fatalf("resume overwrote the rollback point: %q", got.Status.Target.PreviousImage)
	}
}

func TestExecuteAbstainsWhenFailureNoLongerObserved(t *testing.T) {
	ctx := context.Background()
	deployment := deploymentFixture("default", "web", 1, "registry.invalid/bad:missing")
	rs := replicaSetFixture("default", "web-rs", "web", "deploy-1")
	pod := podOwnedBy("default", "web-pod", "pod-1", "web-rs", "ErrImagePull")
	pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	fix := approvedSuggestion("pod-1")
	c := testClient(t, deployment, rs, pod, fix)
	r := &RemediationReconciler{Client: c}

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fix)}); err != nil {
		t.Fatal(err)
	}
	got := &v1.FixSuggestion{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(fix), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1.PhaseResolved {
		t.Fatalf("expected abstention to resolve without acting, got %s: %s", got.Status.Phase, got.Status.Message)
	}
}

func TestExecuteFailsWhenPodHasNoDeploymentOwner(t *testing.T) {
	ctx := context.Background()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web-pod", Namespace: "default", UID: "pod-1"},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name: "app", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ErrImagePull"}},
		}}},
	}
	fix := approvedSuggestion("pod-1")
	fix.Spec.Workload = v1.WorkloadRef{Kind: "Pod", Name: "web-pod", UID: "pod-1"}
	c := testClient(t, pod, fix)
	r := &RemediationReconciler{Client: c}

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fix)}); err != nil {
		t.Fatal(err)
	}
	got := &v1.FixSuggestion{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(fix), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1.PhaseFailed {
		t.Fatalf("expected an unowned Pod to fail closed, got %s", got.Status.Phase)
	}
}

func TestExecuteProceedsWhenDiagnosedPodWasReplaced(t *testing.T) {
	ctx := context.Background()
	deployment := deploymentFixture("default", "web", 1, "registry.invalid/bad:missing")
	rs := replicaSetFixture("default", "web-rs", "web", "deploy-1")
	pod := podOwnedBy("default", "web-pod-new", "pod-2", "web-rs", "ImagePullBackOff") // replica that replaced pod-1
	fix := approvedSuggestion("pod-1")
	c := testClient(t, deployment, rs, pod, fix)
	r := &RemediationReconciler{Client: c}

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fix)}); err != nil {
		t.Fatal(err)
	}
	got := &v1.FixSuggestion{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(fix), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1.PhaseVerifying {
		t.Fatalf("expected the workload-level fault to be remediated, got %s: %s", got.Status.Phase, got.Status.Message)
	}
}

func TestExecuteIsObsoleteWhenDeploymentIsGoneOrReplaced(t *testing.T) {
	for name, objects := range map[string][]client.Object{
		"gone": {},
		"replaced": {func() client.Object {
			d := deploymentFixture("default", "web", 1, "registry.invalid/bad:missing")
			d.UID = "deploy-2"
			return d
		}()},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			fix := approvedSuggestion("pod-1")
			c := testClient(t, append(objects, fix)...)
			if _, err := (&RemediationReconciler{Client: c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fix)}); err != nil {
				t.Fatal(err)
			}
			got := &v1.FixSuggestion{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(fix), got); err != nil {
				t.Fatal(err)
			}
			if got.Status.Phase != v1.PhaseObsolete || got.Status.Applied || got.Status.CompletedAt == nil {
				t.Fatalf("expected Obsolete without action, got %s applied=%v: %s", got.Status.Phase, got.Status.Applied, got.Status.Message)
			}
		})
	}
}

func TestExecuteFailsWithoutFailureCode(t *testing.T) {
	ctx := context.Background()
	deployment := deploymentFixture("default", "web", 1, "registry.invalid/bad:missing")
	rs := replicaSetFixture("default", "web-rs", "web", "deploy-1")
	pod := podOwnedBy("default", "web-pod", "pod-1", "web-rs", "ErrImagePull")
	fix := approvedSuggestion("pod-1")
	fix.Spec.FailureReason = ""
	c := testClient(t, deployment, rs, pod, fix)
	r := &RemediationReconciler{Client: c}

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fix)}); err != nil {
		t.Fatal(err)
	}
	got := &v1.FixSuggestion{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(fix), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1.PhaseFailed {
		t.Fatalf("expected a missing failure code to fail closed, got %s", got.Status.Phase)
	}
	unchanged := &appsv1.Deployment{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(deployment), unchanged); err != nil {
		t.Fatal(err)
	}
	if unchanged.Spec.Template.Spec.Containers[0].Image != "registry.invalid/bad:missing" {
		t.Fatal("Deployment was mutated without a verifiable failure code")
	}
}

func verifyingSuggestion(generation int64, deadline time.Time) *v1.FixSuggestion {
	dl := metav1.NewTime(deadline)
	return &v1.FixSuggestion{
		ObjectMeta: metav1.ObjectMeta{Name: "fix-1", Namespace: "default", Labels: map[string]string{ManagedByLabel: ManagedByValue}},
		Spec:       v1.FixSuggestionSpec{Action: "fix_image"},
		Status: v1.FixSuggestionStatus{
			Phase:          v1.PhaseVerifying,
			VerifyDeadline: &dl,
			Target: &v1.RemediationTarget{
				Kind: "Deployment", Name: "web", Namespace: "default", Generation: generation,
				Container: "app", PreviousImage: "registry.invalid/bad:missing",
			},
		},
	}
}

func TestVerifyResolvesWhenRolloutReady(t *testing.T) {
	ctx := context.Background()
	deployment := deploymentFixture("default", "web", 5, "registry.example/good:v1")
	deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: 5, UpdatedReplicas: 1, ReadyReplicas: 1, Replicas: 1}
	fix := verifyingSuggestion(5, time.Now().Add(time.Minute))
	c := testClient(t, deployment, fix)
	r := &RemediationReconciler{Client: c}

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fix)}); err != nil {
		t.Fatal(err)
	}
	got := &v1.FixSuggestion{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(fix), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1.PhaseResolved {
		t.Fatalf("expected a ready rollout to resolve, got %s: %s", got.Status.Phase, got.Status.Message)
	}
}

func TestVerifyRequeuesBeforeDeadlineWhenNotReady(t *testing.T) {
	ctx := context.Background()
	deployment := deploymentFixture("default", "web", 5, "registry.example/good:v1")
	deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: 5, UpdatedReplicas: 1, ReadyReplicas: 0, Replicas: 1}
	fix := verifyingSuggestion(5, time.Now().Add(time.Minute))
	c := testClient(t, deployment, fix)
	r := &RemediationReconciler{Client: c}

	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fix)})
	if err != nil {
		t.Fatal(err)
	}
	if result.RequeueAfter <= 0 {
		t.Fatal("expected a requeue while still waiting on readiness")
	}
	got := &v1.FixSuggestion{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(fix), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1.PhaseVerifying {
		t.Fatalf("expected phase to remain Verifying, got %s", got.Status.Phase)
	}
}

// Each verification failure rolls the image back when nobody else changed the
// Deployment after our patch (its generation is still the recorded one).
func TestVerificationFailureRollsBackUnchangedDeployment(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   appsv1.DeploymentStatus
		deadline time.Duration
		followUp bool
		want     string
	}{
		{name: "follow-up failure", status: appsv1.DeploymentStatus{ObservedGeneration: 5, Replicas: 1}, deadline: time.Minute, followUp: true, want: "fix-follow-up-1"},
		{name: "missed deadline", status: appsv1.DeploymentStatus{ObservedGeneration: 5, UpdatedReplicas: 1, Replicas: 1}, deadline: -time.Minute, want: "verification deadline"},
		{name: "progress deadline", status: appsv1.DeploymentStatus{ObservedGeneration: 5, Replicas: 1, Conditions: []appsv1.DeploymentCondition{{
			Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded",
		}}}, deadline: time.Hour, want: "progress deadline"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			deployment := deploymentFixture("default", "web", 5, "registry.example/wrong:v2")
			deployment.Status = tc.status
			fix := verifyingSuggestion(5, time.Now().Add(tc.deadline))
			objects := []client.Object{deployment, fix}
			if tc.followUp {
				objects = append(objects, &v1.FixSuggestion{ObjectMeta: metav1.ObjectMeta{
					Name: "fix-follow-up-1", Namespace: "default", Labels: map[string]string{CausedByLabel: "fix-1"},
				}})
			}
			c := testClient(t, objects...)
			if _, err := (&RemediationReconciler{Client: c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fix)}); err != nil {
				t.Fatal(err)
			}
			got := &v1.FixSuggestion{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(fix), got); err != nil {
				t.Fatal(err)
			}
			if got.Status.Phase != v1.PhaseRolledBack || !strings.Contains(got.Status.Message, tc.want) || got.Status.CompletedAt == nil {
				t.Fatalf("expected RolledBack mentioning %q, got %s: %s", tc.want, got.Status.Phase, got.Status.Message)
			}
			restored := &appsv1.Deployment{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(deployment), restored); err != nil {
				t.Fatal(err)
			}
			if image := restored.Spec.Template.Spec.Containers[0].Image; image != "registry.invalid/bad:missing" {
				t.Fatalf("image was not restored: %s", image)
			}
		})
	}
}

func TestVerificationFailureDoesNotRollBackAfterAnotherChange(t *testing.T) {
	ctx := context.Background()
	// Someone edited the Deployment after our patch at generation 5.
	deployment := deploymentFixture("default", "web", 6, "registry.example/someone-else:v3")
	deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: 6, UpdatedReplicas: 1, Replicas: 1}
	fix := verifyingSuggestion(5, time.Now().Add(-time.Minute))
	c := testClient(t, deployment, fix)
	if _, err := (&RemediationReconciler{Client: c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fix)}); err != nil {
		t.Fatal(err)
	}
	got := &v1.FixSuggestion{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(fix), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1.PhaseFailed || !strings.Contains(got.Status.Message, "not rolled back") {
		t.Fatalf("expected Failed without rollback, got %s: %s", got.Status.Phase, got.Status.Message)
	}
	unchanged := &appsv1.Deployment{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(deployment), unchanged); err != nil {
		t.Fatal(err)
	}
	if image := unchanged.Spec.Template.Spec.Containers[0].Image; image != "registry.example/someone-else:v3" {
		t.Fatalf("another actor's change was overwritten: %s", image)
	}
}

func TestReconcileIgnoresTerminalAndUnapprovedPhases(t *testing.T) {
	ctx := context.Background()
	for _, phase := range []string{"", v1.PhaseProposed, v1.PhaseRejected, v1.PhaseResolved, v1.PhaseFailed, v1.PhaseObsolete, v1.PhaseRolledBack} {
		fix := &v1.FixSuggestion{
			ObjectMeta: metav1.ObjectMeta{Name: "fix-1", Namespace: "default"},
			Status:     v1.FixSuggestionStatus{Phase: phase},
		}
		c := testClient(t, fix)
		r := &RemediationReconciler{Client: c}
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fix)}); err != nil {
			t.Fatalf("phase %q: %v", phase, err)
		}
		got := &v1.FixSuggestion{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(fix), got); err != nil {
			t.Fatal(err)
		}
		if got.Status.Phase != phase {
			t.Fatalf("phase %q was mutated to %q", phase, got.Status.Phase)
		}
	}
}

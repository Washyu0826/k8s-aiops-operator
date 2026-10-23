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
		t.Fatalf("expected resumed execution to reach Verifying, got %s", got.Status.Phase)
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
		"gone":     {},
		"replaced": {func() client.Object { d := deploymentFixture("default", "web", 1, "registry.invalid/bad:missing"); d.UID = "deploy-2"; return d }()},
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
			Target:         &v1.RemediationTarget{Kind: "Deployment", Name: "web", Namespace: "default", Generation: generation},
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

func TestVerifyFailsWhenChangeCausedNewFailure(t *testing.T) {
	ctx := context.Background()
	deployment := deploymentFixture("default", "web", 5, "registry.example/wrong:v2")
	deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: 5, UpdatedReplicas: 0, ReadyReplicas: 0, Replicas: 1}
	fix := verifyingSuggestion(5, time.Now().Add(time.Minute))
	followUp := &v1.FixSuggestion{ObjectMeta: metav1.ObjectMeta{
		Name: "fix-follow-up-1", Namespace: "default", Labels: map[string]string{CausedByLabel: "fix-1"},
	}}
	c := testClient(t, deployment, fix, followUp)

	if _, err := (&RemediationReconciler{Client: c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fix)}); err != nil {
		t.Fatal(err)
	}
	got := &v1.FixSuggestion{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(fix), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1.PhaseFailed || !strings.Contains(got.Status.Message, "fix-follow-up-1") {
		t.Fatalf("expected Failed naming the follow-up incident, got %s: %s", got.Status.Phase, got.Status.Message)
	}
}

func TestVerifyFailsAfterDeadline(t *testing.T) {
	ctx := context.Background()
	deployment := deploymentFixture("default", "web", 5, "registry.example/good:v1")
	deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: 5, UpdatedReplicas: 1, ReadyReplicas: 0, Replicas: 1}
	fix := verifyingSuggestion(5, time.Now().Add(-time.Minute))
	c := testClient(t, deployment, fix)
	r := &RemediationReconciler{Client: c}

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fix)}); err != nil {
		t.Fatal(err)
	}
	got := &v1.FixSuggestion{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(fix), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1.PhaseFailed {
		t.Fatalf("expected a missed deadline to fail, got %s", got.Status.Phase)
	}
}

func TestVerifyFailsOnProgressDeadlineExceeded(t *testing.T) {
	ctx := context.Background()
	deployment := deploymentFixture("default", "web", 5, "registry.example/good:v1")
	deployment.Status = appsv1.DeploymentStatus{
		ObservedGeneration: 5, UpdatedReplicas: 0, ReadyReplicas: 0, Replicas: 1,
		Conditions: []appsv1.DeploymentCondition{{
			Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded",
		}},
	}
	fix := verifyingSuggestion(5, time.Now().Add(time.Hour))
	c := testClient(t, deployment, fix)
	r := &RemediationReconciler{Client: c}

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fix)}); err != nil {
		t.Fatal(err)
	}
	got := &v1.FixSuggestion{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(fix), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != v1.PhaseFailed {
		t.Fatalf("expected exceeded progress deadline to fail immediately, got %s", got.Status.Phase)
	}
}

func TestReconcileIgnoresTerminalAndUnapprovedPhases(t *testing.T) {
	ctx := context.Background()
	for _, phase := range []string{"", v1.PhaseProposed, v1.PhaseRejected, v1.PhaseResolved, v1.PhaseFailed, v1.PhaseObsolete} {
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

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
			Replicas: int32Ptr(1), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "web"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: image}}},
			},
		},
	}
}

func replicaSetFixture(namespace, name, deploymentName, deploymentUID string) *appsv1.ReplicaSet {
	isController := true
	return &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: namespace, UID: "rs-1", Labels: map[string]string{"app": "web"},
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
			Name: name, Namespace: namespace, UID: metaUID(podUID), Labels: map[string]string{"app": "web"},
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
	r := &RemediationReconciler{Client: c, Live: c}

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
	deployment := deploymentFixture("default", "web", 2, "registry.example/good:v1")
	rs := replicaSetFixture("default", "web-rs", "web", "deploy-1")
	pod := podOwnedBy("default", "web-pod", "pod-1", "web-rs", "ErrImagePull")
	fix := approvedSuggestion("pod-1")
	fix.UID = "fix-uid"
	patched := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	if err := (change{Suggestion: fix.Name, UID: fix.UID, Step: stepApplied, At: metav1.NewTime(patched)}).mark(deployment); err != nil {
		t.Fatal(err)
	}
	deployment.Generation = 4 // and somebody scaled it afterwards
	fix.Status.Phase = v1.PhaseExecuting
	fix.Status.Target = &v1.RemediationTarget{Kind: "Deployment", Name: "web", Namespace: "default", UID: "deploy-1", Generation: 2, Container: "app", PreviousImage: "registry.invalid/bad:missing"}
	c := testClient(t, deployment, rs, pod, fix)
	r := &RemediationReconciler{Client: c, Live: c}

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
	// Neither may be taken from the moment of the restart: Pods created since the
	// patch are its result, and the later scaling must still prevent a rollback.
	if !got.Status.ExecutedAt.Time.Equal(patched) || got.Status.Target.Generation != 3 {
		t.Fatalf("got a change at %s, generation %d; want the marked one", got.Status.ExecutedAt, got.Status.Target.Generation)
	}
}

// Resuming without a mark: one newer generation can only be somebody else's
// change, two may also be ours and its removal. The record must not claim more.
func TestResumeSaysWhatItCanKnowAboutAChangeWithoutAMark(t *testing.T) {
	for _, tc := range []struct {
		name       string
		generation int64
		message    string
		target     bool
	}{
		{"one change since", 4, "nothing was changed", false},
		{"two changes since", 5, "may have been applied", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deployment := deploymentFixture("default", "web", tc.generation, "registry.invalid/bad:missing")
			fix := approvedSuggestion("pod-1")
			fix.Status.Phase = v1.PhaseExecuting
			fix.Status.Target = &v1.RemediationTarget{Kind: "Deployment", Name: "web", Namespace: "default", UID: "deploy-1",
				Generation: 3, Container: "app", PreviousImage: "registry.invalid/bad:missing"}
			c := testClient(t, deployment, fix)
			got := reconcileFix(t, &RemediationReconciler{Client: c, Live: c}, fix)
			if got.Status.Phase != v1.PhaseFailed || !strings.Contains(got.Status.Message, tc.message) || (got.Status.Target != nil) != tc.target {
				t.Fatalf("got %s: %s (target %v)", got.Status.Phase, got.Status.Message, got.Status.Target)
			}
			live := &appsv1.Deployment{}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(deployment), live); err != nil {
				t.Fatal(err)
			}
			if live.Spec.Template.Spec.Containers[0].Image != "registry.invalid/bad:missing" {
				t.Fatal("the change was applied on top of somebody else's")
			}
		})
	}
}

func TestExecuteRefusesTheValueThatIsAlreadyFailing(t *testing.T) {
	deployment := deploymentFixture("default", "web", 3, "registry.invalid/bad:missing")
	fix := approvedSuggestion("pod-1")
	fix.Status.Approval.Image = "registry.invalid/bad:missing"
	c := testClient(t, deployment, replicaSetFixture("default", "web-rs", "web", "deploy-1"),
		podOwnedBy("default", "web-pod", "pod-1", "web-rs", "ErrImagePull"), fix)
	got := reconcileFix(t, &RemediationReconciler{Client: c, Live: c}, fix)
	if got.Status.Phase != v1.PhaseFailed || got.Status.Applied || !strings.Contains(got.Status.Message, "already failing") {
		t.Fatalf("got %s: %s", got.Status.Phase, got.Status.Message)
	}
}

func TestOnlyTheSuggestionsOwnMarkCounts(t *testing.T) {
	fix := approvedSuggestion("pod-1")
	fix.UID = "uid-1"
	for _, tc := range []struct {
		name string
		mark string
		want bool
	}{
		{"its own", `{"suggestion":"fix-1","uid":"uid-1","step":"applied","generation":4}`, true},
		{"another suggestion", `{"suggestion":"fix-2","uid":"uid-2","step":"applied","generation":4}`, false},
		{"an earlier object with the same name", `{"suggestion":"fix-1","uid":"uid-0","step":"applied","generation":4}`, false},
		{"not a mark", "applied by hand", false},
		{"none", "", false},
	} {
		deployment := deploymentFixture("default", "web", 4, "registry.example/good:v1")
		deployment.Annotations = map[string]string{ChangeAnnotation: tc.mark}
		if got := changeBy(fix, deployment); (got != nil) != tc.want {
			t.Errorf("%s: got %+v", tc.name, got)
		}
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
	r := &RemediationReconciler{Client: c, Live: c}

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
	r := &RemediationReconciler{Client: c, Live: c}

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
	r := &RemediationReconciler{Client: c, Live: c}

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
			if _, err := (&RemediationReconciler{Client: c, Live: c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fix)}); err != nil {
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
	r := &RemediationReconciler{Client: c, Live: c}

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
			Applied:        true,
			Approval:       &v1.ApprovalInfo{Image: "registry.example/good:v1", By: "tester"},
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
	r := &RemediationReconciler{Client: c, Live: c}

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
	r := &RemediationReconciler{Client: c, Live: c}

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
			deployment := deploymentFixture("default", "web", 5, "registry.example/good:v1")
			deployment.Status = tc.status
			fix := verifyingSuggestion(5, time.Now().Add(tc.deadline))
			objects := []client.Object{deployment, fix}
			if tc.followUp {
				objects = append(objects, &v1.FixSuggestion{ObjectMeta: metav1.ObjectMeta{
					Name: "fix-follow-up-1", Namespace: "default", Labels: map[string]string{CausedByLabel: "fix-1"},
				}})
			}
			c := testClient(t, objects...)
			if _, err := (&RemediationReconciler{Client: c, Live: c}).Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fix)}); err != nil {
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

// A slow reviewer approves when the broken rollout has already missed its
// deadline. That must not count against the change they approve.
func TestOnlyADeadlineMissedByThisRolloutCounts(t *testing.T) {
	applied := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		missed   time.Time
		observed int64
		want     bool
	}{
		{"missed before the change", applied.Add(-5 * time.Minute), 4, false},
		{"still shown after the controller saw the change", applied.Add(-5 * time.Minute), 5, false},
		{"missed by the old rollout while the change was on its way", applied.Add(time.Second), 4, false},
		{"missed by the change", applied.Add(10 * time.Minute), 5, true},
	} {
		at := metav1.NewTime(applied)
		fix := verifyingSuggestion(5, applied.Add(time.Hour))
		fix.Status.ExecutedAt = &at
		deployment := deploymentFixture("default", "web", 5, "registry.example/good:v1")
		deployment.Status.ObservedGeneration = tc.observed
		cond := appsv1.DeploymentCondition{LastUpdateTime: metav1.NewTime(tc.missed)}
		if got := aboutThisRollout(fix, deployment, cond); got != tc.want {
			t.Errorf("%s: got %t", tc.name, got)
		}
	}
}

func TestVerificationFailureDoesNotRollBackAfterAnotherChange(t *testing.T) {
	ctx := context.Background()
	// Someone edited the Deployment after our patch at generation 5.
	for _, tc := range []struct{ name, image, phase, message string }{
		{"another field", "registry.example/good:v1", v1.PhaseFailed, "left as it is"},
		{"the approved image itself", "registry.example/someone-else:v3", v1.PhaseObsolete, "someone else replaced"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deployment := deploymentFixture("default", "web", 6, tc.image)
			deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: 6, UpdatedReplicas: 1, Replicas: 1}
			fix := verifyingSuggestion(5, time.Now().Add(-time.Minute))
			c := testClient(t, deployment, fix)
			got := reconcileFix(t, &RemediationReconciler{Client: c, Live: c}, fix)
			if got.Status.Phase != tc.phase || !strings.Contains(got.Status.Message, tc.message) {
				t.Fatalf("got %s: %s, want %s mentioning %q", got.Status.Phase, got.Status.Message, tc.phase, tc.message)
			}
			unchanged := &appsv1.Deployment{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(deployment), unchanged); err != nil {
				t.Fatal(err)
			}
			if image := unchanged.Spec.Template.Spec.Containers[0].Image; image != tc.image {
				t.Fatalf("another actor's change was overwritten: %s", image)
			}
		})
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
		r := &RemediationReconciler{Client: c, Live: c}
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

// A label says nothing about ownership: a Pod somebody runs with the labels of
// the Deployment, for example to debug it, must not count as one of its Pods.
func TestPodWithTheLabelsOfTheDeploymentIsNotItsPod(t *testing.T) {
	deployment := deploymentFixture("default", "web", 1, "registry.invalid/bad:missing")
	healthy := podOwnedBy("default", "web-pod", "pod-1", "web-rs", "")
	healthy.Status.ContainerStatuses[0].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	alone := podOwnedBy("default", "debug", "pod-2", "web-rs", "ErrImagePull")
	alone.OwnerReferences = nil
	fix := approvedSuggestion("pod-1")
	c := testClient(t, deployment, replicaSetFixture("default", "web-rs", "web", "deploy-1"), healthy, alone, fix)
	if got := reconcileFix(t, &RemediationReconciler{Client: c, Live: c}, fix); got.Status.Phase != v1.PhaseResolved || got.Status.Applied {
		t.Fatalf("got %s: %s", got.Status.Phase, got.Status.Message)
	}
}

// selectiveClient reports lists that copy every Pod or ReplicaSet of the
// namespace out of the cache. One per approval is enough to run the operator
// out of memory when many are approved together.
type selectiveClient struct {
	client.Client
	t     *testing.T
	lists int
}

func (c *selectiveClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	switch list.(type) {
	case *corev1.PodList, *metav1.PartialObjectMetadataList:
		c.lists++
		if selector := (&client.ListOptions{}).ApplyOptions(opts).LabelSelector; selector == nil || selector.Empty() {
			c.t.Errorf("%T without a selector", list)
		}
	}
	return c.Client.List(ctx, list, opts...)
}

func TestChecksReadOnlyTheirOwnWorkload(t *testing.T) {
	deployment := memoryDeployment("32Mi", "16Mi")
	fix := approvedMemorySuggestion()
	c := &selectiveClient{t: t, Client: testClient(t, deployment, diagnosedReplicaSet(deployment), oomPod("web-abc-1", "pod-1", time.Now()), fix)}
	r := &RemediationReconciler{Client: c, Live: c}
	got := reconcileFix(t, r, fix)
	if got.Status.Phase != v1.PhaseVerifying {
		t.Fatalf("got %s: %s", got.Status.Phase, got.Status.Message)
	}
	// The rollout is ready, so the next check looks for new OOM kills.
	now := metav1.Now()
	got.Status.RolloutReadyAt = &now
	if err := c.Status().Update(context.Background(), got); err != nil {
		t.Fatal(err)
	}
	before := c.lists
	reconcileFix(t, r, got)
	if before == 0 || c.lists == before {
		t.Fatalf("lists: %d before the change, %d after", before, c.lists-before)
	}
}

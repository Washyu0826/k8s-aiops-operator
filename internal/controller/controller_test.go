package controller

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"ai-operator/ai"
	v1 "ai-operator/api/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type countingCollector struct{ calls int }

func (c *countingCollector) Collect(context.Context, *corev1.Pod, string) Evidence {
	c.calls++
	return Evidence{Warnings: []string{"Container logs unavailable (previous=false)."}}
}

func testClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&corev1.Pod{}, &v1.FixSuggestion{}).
		WithObjects(objects...).Build()
}

func failingPod() *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default", UID: "pod-1"},
		Status: corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{{
			Name: "app", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ErrImagePull"}},
		}}},
	}
}

func TestRepeatedObservationAndRestartDoNotDuplicateOrMutatePod(t *testing.T) {
	ctx := context.Background()
	pod := failingPod()
	c := testClient(t, pod)
	key := client.ObjectKeyFromObject(pod)
	before := &corev1.Pod{}
	if err := c.Get(ctx, key, before); err != nil {
		t.Fatal(err)
	}
	collector := &countingCollector{}
	for i := 0; i < 3; i++ {
		// Recreate the reconciler to model loss of all process-local state.
		r := &PodReconciler{Client: c, Collector: collector}
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
	}
	list := &v1.FixSuggestionList{}
	if err := c.List(ctx, list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 || collector.calls != 1 {
		t.Fatalf("suggestions=%d collections=%d, want one of each", len(list.Items), collector.calls)
	}
	after := &corev1.Pod{}
	if err := c.Get(ctx, key, after); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatal("observation mutated the Pod")
	}
	// Kubernetes changes the waiting reason during the same image pull incident.
	after.Status.ContainerStatuses[0].State.Waiting.Reason = "ImagePullBackOff"
	if err := c.Status().Update(ctx, after); err != nil {
		t.Fatal(err)
	}
	if _, err := (&PodReconciler{Client: c, Collector: collector}).Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	if err := c.List(ctx, list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 {
		t.Fatal("backoff transition created another suggestion")
	}
}

func TestReplacementPodGetsDistinctIdentity(t *testing.T) {
	ctx := context.Background()
	pod := failingPod()
	c := testClient(t, pod)
	r := &PodReconciler{Client: c, Collector: &countingCollector{}}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(pod)}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, pod); err != nil {
		t.Fatal(err)
	}
	pod = failingPod()
	pod.UID = "pod-2"
	if err := c.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	list := &v1.FixSuggestionList{}
	if err := c.List(ctx, list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 2 {
		t.Fatalf("replacement identity lost: %d suggestions", len(list.Items))
	}
}

type failingGetClient struct{ client.Client }

func (c failingGetClient) Get(_ context.Context, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	return apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, key.Name, errors.New("denied"))
}

func TestReadErrorsAreReturnedForRetry(t *testing.T) {
	r := &PodReconciler{Client: failingGetClient{testClient(t)}, Collector: &countingCollector{}}
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "default", Name: "demo"}})
	if !apierrors.IsForbidden(err) {
		t.Fatalf("expected retryable permission error, got %v", err)
	}
}

type failingCreateClient struct{ client.Client }

func (c failingCreateClient) Create(context.Context, client.Object, ...client.CreateOption) error {
	return errors.New("API temporarily unavailable")
}

func TestFailedPersistenceIsRetried(t *testing.T) {
	pod := failingPod()
	c := testClient(t, pod)
	r := &PodReconciler{Client: failingCreateClient{c}, Collector: &countingCollector{}}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(pod)}
	if _, err := r.Reconcile(context.Background(), req); err == nil {
		t.Fatal("create error was swallowed")
	}
	r.Client = c
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	list := &v1.FixSuggestionList{}
	if err := c.List(context.Background(), list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 {
		t.Fatal("retry did not persist one suggestion")
	}
}

type failingStatusClient struct{ client.Client }
type failingStatusWriter struct{ client.SubResourceWriter }

func (c failingStatusClient) Status() client.SubResourceWriter {
	return failingStatusWriter{c.Client.Status()}
}
func (w failingStatusWriter) Patch(context.Context, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
	return errors.New("status write interrupted")
}

func TestStatusRecoversWithoutTheOriginalPod(t *testing.T) {
	ctx := context.Background()
	fix := &v1.FixSuggestion{
		ObjectMeta: metav1.ObjectMeta{Name: "fix-demo", Namespace: "default", Generation: 1, Labels: map[string]string{ManagedByLabel: ManagedByValue}},
		Spec:       v1.FixSuggestionSpec{PodName: "deleted-pod", PodUID: "old-pod"},
	}
	c := testClient(t, fix)
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fix)}
	broken := &SuggestionReconciler{Client: failingStatusClient{c}}
	if _, err := broken.Reconcile(ctx, req); err == nil {
		t.Fatal("status error was swallowed")
	}
	r := &SuggestionReconciler{Client: c}
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	got := &v1.FixSuggestion{}
	if err := c.Get(ctx, req.NamespacedName, got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != "Proposed" || got.Status.Applied || got.Status.DiagnosedAt == nil || len(got.Status.Conditions) != 1 {
		t.Fatalf("incomplete status: %+v", got.Status)
	}
	version := got.ResourceVersion
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, req.NamespacedName, got); err != nil {
		t.Fatal(err)
	}
	if version != got.ResourceVersion {
		t.Fatal("stable status was unnecessarily rewritten")
	}
}

func TestFailureDetection(t *testing.T) {
	oom := &corev1.ContainerStateTerminated{Reason: "OOMKilled", ExitCode: 137}
	for _, tc := range []struct {
		name   string
		status corev1.ContainerStatus
		init   bool
		want   string
	}{
		{name: "OOM evidence wins over crash backoff", status: corev1.ContainerStatus{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}, LastTerminationState: corev1.ContainerState{Terminated: oom}}, want: "OOMKilled"},
		{name: "recovered container ignores old OOM", status: corev1.ContainerStatus{State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}, LastTerminationState: corev1.ContainerState{Terminated: oom}}},
		{name: "init failure", init: true, status: corev1.ContainerStatus{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CreateContainerConfigError"}}}, want: "CreateContainerConfigError"},
		{name: "normal creation", status: corev1.ContainerStatus{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{}
			tc.status.Name = "app"
			if tc.init {
				pod.Status.InitContainerStatuses = []corev1.ContainerStatus{tc.status}
			} else {
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{tc.status}
			}
			got := DetectFailures(pod)
			if tc.want == "" {
				if len(got) != 0 {
					t.Fatalf("false positive: %+v", got)
				}
				return
			}
			if len(got) != 1 || got[0].Reason != tc.want || got[0].Container != "app" {
				t.Fatalf("got %+v, want %s", got, tc.want)
			}
		})
	}
}

type stubRefiner struct {
	advice ai.Advice
	err    error
}

func (s stubRefiner) Refine(_ context.Context, _ ai.Input, base ai.Advice) (ai.Advice, error) {
	if s.err != nil {
		return base, s.err
	}
	return s.advice, nil
}

func TestRefinerResultIsUsedOnlyWhenActionIsUnchanged(t *testing.T) {
	cases := []struct {
		name        string
		refiner     stubRefiner
		wantSource  string
		wantProblem string
	}{
		{"accepted", stubRefiner{advice: ai.Advice{Problem: "refined", Action: "fix_image"}}, "llm", "refined"},
		{"error falls back", stubRefiner{err: errors.New("timeout")}, "rules", "Container image could not be pulled"},
		{"changed action discarded", stubRefiner{advice: ai.Advice{Problem: "refined", Action: "increase_memory"}}, "rules", "Container image could not be pulled"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			pod := failingPod()
			c := testClient(t, pod)
			r := &PodReconciler{Client: c, Collector: &countingCollector{}, Refiner: tc.refiner}
			if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(pod)}); err != nil {
				t.Fatal(err)
			}
			list := &v1.FixSuggestionList{}
			if err := c.List(ctx, list); err != nil {
				t.Fatal(err)
			}
			if len(list.Items) != 1 {
				t.Fatalf("suggestions=%d, want 1", len(list.Items))
			}
			spec := list.Items[0].Spec
			if spec.Source != tc.wantSource || spec.Problem != tc.wantProblem || spec.Action != "fix_image" {
				t.Fatalf("source=%q problem=%q action=%q", spec.Source, spec.Problem, spec.Action)
			}
		})
	}
}

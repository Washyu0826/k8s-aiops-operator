package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"ai-operator/ai"
	v1 "ai-operator/api/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// scriptedModel returns its answers in order and records what it was asked.
type scriptedModel struct {
	answers []ai.Diagnosis
	inputs  []ai.Input
}

func (m *scriptedModel) Diagnose(_ context.Context, input ai.Input) ai.Diagnosis {
	m.inputs = append(m.inputs, input)
	next := m.answers[0]
	if len(m.answers) > 1 {
		m.answers = m.answers[1:]
	}
	return next
}

type fixedCollector struct{ evidence Evidence }

func (c fixedCollector) Collect(context.Context, *corev1.Pod, string) Evidence { return c.evidence }

func crashedPod() *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default", UID: "pod-1"},
		Spec:       corev1.PodSpec{InitContainers: []corev1.Container{{Name: "migrate"}}, Containers: []corev1.Container{{Name: "app"}}},
	}
}

func crashSuggestion() *v1.FixSuggestion {
	return &v1.FixSuggestion{
		ObjectMeta: metav1.ObjectMeta{Name: "fix-crash", Namespace: "default", Labels: map[string]string{ManagedByLabel: ManagedByValue}},
		Spec: v1.FixSuggestionSpec{
			Action: "investigate", FailureReason: "Error", FailureFamily: "crash",
			PodName: "demo", PodNamespace: "default", PodUID: "pod-1", ContainerName: "app",
		},
		Status: v1.FixSuggestionStatus{Phase: v1.PhaseProposed},
	}
}

func answered() ai.Diagnosis {
	return ai.Diagnosis{
		Outcome: ai.OutcomeAnswered, RootCause: "app_missing_env", Summary: "API_TOKEN is not set.",
		Quotes: []string{"API_TOKEN must be configured"}, InputTokens: 300, OutputTokens: 40, Latency: 1200 * time.Millisecond,
	}
}

type diagnosisHarness struct {
	*DiagnosisReconciler
	now time.Time
}

func newDiagnosisHarness(c client.Client, model RootCauseModel) *diagnosisHarness {
	h := &diagnosisHarness{now: time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)}
	h.DiagnosisReconciler = &DiagnosisReconciler{
		Client: c, Live: c, Collector: fixedCollector{Evidence{Logs: "API_TOKEN must be configured"}},
		Model: model, Provider: "qwen", ModelName: "m", Now: func() time.Time { return h.now },
	}
	return h
}

func (h *diagnosisHarness) step(t *testing.T) (*v1.FixSuggestion, ctrl.Result) {
	t.Helper()
	key := client.ObjectKey{Namespace: "default", Name: "fix-crash"}
	result, err := h.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	if err != nil {
		t.Fatal(err)
	}
	fix := &v1.FixSuggestion{}
	if err := h.Client.Get(context.Background(), key, fix); err != nil {
		t.Fatal(err)
	}
	return fix, result
}

func TestDiagnosisIsRecordedOnceAndLeavesTheSpecAlone(t *testing.T) {
	original := crashSuggestion()
	model := &scriptedModel{answers: []ai.Diagnosis{answered()}}
	h := newDiagnosisHarness(testClient(t, crashedPod(), original.DeepCopy()), model)

	fix, _ := h.step(t)
	d := fix.Status.Diagnosis
	if d == nil || d.RootCause != "app_missing_env" || d.Provider != "qwen" || d.Model != "m" || d.Attempts != 1 || d.InputTokens != 300 || d.LatencyMillis != 1200 {
		t.Fatalf("unexpected diagnosis: %+v", d)
	}
	if fix.Spec.Action != original.Spec.Action || fix.Status.Phase != v1.PhaseProposed {
		t.Fatalf("the model influenced the decision: action=%s phase=%s", fix.Spec.Action, fix.Status.Phase)
	}
	h.now = h.now.Add(time.Hour)
	h.step(t)
	if len(model.inputs) != 1 {
		t.Fatalf("model was called %d times for one incident", len(model.inputs))
	}
}

func TestDiagnosisRetriesOnceThenGivesUp(t *testing.T) {
	failed := ai.Diagnosis{Outcome: ai.OutcomeFailed, Message: "model request failed: timeout", InputTokens: 10}
	model := &scriptedModel{answers: []ai.Diagnosis{failed}}
	h := newDiagnosisHarness(testClient(t, crashedPod(), crashSuggestion()), model)

	fix, result := h.step(t)
	if fix.Status.Diagnosis.Final() || result.RequeueAfter != diagnosisRetryDelay {
		t.Fatalf("first failure must be retried later: %+v %+v", fix.Status.Diagnosis, result)
	}
	// Writing the status triggers a reconcile at once; it must not retry early.
	h.now = h.now.Add(time.Second)
	if _, result = h.step(t); len(model.inputs) != 1 || result.RequeueAfter != diagnosisRetryDelay-time.Second {
		t.Fatalf("calls=%d requeue=%s", len(model.inputs), result.RequeueAfter)
	}
	h.now = h.now.Add(diagnosisRetryDelay)
	fix, _ = h.step(t)
	if d := fix.Status.Diagnosis; !d.Final() || d.Attempts != 2 || d.InputTokens != 20 {
		t.Fatalf("second failure must be final and add up usage: %+v", d)
	}
	h.now = h.now.Add(time.Hour)
	if h.step(t); len(model.inputs) != 2 {
		t.Fatalf("model was called %d times, limit is %d", len(model.inputs), v1.MaxDiagnosisAttempts)
	}
}

func TestDiagnosisRetryReplacesTheFailure(t *testing.T) {
	model := &scriptedModel{answers: []ai.Diagnosis{{Outcome: ai.OutcomeFailed, Message: "model returned status 503"}, answered()}}
	h := newDiagnosisHarness(testClient(t, crashedPod(), crashSuggestion()), model)
	h.step(t)
	h.now = h.now.Add(diagnosisRetryDelay)
	fix, _ := h.step(t)
	if d := fix.Status.Diagnosis; d.Outcome != "Answered" || d.Message != "" || d.Attempts != 2 {
		t.Fatalf("unexpected diagnosis: %+v", d)
	}
}

func TestDiagnosisOnlyRunsForOpenCrashes(t *testing.T) {
	cases := map[string]func(*v1.FixSuggestion){
		"rules already explain it": func(f *v1.FixSuggestion) { f.Spec.FailureFamily = "image-pull" },
		"status not initialized":   func(f *v1.FixSuggestion) { f.Status.Phase = "" },
		"already approved":         func(f *v1.FixSuggestion) { f.Status.Phase = v1.PhaseApproved },
		"closed":                   func(f *v1.FixSuggestion) { f.Status.Phase = v1.PhaseRejected },
		"not ours":                 func(f *v1.FixSuggestion) { f.Labels = nil },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			fix := crashSuggestion()
			change(fix)
			model := &scriptedModel{answers: []ai.Diagnosis{answered()}}
			got, _ := newDiagnosisHarness(testClient(t, crashedPod(), fix), model).step(t)
			if len(model.inputs) != 0 || got.Status.Diagnosis != nil {
				t.Fatalf("model was asked: %+v", got.Status.Diagnosis)
			}
		})
	}
}

// Right after a status write the informer cache can still hold the old object.
func TestDiagnosisIsNotRepeatedWhenTheCacheLags(t *testing.T) {
	model := &scriptedModel{answers: []ai.Diagnosis{answered()}}
	stale := testClient(t, crashedPod(), crashSuggestion())
	done := crashSuggestion()
	done.Status.Diagnosis = &v1.Diagnosis{Outcome: "Answered", RootCause: "app_missing_env", Attempts: 1}
	h := newDiagnosisHarness(stale, model)
	h.Live = testClient(t, done)
	h.step(t)
	if len(model.inputs) != 0 {
		t.Fatal("a second model call was made because of a stale cache")
	}
}

func TestDiagnosisSkipsAReplacedPod(t *testing.T) {
	pod := crashedPod()
	pod.UID = "another-pod"
	model := &scriptedModel{answers: []ai.Diagnosis{answered()}}
	fix, _ := newDiagnosisHarness(testClient(t, pod, crashSuggestion()), model).step(t)
	if len(model.inputs) != 0 || fix.Status.Diagnosis.Outcome != ai.OutcomeSkipped {
		t.Fatalf("evidence of a different Pod was used: %+v", fix.Status.Diagnosis)
	}
}

func TestDiagnosisTellsTheModelAboutInitContainers(t *testing.T) {
	for container, want := range map[string]bool{"migrate": true, "app": false} {
		fix := crashSuggestion()
		fix.Spec.ContainerName = container
		model := &scriptedModel{answers: []ai.Diagnosis{answered()}}
		newDiagnosisHarness(testClient(t, crashedPod(), fix), model).step(t)
		if model.inputs[0].InitContainer != want {
			t.Errorf("%s: InitContainer=%v, want %v", container, model.inputs[0].InitContainer, want)
		}
	}
}

// The outcome names exist in both packages because api/v1 must not import ai.
func TestFinalOutcomesMatchTheModelPackage(t *testing.T) {
	for outcome, final := range map[string]bool{
		ai.OutcomeAnswered: true, ai.OutcomeUndetermined: true,
		ai.OutcomeRejected: false, ai.OutcomeFailed: false, ai.OutcomeSkipped: false,
	} {
		if got := (&v1.Diagnosis{Outcome: outcome, Attempts: 1}).Final(); got != final {
			t.Errorf("%s: Final()=%v, want %v", outcome, got, final)
		}
	}
	if (*v1.Diagnosis)(nil).Final() {
		t.Error("a missing diagnosis is not final")
	}
}

func TestKeepEndKeepsTheLastWholeLines(t *testing.T) {
	log := strings.Repeat("password=[REDACTED] noise\n", 1000) + "fatal: the actual cause"
	got := keepEnd(log, 200)
	if len(got) > 200 || !strings.HasSuffix(got, "fatal: the actual cause") || !strings.HasPrefix(got, "password=") {
		t.Fatalf("unexpected tail: %q", got)
	}
	if got := keepEnd("short", 200); got != "short" {
		t.Fatalf("short text changed: %q", got)
	}
	if got := keepEnd(strings.Repeat("錯", 100), 50); got != strings.Repeat("錯", 16) {
		t.Fatalf("cut inside a character: %q", got)
	}
}

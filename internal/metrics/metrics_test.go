package metrics

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"ai-operator/ai"
	v1 "ai-operator/api/v1"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var now = time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

func ago(d time.Duration) *metav1.Time {
	t := metav1.NewTime(now.Add(-d))
	return &t
}

func TestRemediationOutcomeSaysWhetherTheWorkloadWasTouched(t *testing.T) {
	for _, tc := range []struct {
		phase, previous string
		applied         bool
		want            string
	}{
		{v1.PhaseResolved, v1.PhaseVerifying, true, "resolved"},
		{v1.PhaseResolved, v1.PhaseApproved, false, "not_needed"},
		{v1.PhaseRolledBack, v1.PhaseVerifying, true, "rolled_back"},
		{v1.PhaseFailed, v1.PhaseVerifying, true, "failed"},
		{v1.PhaseFailed, v1.PhaseApproved, false, "refused"},
		// The patch may have landed just before a restart.
		{v1.PhaseFailed, v1.PhaseExecuting, false, "failed"},
		{v1.PhaseObsolete, v1.PhaseVerifying, true, "obsolete"},
	} {
		fix := &v1.FixSuggestion{Status: v1.FixSuggestionStatus{Phase: tc.phase, Applied: tc.applied}}
		if got := remediationOutcome(fix, tc.previous); got != tc.want {
			t.Errorf("%s from %s, applied=%t: got %s, want %s", tc.phase, tc.previous, tc.applied, got, tc.want)
		}
	}
}

func TestUnknownFailureReasonsShareOneSeries(t *testing.T) {
	before := testutil.CollectAndCount(incidents)
	other := incidents.WithLabelValues("other", "investigate")
	start := testutil.ToFloat64(other)
	for _, family := range []string{"evicted", "vendor-reason-7f3a", ""} {
		IncidentOpened(&v1.FixSuggestion{Spec: v1.FixSuggestionSpec{FailureFamily: family, Action: "investigate"}}, time.Time{}, now)
	}
	if got := testutil.CollectAndCount(incidents); got != before {
		t.Fatalf("raw failure reasons created %d new series", got-before)
	}
	if got := testutil.ToFloat64(other) - start; got != 3 {
		t.Fatalf("expected 3 incidents under other, got %v", got)
	}
}

func TestSkippedDiagnosisIsNotAModelCall(t *testing.T) {
	const provider, model = "test", "skip"
	InitModel(provider, model)
	Diagnosed(provider, model, ai.Diagnosis{Outcome: ai.OutcomeSkipped})
	Diagnosed(provider, model, ai.Diagnosis{Outcome: ai.OutcomeFailed, InputTokens: 7, OutputTokens: 2, Latency: time.Second})
	if got := histogramCount(t, "ai_operator_diagnosis_duration_seconds", model); got != 1 {
		t.Fatalf("expected one timed call, got %d", got)
	}
	if got := testutil.ToFloat64(diagnosisTokens.WithLabelValues(provider, model, "input")); got != 7 {
		t.Fatalf("a failed call still spent its tokens; got %v", got)
	}
}

func TestStateCollector(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	suggestion := func(name, namespace, action string, status v1.FixSuggestionStatus) *v1.FixSuggestion {
		return &v1.FixSuggestion{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: v1.FixSuggestionSpec{Action: action}, Status: status}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		suggestion("a", "default", "fix_image", v1.FixSuggestionStatus{Phase: v1.PhaseProposed, DiagnosedAt: ago(time.Minute)}),
		suggestion("b", "default", "fix_image", v1.FixSuggestionStatus{Phase: v1.PhaseProposed, DiagnosedAt: ago(time.Hour)}),
		suggestion("c", "default", "increase_memory", v1.FixSuggestionStatus{Phase: v1.PhaseExecuting, DiagnosedAt: ago(time.Hour), Approval: &v1.ApprovalInfo{At: ago(time.Minute)}}),
		suggestion("d", "default", "fix_image", v1.FixSuggestionStatus{Phase: v1.PhaseResolved, DiagnosedAt: ago(time.Hour), CompletedAt: ago(time.Minute)}),
		suggestion("e", "elsewhere", "fix_image", v1.FixSuggestionStatus{Phase: v1.PhaseProposed, DiagnosedAt: ago(24 * time.Hour)}),
	).Build()

	elected := make(chan struct{})
	collector := &StateCollector{Reader: c, Namespace: "default", Elected: elected}
	if got := testutil.CollectAndCount(collector); got != 0 {
		t.Fatalf("a standby replica reported %d series; a sum would count every suggestion twice", got)
	}
	close(elected)

	// The fake client drops sub-second precision only, so these are exact.
	want := `
# HELP ai_operator_oldest_suggestion_timestamp_seconds When the oldest suggestion in an unfinished phase entered it (Executing: when it was approved).
# TYPE ai_operator_oldest_suggestion_timestamp_seconds gauge
ai_operator_oldest_suggestion_timestamp_seconds{action="fix_image",phase="Proposed"} 1.7987148e+09
ai_operator_oldest_suggestion_timestamp_seconds{action="increase_memory",phase="Executing"} 1.79871834e+09
`
	if err := testutil.CollectAndCompare(collector, strings.NewReader(want), "ai_operator_oldest_suggestion_timestamp_seconds"); err != nil {
		t.Error(err)
	}
	counts := gather(t, collector, "ai_operator_suggestions")
	if counts["fix_image/Proposed"] != 2 || counts["fix_image/Resolved"] != 1 || counts["increase_memory/Executing"] != 1 {
		t.Errorf("wrong counts: %v", counts)
	}
	// Zeros are exported, so a phase that empties drops to 0 instead of vanishing.
	if value, ok := counts["investigate/Failed"]; !ok || value != 0 {
		t.Errorf("an empty phase must be reported as 0: %v", counts)
	}
}

func TestStateCollectorErrorDoesNotFailTheScrape(t *testing.T) {
	broken := interceptor.NewClient(fake.NewClientBuilder().Build(), interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("cache is not started")
		},
	})
	elected := make(chan struct{})
	close(elected)
	registry := prometheus.NewRegistry()
	registry.MustRegister(&StateCollector{Reader: broken, Namespace: "default", Elected: elected})
	if families, err := registry.Gather(); err != nil || len(families) != 0 {
		t.Fatalf("got %d families, error %v", len(families), err)
	}
}

func gather(t *testing.T, collector prometheus.Collector, name string) map[string]float64 {
	t.Helper()
	registry := prometheus.NewRegistry()
	registry.MustRegister(collector)
	gathered, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]float64{}
	for _, family := range gathered {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.Metric {
			var values []string
			for _, label := range metric.Label {
				values = append(values, label.GetValue())
			}
			out[strings.Join(values, "/")] = metric.GetGauge().GetValue()
		}
	}
	return out
}

func histogramCount(t *testing.T, name, model string) uint64 {
	t.Helper()
	registry := prometheus.NewRegistry()
	registry.MustRegister(diagnosisDuration)
	gathered, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range gathered {
		for _, metric := range family.Metric {
			for _, label := range metric.Label {
				if family.GetName() == name && label.GetName() == "model" && label.GetValue() == model {
					return metric.GetHistogram().GetSampleCount()
				}
			}
		}
	}
	return 0
}

package metrics

import (
	"context"
	"time"

	v1 "ai-operator/api/v1"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// phaseNew stands for the empty phase of a suggestion that was created but not
// yet marked Proposed.
const phaseNew = "New"

var phases = []string{
	phaseNew, v1.PhaseProposed, v1.PhaseApproved, v1.PhaseRejected, v1.PhaseExecuting, v1.PhaseVerifying,
	v1.PhaseResolved, v1.PhaseFailed, v1.PhaseObsolete, v1.PhaseRolledBack,
}

var (
	suggestionsDesc = prometheus.NewDesc("ai_operator_suggestions",
		"FixSuggestion objects that exist now, by phase and action.", []string{"phase", "action"}, nil)
	oldestDesc = prometheus.NewDesc("ai_operator_oldest_suggestion_timestamp_seconds",
		"When the oldest suggestion in an unfinished phase entered it (Executing: when it was approved).", []string{"phase", "action"}, nil)
)

// StateCollector reads the suggestions at scrape time instead of keeping
// gauges in step with every transition, so the values are right immediately
// after a restart and cannot drift from the objects.
type StateCollector struct {
	Reader    client.Reader
	Namespace string
	// Elected is closed once this replica leads. Only the leader reports:
	// otherwise a sum over two replicas would count every object twice.
	Elected <-chan struct{}
}

func (*StateCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- suggestionsDesc
	ch <- oldestDesc
}

func (s *StateCollector) Collect(ch chan<- prometheus.Metric) {
	select {
	case <-s.Elected:
	default:
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	list := &v1.FixSuggestionList{}
	// The items are only read, so sharing the cache's objects is safe and avoids
	// copying all of them on every scrape.
	if err := s.Reader.List(ctx, list, client.InNamespace(s.Namespace), client.UnsafeDisableDeepCopy); err != nil {
		// Reporting an invalid metric would fail the whole scrape and take the
		// reconcile metrics down with it. A missing series is visible enough.
		return
	}
	type key struct{ phase, action string }
	count := map[key]float64{}
	oldest := map[key]time.Time{}
	for i := range list.Items {
		fix := &list.Items[i]
		k := key{fix.Status.Phase, oneOf(fix.Spec.Action, actions)}
		if k.phase == "" {
			k.phase = phaseNew
		}
		count[k]++
		if entered := enteredPhase(fix); !entered.IsZero() && (oldest[k].IsZero() || entered.Before(oldest[k])) {
			oldest[k] = entered
		}
	}
	for _, phase := range phases {
		for _, action := range actions {
			k := key{phase, action}
			ch <- prometheus.MustNewConstMetric(suggestionsDesc, prometheus.GaugeValue, count[k], phase, action)
			if at, ok := oldest[k]; ok {
				ch <- prometheus.MustNewConstMetric(oldestDesc, prometheus.GaugeValue, float64(at.Unix()), phase, action)
			}
		}
	}
}

// enteredPhase is zero for terminal phases, where waiting has no meaning.
func enteredPhase(fix *v1.FixSuggestion) time.Time {
	switch fix.Status.Phase {
	case "":
		return fix.CreationTimestamp.Time
	case v1.PhaseProposed:
		if at := fix.Status.DiagnosedAt; at != nil {
			return at.Time
		}
	case v1.PhaseApproved, v1.PhaseExecuting:
		if approval := fix.Status.Approval; approval != nil && approval.At != nil {
			return approval.At.Time
		}
	case v1.PhaseVerifying:
		if at := fix.Status.ExecutedAt; at != nil {
			return at.Time
		}
	}
	return time.Time{}
}

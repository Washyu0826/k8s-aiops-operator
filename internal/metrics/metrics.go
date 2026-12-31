// Package metrics defines the operator's own Prometheus metrics. Reconcile,
// queue, API client and leader election metrics come from controller-runtime.
//
// Labels never carry Pod, workload or namespace names: those are unbounded, and
// the FixSuggestion objects already answer "which one".
package metrics

import (
	"time"

	"ai-operator/ai"
	v1 "ai-operator/api/v1"

	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// Outcomes of an approved suggestion. The phase alone does not say whether the
// workload was touched, which is the first thing an on-call engineer asks.
const (
	outcomeResolved   = "resolved"    // applied and verified
	outcomeRolledBack = "rolled_back" // applied, verification failed, previous values restored
	outcomeFailed     = "failed"      // applied or possibly applied, and left for a human
	outcomeRefused    = "refused"     // a safety check stopped it before any change
	outcomeNotNeeded  = "not_needed"  // the failure had already cleared
	outcomeObsolete   = "obsolete"    // the workload is gone
)

var (
	families = []string{"image-pull", "oom", "crash", "config", "scheduling", "other"}
	actions  = []string{"fix_image", "increase_memory", "investigate"}
	outcomes = []string{outcomeResolved, outcomeRolledBack, outcomeFailed, outcomeRefused, outcomeNotNeeded, outcomeObsolete}

	incidents = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "ai_operator_incidents_total",
		Help: "Suggestions opened, by failure family and proposed action.",
	}, []string{"family", "action"})

	detectionDelay = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "ai_operator_detection_delay_seconds",
		Help: "Time from a container's termination to its first suggestion. Kubernetes records the termination in whole seconds, so values are up to 1s too high.",
		// 10 is the objective in monitoring/alerts.yaml and must stay a bucket.
		Buckets: []float64{1, 2, 5, 10, 30, 60, 300, 1800},
	}, []string{"family"})

	decisions = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "ai_operator_decisions_total",
		Help: "Human decisions recorded, by action.",
	}, []string{"action", "decision"})

	decisionWait = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "ai_operator_decision_wait_seconds",
		Help:    "Time a suggestion waited for a human decision.",
		Buckets: []float64{30, 60, 300, 900, 1800, 3600, 4 * 3600, 12 * 3600, 24 * 3600},
	}, []string{"action"})

	remediations = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "ai_operator_remediations_total",
		Help: "Approved suggestions that reached a terminal phase, by action and outcome.",
	}, []string{"action", "outcome"})

	remediationDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "ai_operator_remediation_duration_seconds",
		Help: "Time from approval to a terminal phase, for changes that were applied. increase_memory includes its observation window.",
		// 180 is the rollout deadline, 780 that deadline plus the default window.
		Buckets: []float64{5, 10, 20, 40, 60, 120, 180, 300, 600, 660, 780, 1800},
	}, []string{"action", "outcome"})

	diagnoses = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "ai_operator_diagnoses_total",
		Help: "Root-cause diagnosis attempts, by outcome. Skipped means no model call was made.",
	}, []string{"provider", "model", "outcome"})

	diagnosisDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "ai_operator_diagnosis_duration_seconds",
		Help: "Duration of one model call.",
		// Calls are cancelled at 15 seconds.
		Buckets: []float64{0.5, 1, 2, 3, 5, 8, 12, 15, 20},
	}, []string{"provider", "model"})

	diagnosisTokens = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "ai_operator_diagnosis_tokens_total",
		Help: "Tokens the provider reported, by direction (input or output).",
	}, []string{"provider", "model", "direction"})
)

// Every label combination starts at 0. A counter that first appears as 1 gives
// increase() nothing to subtract from, so the first rollback after a restart,
// the one that matters, would never fire an alert.
func init() {
	ctrlmetrics.Registry.MustRegister(incidents, detectionDelay, decisions, decisionWait,
		remediations, remediationDuration, diagnoses, diagnosisDuration, diagnosisTokens)
	for _, family := range []string{"crash", "oom"} {
		detectionDelay.WithLabelValues(family)
	}
	for _, family := range families {
		for _, action := range actions {
			incidents.WithLabelValues(family, action)
		}
	}
	for _, action := range actions {
		decisionWait.WithLabelValues(action)
		for _, decision := range []string{"approved", "rejected"} {
			decisions.WithLabelValues(action, decision)
		}
		for _, outcome := range outcomes {
			remediations.WithLabelValues(action, outcome)
		}
	}
	for _, action := range []string{"fix_image", "increase_memory"} {
		for _, outcome := range []string{outcomeResolved, outcomeRolledBack, outcomeFailed, outcomeObsolete} {
			remediationDuration.WithLabelValues(action, outcome)
		}
	}
}

// InitModel creates the series of the configured model at 0.
func InitModel(provider, model string) {
	for _, outcome := range []string{ai.OutcomeAnswered, ai.OutcomeUndetermined, ai.OutcomeRejected, ai.OutcomeFailed, ai.OutcomeSkipped} {
		diagnoses.WithLabelValues(provider, model, outcome)
	}
	for _, direction := range []string{"input", "output"} {
		diagnosisTokens.WithLabelValues(provider, model, direction)
	}
	diagnosisDuration.WithLabelValues(provider, model)
}

// IncidentOpened records a new suggestion. failedAt is when its container
// terminated; it is zero when the failure is not a termination, or when the
// suggestion reopens a known failure and the delay would say nothing about
// detection.
func IncidentOpened(fix *v1.FixSuggestion, failedAt, now time.Time) {
	// The family of an unknown failure is its raw reason, which any runtime or
	// controller can invent.
	family := oneOf(fix.Spec.FailureFamily, families)
	incidents.WithLabelValues(family, oneOf(fix.Spec.Action, actions)).Inc()
	if !failedAt.IsZero() {
		detectionDelay.WithLabelValues(family).Observe(since(failedAt, now))
	}
}

// Decided records an approval or rejection that was persisted.
func Decided(fix *v1.FixSuggestion, now time.Time) {
	action, decision := oneOf(fix.Spec.Action, actions), "approved"
	if fix.Status.Phase == v1.PhaseRejected {
		decision = "rejected"
	}
	decisions.WithLabelValues(action, decision).Inc()
	if at := fix.Status.DiagnosedAt; at != nil {
		decisionWait.WithLabelValues(action).Observe(since(at.Time, now))
	}
}

// RemediationFinished records a persisted terminal phase. previous is the phase
// the suggestion was in before.
func RemediationFinished(fix *v1.FixSuggestion, previous string, now time.Time) {
	action, outcome := oneOf(fix.Spec.Action, actions), remediationOutcome(fix, previous)
	remediations.WithLabelValues(action, outcome).Inc()
	if fix.Status.Applied && fix.Status.Approval != nil && fix.Status.Approval.At != nil {
		remediationDuration.WithLabelValues(action, outcome).Observe(since(fix.Status.Approval.At.Time, now))
	}
}

func remediationOutcome(fix *v1.FixSuggestion, previous string) string {
	// Executing is written before the Deployment is patched and Applied after, so
	// a restart in between leaves a change that may or may not have landed.
	touched := fix.Status.Applied || previous == v1.PhaseExecuting
	switch fix.Status.Phase {
	case v1.PhaseRolledBack:
		return outcomeRolledBack
	case v1.PhaseObsolete:
		return outcomeObsolete
	case v1.PhaseResolved:
		if touched {
			return outcomeResolved
		}
		return outcomeNotNeeded
	}
	if touched {
		return outcomeFailed
	}
	return outcomeRefused
}

// Diagnosed records one attempt.
func Diagnosed(provider, model string, result ai.Diagnosis) {
	diagnoses.WithLabelValues(provider, model, result.Outcome).Inc()
	if result.Outcome == ai.OutcomeSkipped {
		return
	}
	diagnosisDuration.WithLabelValues(provider, model).Observe(result.Latency.Seconds())
	diagnosisTokens.WithLabelValues(provider, model, "input").Add(float64(result.InputTokens))
	diagnosisTokens.WithLabelValues(provider, model, "output").Add(float64(result.OutputTokens))
}

// since is never negative: the start may come from another machine's clock.
func since(start, now time.Time) float64 {
	return max(now.Sub(start).Seconds(), 0)
}

// oneOf keeps a label within its known values; the last one is the fallback.
func oneOf(value string, known []string) string {
	for _, k := range known {
		if value == k {
			return value
		}
	}
	return known[len(known)-1]
}

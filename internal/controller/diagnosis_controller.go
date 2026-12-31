package controller

import (
	"context"
	"time"

	"ai-operator/ai"
	v1 "ai-operator/api/v1"
	"ai-operator/internal/metrics"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	diagnosisTimeout    = 15 * time.Second
	diagnosisRetryDelay = 30 * time.Second
)

// RootCauseModel explains a crash from its evidence.
type RootCauseModel interface {
	Diagnose(context.Context, ai.Input) ai.Diagnosis
}

// DiagnosisReconciler adds a model's explanation to containers that crash or
// cannot be started, where the failure code does not say why. It writes only
// status.diagnosis, which no other controller reads.
type DiagnosisReconciler struct {
	client.Client
	// Live is an uncached reader. A lagging cache would otherwise show a
	// suggestion as undiagnosed right after it was, and pay for a second call.
	Live      client.Reader
	Collector EvidenceCollector
	Model     RootCauseModel
	Provider  string
	ModelName string
	// Now defaults to time.Now.
	Now func() time.Time
}

func (r *DiagnosisReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}
	var fix *v1.FixSuggestion
	for _, reader := range []client.Reader{r.Client, r.Live} {
		fix = &v1.FixSuggestion{}
		if err := reader.Get(ctx, req.NamespacedName, fix); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		if !wantsDiagnosis(fix) {
			return ctrl.Result{}, nil
		}
		if d := fix.Status.Diagnosis; d != nil && d.At != nil {
			if wait := d.At.Add(diagnosisRetryDelay).Sub(now); wait > 0 {
				return ctrl.Result{RequeueAfter: wait}, nil
			}
		}
	}

	result, err := r.diagnose(ctx, fix)
	if err != nil {
		return ctrl.Result{}, err
	}
	// Counted before the patch: the call was made and paid for either way.
	metrics.Diagnosed(r.Provider, r.ModelName, result)
	base := fix.DeepCopy()
	previous := fix.Status.Diagnosis
	if previous == nil {
		previous = &v1.Diagnosis{}
	}
	at := metav1.NewTime(now)
	fix.Status.Diagnosis = &v1.Diagnosis{
		Outcome: result.Outcome, RootCause: result.RootCause,
		Summary: result.Summary, NextCheck: result.NextCheck,
		Quotes: result.Quotes, UnverifiedQuotes: int32(result.UnverifiedQuotes), Message: result.Message,
		Provider: r.Provider, Model: r.ModelName,
		Attempts:      previous.Attempts + 1,
		InputTokens:   previous.InputTokens + result.InputTokens,
		OutputTokens:  previous.OutputTokens + result.OutputTokens,
		LatencyMillis: previous.LatencyMillis + result.Latency.Milliseconds(),
		At:            &at,
	}
	ctrl.LoggerFrom(ctx).Info("model diagnosis", "outcome", result.Outcome, "rootCause", result.RootCause,
		"cause", result.Message, "attempt", fix.Status.Diagnosis.Attempts, "latency", result.Latency.String())
	// No optimistic lock: this controller is the only writer of the one field in
	// the patch, and a conflict would throw away a call that was already paid for.
	if err := r.Status().Patch(ctx, fix, client.MergeFrom(base)); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if fix.Status.Diagnosis.Final() {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{RequeueAfter: diagnosisRetryDelay}, nil
}

func wantsDiagnosis(fix *v1.FixSuggestion) bool {
	return fix.DeletionTimestamp.IsZero() && fix.Labels[ManagedByLabel] == ManagedByValue &&
		fix.Status.Phase == v1.PhaseProposed &&
		(fix.Spec.FailureFamily == "crash" || fix.Spec.FailureReason == "RunContainerError") &&
		fix.Spec.ContainerName != "" && !fix.Status.Diagnosis.Final()
}

func (r *DiagnosisReconciler) diagnose(ctx context.Context, fix *v1.FixSuggestion) (ai.Diagnosis, error) {
	pod := &corev1.Pod{}
	err := r.Get(ctx, client.ObjectKey{Namespace: fix.Spec.PodNamespace, Name: fix.Spec.PodName}, pod)
	if apierrors.IsNotFound(err) || (err == nil && string(pod.UID) != fix.Spec.PodUID) {
		return ai.Diagnosis{Outcome: ai.OutcomeSkipped, Message: "the diagnosed Pod no longer exists"}, nil
	}
	if err != nil {
		return ai.Diagnosis{}, err
	}
	collectCtx, cancelCollect := context.WithTimeout(ctx, 10*time.Second)
	defer cancelCollect()
	evidence := r.Collector.Collect(collectCtx, pod, fix.Spec.ContainerName)
	modelCtx, cancelModel := context.WithTimeout(ctx, diagnosisTimeout)
	defer cancelModel()
	return r.Model.Diagnose(modelCtx, ai.Input{
		Reason: fix.Spec.FailureReason, Events: evidence.Events, Logs: evidence.Logs,
		InitContainer: isInitContainer(pod, fix.Spec.ContainerName),
	}), nil
}

func isInitContainer(pod *corev1.Pod, name string) bool {
	for _, c := range pod.Spec.InitContainers {
		if c.Name == name {
			return true
		}
	}
	return false
}

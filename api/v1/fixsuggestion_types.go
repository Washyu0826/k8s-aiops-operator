package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type FixSuggestionSpec struct {
	Problem       string `json:"problem"`
	Reason        string `json:"reason"`
	Suggestion    string `json:"suggestion"`
	Action        string `json:"action"`
	PodName       string `json:"podName"`
	PodNamespace  string `json:"podNamespace"`
	PodUID        string `json:"podUID,omitempty"`
	ContainerName string `json:"containerName,omitempty"`
	// FailureReason is the machine-readable failure code from detection (e.g.
	// ImagePullFailure). Reason is human-readable prose and must not be matched.
	FailureReason string `json:"failureReason,omitempty"`
	// FailureFamily groups failure codes that are the same fault seen at
	// different moments (e.g. Error and CrashLoopBackOff are both "crash").
	FailureFamily string `json:"failureFamily,omitempty"`
	// Workload is the incident's identity: the nearest controller of the Pod
	// and its template revision. PodName/PodUID only name the Pod whose
	// evidence was collected.
	Workload    WorkloadRef `json:"workload,omitempty"`
	Fingerprint string      `json:"fingerprint,omitempty"`
	// CausedBy names an earlier suggestion whose approved change preceded this
	// failure on the same workload.
	CausedBy string `json:"causedBy,omitempty"`
	// Memory is the container's memory at diagnosis. It is set only when every
	// increase_memory precondition held, and is the baseline an approved limit
	// is bounded against.
	Memory   *MemoryResources `json:"memory,omitempty"`
	Evidence []string         `json:"evidence,omitempty"`
}

// MemoryResources holds Kubernetes quantity strings; Request is empty when the
// container template sets none.
type MemoryResources struct {
	Limit   string `json:"limit,omitempty"`
	Request string `json:"request,omitempty"`
}

// WorkloadRef identifies the controller that owns the failing Pods. Kind is
// "Pod" for bare Pods. Revision is pod-template-hash for Deployments and
// controller-revision-hash for StatefulSets/DaemonSets, empty otherwise.
type WorkloadRef struct {
	Kind     string `json:"kind,omitempty"`
	Name     string `json:"name,omitempty"`
	UID      string `json:"uid,omitempty"`
	Revision string `json:"revision,omitempty"`
}

// AffectedPod records one Pod observed with the incident's failure.
type AffectedPod struct {
	Name     string       `json:"name"`
	UID      string       `json:"uid"`
	Restarts int32        `json:"restarts,omitempty"`
	LastSeen *metav1.Time `json:"lastSeen,omitempty"`
}

// Phase values form the fault-handling state machine. Only Proposed suggestions
// can be Approved or Rejected; only Approved/Executing suggestions execute a
// change; only Executing/Verifying suggestions observe rollout health.
// Resolved, Failed, Rejected, and Obsolete are terminal: no controller acts on
// them again. Obsolete means there is nothing left to judge: the workload is
// gone, or someone else replaced the approved value before it was verified.
// Neither says that the fault was fixed.
const (
	PhaseProposed  = "Proposed"
	PhaseApproved  = "Approved"
	PhaseRejected  = "Rejected"
	PhaseExecuting = "Executing"
	PhaseVerifying = "Verifying"
	PhaseResolved  = "Resolved"
	PhaseFailed    = "Failed"
	PhaseObsolete  = "Obsolete"
	// PhaseRolledBack means verification failed and the operator restored the
	// values it had changed, because nobody else changed the Deployment since.
	PhaseRolledBack = "RolledBack"
)

func IsTerminalPhase(phase string) bool {
	switch phase {
	case PhaseResolved, PhaseFailed, PhaseRejected, PhaseObsolete, PhaseRolledBack:
		return true
	}
	return false
}

// ApprovalInfo records the human decision that authorizes a remediation
// action, including the exact parameter (e.g. the verified image reference)
// the operator is allowed to apply. The operator never invents this value.
type ApprovalInfo struct {
	Image string `json:"image,omitempty"`
	// Memory is the approved limit and the request scaled from it, both fixed
	// at approval time so execution applies exactly what was reviewed.
	Memory *MemoryResources `json:"memory,omitempty"`
	By     string           `json:"by,omitempty"`
	At     *metav1.Time     `json:"at,omitempty"`
}

// RemediationTarget is the workload resolved (once, at execution time) as the
// owner to mutate. Generation is the one the change is based on while the
// suggestion is Executing, and the one the change produced from then on. A
// closed suggestion with a target but without Applied stopped in between: the
// change may have been made.
// Previous* hold the values the change replaced, so a rollback restores
// exactly those and nothing else.
type RemediationTarget struct {
	Kind       string `json:"kind,omitempty"`
	Name       string `json:"name,omitempty"`
	Namespace  string `json:"namespace,omitempty"`
	UID        string `json:"uid,omitempty"`
	Generation int64  `json:"generation,omitempty"`
	Container  string `json:"container,omitempty"`

	PreviousImage  string           `json:"previousImage,omitempty"`
	PreviousMemory *MemoryResources `json:"previousMemory,omitempty"`
}

// MaxDiagnosisAttempts bounds model calls per suggestion.
const MaxDiagnosisAttempts = 2

// Diagnosis is a model's explanation of a crash. It informs the reviewer and
// nothing else: no controller reads it to choose, authorize or run an action,
// which is why it lives in status and not next to spec.action.
type Diagnosis struct {
	// Outcome is Answered, Undetermined, Rejected, Failed or Skipped. RootCause,
	// Summary, NextCheck and Quotes are set only for Answered.
	Outcome   string `json:"outcome"`
	RootCause string `json:"rootCause,omitempty"`
	Summary   string `json:"summary,omitempty"`
	NextCheck string `json:"nextCheck,omitempty"`
	// Quotes are redacted excerpts of the Pod's events and logs that the model
	// cited and the operator found there.
	Quotes           []string `json:"quotes,omitempty"`
	UnverifiedQuotes int32    `json:"unverifiedQuotes,omitempty"`
	Message          string   `json:"message,omitempty"`
	Provider         string   `json:"provider,omitempty"`
	Model            string   `json:"model,omitempty"`
	// Attempts, tokens and latency are totals over all attempts.
	Attempts      int32        `json:"attempts,omitempty"`
	InputTokens   int64        `json:"inputTokens,omitempty"`
	OutputTokens  int64        `json:"outputTokens,omitempty"`
	LatencyMillis int64        `json:"latencyMillis,omitempty"`
	At            *metav1.Time `json:"at,omitempty"`
}

// Final reports whether no further attempt will be made.
func (d *Diagnosis) Final() bool {
	return d != nil && (d.Outcome == "Answered" || d.Outcome == "Undetermined" || d.Attempts >= MaxDiagnosisAttempts)
}

type FixSuggestionStatus struct {
	Applied            bool               `json:"applied"`
	AppliedAt          *metav1.Time       `json:"appliedAt,omitempty"`
	Message            string             `json:"message,omitempty"`
	Phase              string             `json:"phase,omitempty"`
	ObservedGeneration int64              `json:"observedGeneration,omitempty"`
	DiagnosedAt        *metav1.Time       `json:"diagnosedAt,omitempty"`
	Conditions         []metav1.Condition `json:"conditions,omitempty"`
	RejectedReason     string             `json:"rejectedReason,omitempty"`
	Approval           *ApprovalInfo      `json:"approval,omitempty"`
	Target             *RemediationTarget `json:"target,omitempty"`
	Diagnosis          *Diagnosis         `json:"diagnosis,omitempty"`
	VerifyDeadline     *metav1.Time       `json:"verifyDeadline,omitempty"`
	// RolloutReadyAt starts the post-rollout observation window for actions
	// that need one (increase_memory waits for no new OOMKilled).
	RolloutReadyAt *metav1.Time `json:"rolloutReadyAt,omitempty"`
	ExecutedAt     *metav1.Time `json:"executedAt,omitempty"`
	// CompletedAt is when the suggestion reached a terminal phase; recurrences
	// within the cooldown after it are merged instead of opening a new one.
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
	// Occurrences counts distinct Pods ever observed with this failure;
	// AffectedPods keeps only the most recent ones.
	Occurrences  int32         `json:"occurrences,omitempty"`
	AffectedPods []AffectedPod `json:"affectedPods,omitempty"`
	LastSeen     *metav1.Time  `json:"lastSeen,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

type FixSuggestion struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   FixSuggestionSpec   `json:"spec,omitempty"`
	Status FixSuggestionStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

type FixSuggestionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []FixSuggestion `json:"items"`
}

func init() {
	SchemeBuilder.Register(&FixSuggestion{}, &FixSuggestionList{})
}

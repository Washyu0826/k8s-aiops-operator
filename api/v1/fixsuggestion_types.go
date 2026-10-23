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
	CausedBy string   `json:"causedBy,omitempty"`
	Source   string   `json:"source,omitempty"`
	Evidence []string `json:"evidence,omitempty"`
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
// them again. Obsolete means the workload itself is gone, which is not the
// same as the fault having been fixed.
const (
	PhaseProposed  = "Proposed"
	PhaseApproved  = "Approved"
	PhaseRejected  = "Rejected"
	PhaseExecuting = "Executing"
	PhaseVerifying = "Verifying"
	PhaseResolved  = "Resolved"
	PhaseFailed    = "Failed"
	PhaseObsolete  = "Obsolete"
)

func IsTerminalPhase(phase string) bool {
	switch phase {
	case PhaseResolved, PhaseFailed, PhaseRejected, PhaseObsolete:
		return true
	}
	return false
}

// ApprovalInfo records the human decision that authorizes a remediation
// action, including the exact parameter (e.g. the verified image reference)
// the operator is allowed to apply. The operator never invents this value.
type ApprovalInfo struct {
	Image string       `json:"image,omitempty"`
	By    string       `json:"by,omitempty"`
	At    *metav1.Time `json:"at,omitempty"`
}

// RemediationTarget is the workload resolved (once, at execution time) as the
// owner to mutate, plus the generation observed immediately before the
// mutation so rollout verification knows what "done" means.
type RemediationTarget struct {
	Kind       string `json:"kind,omitempty"`
	Name       string `json:"name,omitempty"`
	Namespace  string `json:"namespace,omitempty"`
	UID        string `json:"uid,omitempty"`
	Generation int64  `json:"generation,omitempty"`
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
	VerifyDeadline     *metav1.Time       `json:"verifyDeadline,omitempty"`
	ExecutedAt         *metav1.Time       `json:"executedAt,omitempty"`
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

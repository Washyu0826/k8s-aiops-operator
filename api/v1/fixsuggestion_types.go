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
	FailureReason string   `json:"failureReason,omitempty"`
	Fingerprint   string   `json:"fingerprint,omitempty"`
	Source        string   `json:"source,omitempty"`
	Evidence      []string `json:"evidence,omitempty"`
}

// Phase values form the fault-handling state machine. Only Proposed suggestions
// can be Approved or Rejected; only Approved/Executing suggestions execute a
// change; only Executing/Verifying suggestions observe rollout health.
// Resolved, Failed, and Rejected are terminal: no controller acts on them again.
const (
	PhaseProposed  = "Proposed"
	PhaseApproved  = "Approved"
	PhaseRejected  = "Rejected"
	PhaseExecuting = "Executing"
	PhaseVerifying = "Verifying"
	PhaseResolved  = "Resolved"
	PhaseFailed    = "Failed"
)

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

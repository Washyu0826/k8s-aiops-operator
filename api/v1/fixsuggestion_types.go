package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type FixSuggestionSpec struct {
	Problem       string   `json:"problem"`
	Reason        string   `json:"reason"`
	Suggestion    string   `json:"suggestion"`
	Action        string   `json:"action"`
	PodName       string   `json:"podName"`
	PodNamespace  string   `json:"podNamespace"`
	PodUID        string   `json:"podUID,omitempty"`
	ContainerName string   `json:"containerName,omitempty"`
	Fingerprint   string   `json:"fingerprint,omitempty"`
	Source        string   `json:"source,omitempty"`
	Evidence      []string `json:"evidence,omitempty"`
}

type FixSuggestionStatus struct {
	Applied            bool               `json:"applied"`
	AppliedAt          *metav1.Time       `json:"appliedAt,omitempty"`
	Message            string             `json:"message,omitempty"`
	Phase              string             `json:"phase,omitempty"`
	ObservedGeneration int64              `json:"observedGeneration,omitempty"`
	DiagnosedAt        *metav1.Time       `json:"diagnosedAt,omitempty"`
	Conditions         []metav1.Condition `json:"conditions,omitempty"`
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

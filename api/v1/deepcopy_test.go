package v1

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestDeepCopyDoesNotMutateCachedObjects(t *testing.T) {
	now := metav1.Now()
	original := &FixSuggestionList{Items: []FixSuggestion{{
		ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"owner": "original"}},
		Spec:       FixSuggestionSpec{Evidence: []string{"original"}},
		Status: FixSuggestionStatus{
			AppliedAt: &now, DiagnosedAt: now.DeepCopy(),
			Conditions: []metav1.Condition{{Message: "original"}},
		},
	}}}
	copy := original.DeepCopyObject().(*FixSuggestionList)
	copy.Items[0].Labels["owner"] = "changed"
	copy.Items[0].Spec.Evidence[0] = "changed"
	copy.Items[0].Status.Conditions[0].Message = "changed"
	copy.Items[0].Status.AppliedAt.Time = now.Add(time.Hour)
	copy.Items[0].Status.DiagnosedAt.Time = now.Add(time.Hour)
	item := original.Items[0]
	if item.Labels["owner"] != "original" || item.Spec.Evidence[0] != "original" || item.Status.Conditions[0].Message != "original" || !item.Status.AppliedAt.Equal(&now) || !item.Status.DiagnosedAt.Equal(&now) {
		t.Fatal("deep copy shares mutable state with the original")
	}
}

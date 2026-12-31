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
			Approval:   &ApprovalInfo{Image: "original", At: now.DeepCopy()},
			Target:     &RemediationTarget{Name: "original"},
		},
	}}}
	copy := original.DeepCopyObject().(*FixSuggestionList)
	copy.Items[0].Labels["owner"] = "changed"
	copy.Items[0].Spec.Evidence[0] = "changed"
	copy.Items[0].Status.Conditions[0].Message = "changed"
	copy.Items[0].Status.AppliedAt.Time = now.Add(time.Hour)
	copy.Items[0].Status.DiagnosedAt.Time = now.Add(time.Hour)
	copy.Items[0].Status.Approval.Image = "changed"
	copy.Items[0].Status.Approval.At.Time = now.Add(time.Hour)
	copy.Items[0].Status.Target.Name = "changed"
	item := original.Items[0]
	if item.Labels["owner"] != "original" || item.Spec.Evidence[0] != "original" || item.Status.Conditions[0].Message != "original" || !item.Status.AppliedAt.Equal(&now) || !item.Status.DiagnosedAt.Equal(&now) {
		t.Fatal("deep copy shares mutable state with the original")
	}
	if item.Status.Approval.Image != "original" || !item.Status.Approval.At.Equal(&now) || item.Status.Target.Name != "original" {
		t.Fatal("deep copy shares mutable state with the original approval/target")
	}
}

func TestDeepCopyIsolatesAffectedPods(t *testing.T) {
	now := metav1.Now()
	original := &FixSuggestion{Status: FixSuggestionStatus{
		CompletedAt:  now.DeepCopy(),
		LastSeen:     now.DeepCopy(),
		AffectedPods: []AffectedPod{{Name: "original", LastSeen: now.DeepCopy()}},
	}}
	copy := original.DeepCopy()
	copy.Status.AffectedPods[0].Name = "changed"
	copy.Status.AffectedPods[0].LastSeen.Time = now.Add(time.Hour)
	copy.Status.CompletedAt.Time = now.Add(time.Hour)
	copy.Status.LastSeen.Time = now.Add(time.Hour)
	pod := original.Status.AffectedPods[0]
	if pod.Name != "original" || !pod.LastSeen.Equal(&now) || !original.Status.CompletedAt.Equal(&now) || !original.Status.LastSeen.Equal(&now) {
		t.Fatal("deep copy shares affected-pod state with the original")
	}
}

func TestDeepCopyIsolatesMemoryResources(t *testing.T) {
	now := metav1.Now()
	original := &FixSuggestion{
		Spec: FixSuggestionSpec{Memory: &MemoryResources{Limit: "32Mi"}},
		Status: FixSuggestionStatus{
			RolloutReadyAt: now.DeepCopy(),
			Approval:       &ApprovalInfo{Memory: &MemoryResources{Limit: "48Mi"}},
			Target:         &RemediationTarget{PreviousMemory: &MemoryResources{Limit: "32Mi"}},
		},
	}
	copy := original.DeepCopy()
	copy.Spec.Memory.Limit = "changed"
	copy.Status.Approval.Memory.Limit = "changed"
	copy.Status.Target.PreviousMemory.Limit = "changed"
	copy.Status.RolloutReadyAt.Time = now.Add(time.Hour)
	if original.Spec.Memory.Limit != "32Mi" || original.Status.Approval.Memory.Limit != "48Mi" ||
		original.Status.Target.PreviousMemory.Limit != "32Mi" || !original.Status.RolloutReadyAt.Equal(&now) {
		t.Fatal("deep copy shares memory state with the original")
	}
}

func TestDeepCopyIsolatesDiagnosis(t *testing.T) {
	now := metav1.Now()
	original := &FixSuggestion{Status: FixSuggestionStatus{Diagnosis: &Diagnosis{
		RootCause: "original", Quotes: []string{"original"}, At: now.DeepCopy(),
	}}}
	copy := original.DeepCopy()
	copy.Status.Diagnosis.RootCause = "changed"
	copy.Status.Diagnosis.Quotes[0] = "changed"
	copy.Status.Diagnosis.At.Time = now.Add(time.Hour)
	d := original.Status.Diagnosis
	if d.RootCause != "original" || d.Quotes[0] != "original" || !d.At.Equal(&now) {
		t.Fatal("deep copy shares the diagnosis with the original")
	}
}

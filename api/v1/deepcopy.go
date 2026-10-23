package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func (in *FixSuggestion) DeepCopyInto(out *FixSuggestion) {
	*out = *in
	in.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	if in.Spec.Evidence != nil {
		out.Spec.Evidence = append([]string{}, in.Spec.Evidence...)
	}
	out.Status.AppliedAt = in.Status.AppliedAt.DeepCopy()
	out.Status.DiagnosedAt = in.Status.DiagnosedAt.DeepCopy()
	out.Status.VerifyDeadline = in.Status.VerifyDeadline.DeepCopy()
	out.Status.ExecutedAt = in.Status.ExecutedAt.DeepCopy()
	out.Status.CompletedAt = in.Status.CompletedAt.DeepCopy()
	out.Status.LastSeen = in.Status.LastSeen.DeepCopy()
	if in.Status.AffectedPods != nil {
		out.Status.AffectedPods = make([]AffectedPod, len(in.Status.AffectedPods))
		for i, pod := range in.Status.AffectedPods {
			pod.LastSeen = in.Status.AffectedPods[i].LastSeen.DeepCopy()
			out.Status.AffectedPods[i] = pod
		}
	}
	if in.Status.Conditions != nil {
		out.Status.Conditions = append([]metav1.Condition{}, in.Status.Conditions...)
	}
	if in.Status.Approval != nil {
		approval := *in.Status.Approval
		approval.At = in.Status.Approval.At.DeepCopy()
		out.Status.Approval = &approval
	}
	if in.Status.Target != nil {
		target := *in.Status.Target
		out.Status.Target = &target
	}
}

func (in *FixSuggestion) DeepCopy() *FixSuggestion {
	if in == nil {
		return nil
	}
	out := new(FixSuggestion)
	in.DeepCopyInto(out)
	return out
}

func (in *FixSuggestion) DeepCopyObject() runtime.Object {
	if copy := in.DeepCopy(); copy != nil {
		return copy
	}
	return nil
}

func (in *FixSuggestionList) DeepCopyInto(out *FixSuggestionList) {
	*out = *in
	in.ListMeta.DeepCopyInto(&out.ListMeta)
	if in.Items != nil {
		out.Items = make([]FixSuggestion, len(in.Items))
		for i := range in.Items {
			in.Items[i].DeepCopyInto(&out.Items[i])
		}
	}
}

func (in *FixSuggestionList) DeepCopy() *FixSuggestionList {
	if in == nil {
		return nil
	}
	out := new(FixSuggestionList)
	in.DeepCopyInto(out)
	return out
}

func (in *FixSuggestionList) DeepCopyObject() runtime.Object {
	if copy := in.DeepCopy(); copy != nil {
		return copy
	}
	return nil
}

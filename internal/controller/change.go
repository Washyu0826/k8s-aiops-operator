package controller

import (
	"context"
	"encoding/json"

	v1 "ai-operator/api/v1"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ChangeAnnotation marks a Deployment with the last change the operator made
// to it. The Deployment and the suggestion are two objects, so the operator can
// always die between changing one and recording it on the other. The mark is
// part of the same write as the change, so after a restart the Deployment
// itself says whether the change was made and whose it was.
const ChangeAnnotation = "ai-operator.io/last-change"

const (
	stepApplied    = "applied"
	stepRolledBack = "rolled-back"
)

type change struct {
	Suggestion string    `json:"suggestion"`
	UID        types.UID `json:"uid"`
	Step       string    `json:"step"`
	// Generation is the Deployment's generation right after this write. The
	// write carries a resourceVersion, so it only succeeds on the object it was
	// computed from and advances its generation by exactly one.
	Generation int64       `json:"generation"`
	At         metav1.Time `json:"at"`
	Reason     string      `json:"reason,omitempty"`
}

// mark adds the change to deployment, to be sent together with it.
func (c change) mark(deployment *appsv1.Deployment) error {
	c.Generation = deployment.Generation + 1
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if deployment.Annotations == nil {
		deployment.Annotations = map[string]string{}
	}
	deployment.Annotations[ChangeAnnotation] = string(raw)
	return nil
}

func (c *change) unmarshal(text string) error { return json.Unmarshal([]byte(text), c) }

// changeBy returns the mark fix left on deployment, or nil. Anything else in
// the annotation, including text that is not a mark, belongs to someone else.
func changeBy(fix *v1.FixSuggestion, deployment *appsv1.Deployment) *change {
	var c change
	if err := c.unmarshal(deployment.Annotations[ChangeAnnotation]); err != nil {
		return nil
	}
	if c.Suggestion != fix.Name || c.UID != fix.UID {
		return nil
	}
	return &c
}

// onDiagnosedRevision reports whether the Deployment still has the Pod template
// that failed. An approval is for that revision: a template somebody has
// changed since may have a different fault, or none, and gets its own
// suggestion if it fails. The comparison is the one the Deployment controller
// uses to find the ReplicaSet of a template.
func onDiagnosedRevision(ctx context.Context, c, live client.Reader, deployment *appsv1.Deployment, revision string) (bool, error) {
	if revision == "" {
		return true, nil // recorded before suggestions carried a revision
	}
	replicaSets := replicaSetMetadataList()
	if err := c.List(ctx, replicaSets, client.InNamespace(deployment.Namespace),
		client.MatchingLabels{appsv1.DefaultDeploymentUniqueLabelKey: revision}); err != nil {
		return false, err
	}
	for _, known := range replicaSets.Items {
		if owner := metav1.GetControllerOf(&known); owner == nil || owner.UID != deployment.UID {
			continue
		}
		rs := &appsv1.ReplicaSet{}
		if err := live.Get(ctx, client.ObjectKeyFromObject(&known), rs); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		template := rs.Spec.Template.DeepCopy()
		delete(template.Labels, appsv1.DefaultDeploymentUniqueLabelKey)
		return equality.Semantic.DeepEqual(*template, deployment.Spec.Template), nil
	}
	return false, nil
}

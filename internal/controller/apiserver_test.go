package controller

import (
	"context"
	"fmt"
	"os"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// The explorer is only as good as its simulated API server, and the rollback
// rule rests on how a real one counts generations. This test sends the same
// writes to both and compares every answer.
func TestSimulationMatchesARealAPIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("needs kube-apiserver and etcd; set KUBEBUILDER_ASSETS (setup-envtest)")
	}
	environment := &envtest.Environment{}
	config, err := environment.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := environment.Stop(); err != nil {
			t.Log("stopping the API server:", err)
		}
	})
	real, err := client.New(config, client.Options{})
	if err != nil {
		t.Fatal(err)
	}

	labels := map[string]string{"app": "web"}
	template := func() *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: simNamespace},
			Spec: appsv1.DeploymentSpec{
				Replicas: int32Ptr(1), Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: labels},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: oldImage}}},
				},
			},
		}
	}
	image := func(name string) func(*appsv1.Deployment) {
		return func(d *appsv1.Deployment) { d.Spec.Template.Spec.Containers[0].Image = name }
	}
	mark := func(d *appsv1.Deployment) {
		if err := (change{Suggestion: "fix", Step: stepApplied}).mark(d); err != nil {
			t.Fatal(err)
		}
	}
	writes := []struct {
		name  string
		stale bool // based on the version before the last write
		edit  func(*appsv1.Deployment)
	}{
		{name: "nothing changes", edit: func(*appsv1.Deployment) {}},
		{name: "image", edit: image(brokenImage)},
		{name: "image and mark in one write", edit: func(d *appsv1.Deployment) { image(goodImage)(d); mark(d) }},
		{name: "stale image", stale: true, edit: image(humanImage)},
		{name: "replicas", edit: func(d *appsv1.Deployment) { d.Spec.Replicas = int32Ptr(2) }},
		{name: "annotation only", edit: func(d *appsv1.Deployment) { d.Annotations["team"] = "a" }},
		{name: "label only", edit: func(d *appsv1.Deployment) { d.Labels = map[string]string{"team": "a"} }},
	}

	type cluster struct {
		create, update func(*appsv1.Deployment) error
		get            func() *appsv1.Deployment
	}
	ctx := context.Background()
	key := client.ObjectKey{Namespace: simNamespace, Name: "web"}
	simulated := &apiServer{}
	play := func(c cluster) (answers []string) {
		if err := c.create(template()); err != nil {
			t.Fatal(err)
		}
		previous := c.get()
		for _, write := range writes {
			current := c.get()
			d := current.DeepCopy()
			if write.stale {
				d = previous.DeepCopy()
			}
			write.edit(d)
			err := c.update(d)
			if err != nil && !apierrors.IsConflict(err) {
				t.Fatalf("%s: %v", write.name, err)
			}
			after := c.get()
			answer := fmt.Sprintf("%s: conflict=%t generation %d", write.name, err != nil, after.Generation)
			if made := after.Annotations[ChangeAnnotation]; write.name == "image and mark in one write" {
				var expected change
				if expected.unmarshal(made) != nil || expected.Generation != after.Generation {
					answer += fmt.Sprintf(" but the mark says %d", expected.Generation)
				}
			}
			answers = append(answers, answer)
			previous = current
		}
		return answers
	}
	want := play(cluster{
		create: func(d *appsv1.Deployment) error { return real.Create(ctx, d) },
		update: func(d *appsv1.Deployment) error { return real.Update(ctx, d) },
		get: func() *appsv1.Deployment {
			d := &appsv1.Deployment{}
			if err := real.Get(ctx, key, d); err != nil {
				t.Fatal(err)
			}
			return d
		},
	})
	got := play(cluster{
		create: func(d *appsv1.Deployment) error { return simulated.create(d) },
		update: simulated.updateDeployment,
		get: func() *appsv1.Deployment {
			return simulated.get(simulated.head(), "Deployment", key).DeepCopyObject().(*appsv1.Deployment)
		},
	})
	for i := range want {
		t.Log(want[i])
		if got[i] != want[i] {
			t.Errorf("real API server: %s; simulation: %s", want[i], got[i])
		}
	}
}

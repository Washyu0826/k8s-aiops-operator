package controller

import (
	"context"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	toolscache "k8s.io/client-go/tools/cache"
)

// The cache drops most of a Pod. Whatever the operator concludes from the rest
// has to be what it would conclude from all of it.
func TestTrimmedPodLeadsToTheSameConclusions(t *testing.T) {
	memory := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("16Mi")},
		Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("32Mi")},
	}
	whole := func(change func(*corev1.Pod)) *corev1.Pod {
		pod := oomPod("web-abc-1", "pod-1", metav1.Now().Time)
		pod.Annotations = map[string]string{"checksum/config": "abc"}
		pod.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "kubelet"}}
		pod.Spec = corev1.PodSpec{
			NodeName: "node-1", ServiceAccountName: "web", Volumes: []corev1.Volume{{Name: "config"}},
			InitContainers: []corev1.Container{{Name: "migrate", Image: "migrate:1", Resources: memory}},
			Containers: []corev1.Container{{
				Name: "app", Image: "app:1", Resources: memory, Env: []corev1.EnvVar{{Name: "A", Value: "b"}}, Command: []string{"serve"},
			}},
		}
		change(pod)
		return pod
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}, Status: corev1.NodeStatus{
		Conditions: []corev1.NodeCondition{{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionFalse}},
	}}
	c := testClient(t, node, replicaSetFixture("default", "web-abc", "web", "deploy-1"))
	for name, change := range map[string]func(*corev1.Pod){
		"out of memory": func(*corev1.Pod) {},
		"crash loop":    func(pod *corev1.Pod) { pod.Status.ContainerStatuses[0].State = waiting("CrashLoopBackOff") },
		"bad image":     func(pod *corev1.Pod) { pod.Status.ContainerStatuses[0].State = waiting("ErrImagePull") },
		"init container": func(pod *corev1.Pod) {
			pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "migrate", State: waiting("CrashLoopBackOff"), RestartCount: 3}}
		},
		"evicted": func(pod *corev1.Pod) {
			pod.Status = corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"}
		},
		"no node": func(pod *corev1.Pod) {
			pod.Spec.NodeName = ""
			pod.Status = corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{
				Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable",
			}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			conclusions := func(pod *corev1.Pod) []any {
				failures := DetectFailures(pod)
				if len(failures) == 0 {
					t.Fatal("the case shows no failure")
				}
				out := []any{failures, isInitContainer(pod, "migrate")}
				workload, err := resolveWorkload(context.Background(), c, pod)
				out = append(out, workload, err)
				for _, failure := range failures {
					baseline, why, err := memoryBaseline(context.Background(), c, pod, failure.Container)
					out = append(out, baseline, why, err, containerRestarts(pod, failure.Container), terminatedAt(pod, failure.Container),
						hasPreviousContainer(pod, failure.Container))
				}
				return out
			}
			pod := whole(change)
			trimmed, err := trimPod(pod.DeepCopy())
			if err != nil {
				t.Fatal(err)
			}
			if got, want := conclusions(trimmed.(*corev1.Pod)), conclusions(pod); !reflect.DeepEqual(got, want) {
				t.Errorf("from the trimmed Pod: %v\nfrom the whole Pod:   %v", got, want)
			}
			if size, before := trimmed.(*corev1.Pod).Size(), pod.Size(); size >= before {
				t.Errorf("nothing was trimmed: %d of %d bytes left", size, before)
			}
		})
	}
	// The informer also passes markers for objects whose deletion it missed.
	marker := toolscache.DeletedFinalStateUnknown{Key: "default/web"}
	if got, err := trimPod(marker); err != nil || got != any(marker) {
		t.Errorf("got %v, %v", got, err)
	}
}

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"time"

	v1 "ai-operator/api/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// This file is a small simulated cluster: an API server that remembers every
// revision, and the Deployment controller and kubelet behavior the operator
// depends on. Unlike the fake client it can serve any past state, which is
// what a lagging informer cache does, and one run takes milliseconds, so the
// explorer can try every fault at every API call.

// apiServer stores every write as a new revision, like etcd. The state at any
// revision can be read back.
type apiServer struct {
	log   []revision
	clock time.Time
	uids  int
}

type revision struct {
	kind string
	key  client.ObjectKey
	obj  client.Object // nil records a deletion
}

func kindOf(obj runtime.Object) string { return reflect.TypeOf(obj).Elem().Name() }

func (s *apiServer) head() int { return len(s.log) }

func (s *apiServer) get(at int, kind string, key client.ObjectKey) client.Object {
	for i := at - 1; i >= 0; i-- {
		if s.log[i].kind == kind && s.log[i].key == key {
			return s.log[i].obj
		}
	}
	return nil
}

func (s *apiServer) list(at int, kind string) []client.Object {
	seen := map[client.ObjectKey]bool{}
	var out []client.Object
	for i := at - 1; i >= 0; i-- {
		r := s.log[i]
		if r.kind != kind || seen[r.key] {
			continue
		}
		seen[r.key] = true
		if r.obj != nil {
			out = append(out, r.obj)
		}
	}
	slices.SortFunc(out, func(a, b client.Object) int {
		if a.GetName() < b.GetName() {
			return -1
		}
		return 1
	})
	return out
}

func (s *apiServer) put(obj client.Object) {
	stored := obj.DeepCopyObject().(client.Object)
	stored.SetResourceVersion(strconv.Itoa(len(s.log) + 1))
	s.log = append(s.log, revision{kindOf(obj), client.ObjectKeyFromObject(obj), stored})
	obj.SetResourceVersion(stored.GetResourceVersion())
}

func (s *apiServer) create(obj client.Object) error {
	if s.get(s.head(), kindOf(obj), client.ObjectKeyFromObject(obj)) != nil {
		return apierrors.NewAlreadyExists(schema.GroupResource{Resource: kindOf(obj)}, obj.GetName())
	}
	s.uids++
	obj.SetUID(types.UID(fmt.Sprintf("uid-%d", s.uids)))
	obj.SetGeneration(1)
	obj.SetCreationTimestamp(metav1.NewTime(s.clock))
	s.put(obj)
	return nil
}

func (s *apiServer) delete(obj client.Object) {
	s.log = append(s.log, revision{kindOf(obj), client.ObjectKeyFromObject(obj), nil})
}

// checkVersion is the API server's optimistic concurrency check.
func (s *apiServer) checkVersion(kind string, key client.ObjectKey, resourceVersion string) (client.Object, error) {
	resource := schema.GroupResource{Resource: kind}
	live := s.get(s.head(), kind, key)
	if live == nil {
		return nil, apierrors.NewNotFound(resource, key.Name)
	}
	if resourceVersion != "" && resourceVersion != live.GetResourceVersion() {
		return nil, apierrors.NewConflict(resource, key.Name, fmt.Errorf("object was modified"))
	}
	return live, nil
}

// updateDeployment keeps status and advances the generation when the spec or
// the annotations change; TestSimulationMatchesARealAPIServer checks that.
func (s *apiServer) updateDeployment(obj *appsv1.Deployment) error {
	found, err := s.checkVersion("Deployment", client.ObjectKeyFromObject(obj), obj.ResourceVersion)
	if err != nil {
		return err
	}
	live := found.(*appsv1.Deployment)
	obj.Status = *live.Status.DeepCopy()
	obj.Generation = live.Generation
	if !reflect.DeepEqual(obj.Spec, live.Spec) || !sameMap(obj.Annotations, live.Annotations) {
		obj.Generation++
	}
	s.put(obj)
	return nil
}

func sameMap(a, b map[string]string) bool {
	return len(a) == 0 && len(b) == 0 || reflect.DeepEqual(a, b)
}

// patchStatus applies a JSON merge patch to the status subresource.
func (s *apiServer) patchStatus(obj *v1.FixSuggestion, patch client.Patch) error {
	data, err := patch.Data(obj)
	if err != nil {
		return err
	}
	var change struct {
		Metadata struct{ ResourceVersion string }
		Status   map[string]any
	}
	if err := json.Unmarshal(data, &change); err != nil {
		return err
	}
	live, err := s.checkVersion("FixSuggestion", client.ObjectKeyFromObject(obj), change.Metadata.ResourceVersion)
	if err != nil {
		return err
	}
	updated := live.DeepCopyObject().(*v1.FixSuggestion)
	raw, err := json.Marshal(updated.Status)
	if err != nil {
		return err
	}
	status := map[string]any{}
	if err := json.Unmarshal(raw, &status); err != nil {
		return err
	}
	if raw, err = json.Marshal(mergePatch(status, change.Status)); err != nil {
		return err
	}
	updated.Status = v1.FixSuggestionStatus{}
	if err := json.Unmarshal(raw, &updated.Status); err != nil {
		return err
	}
	s.put(updated)
	updated.DeepCopyInto(obj)
	return nil
}

// mergePatch is RFC 7386.
func mergePatch(target, patch map[string]any) map[string]any {
	for key, value := range patch {
		if value == nil {
			delete(target, key)
			continue
		}
		if nested, ok := value.(map[string]any); ok {
			current, _ := target[key].(map[string]any)
			if current == nil {
				current = map[string]any{}
			}
			target[key] = mergePatch(current, nested)
			continue
		}
		target[key] = value
	}
	return target
}

// simClient is the operator's client. Every method passes through call, where
// the explorer injects faults. A method the operator does not use today is
// not implemented and panics, so a new kind of access cannot go untested.
type simClient struct {
	client.Client
	api *apiServer
	// call runs do, or a fault in its place. view is the revision reads of a
	// kind are served from.
	call func(op apiCall, do func() error) error
	view func(kind string) int
	live bool // an uncached reader
}

type apiCall struct {
	verb, kind, name string
}

func (c apiCall) write() bool    { return c.verb != "get" && c.verb != "list" }
func (c apiCall) String() string { return c.verb + " " + c.kind + " " + c.name }

func (c *simClient) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	kind := kindOf(obj)
	metadata, only := obj.(*metav1.PartialObjectMetadata)
	if only {
		kind = metadata.Kind
	}
	c.cacheable(kind, only)
	return c.call(apiCall{"get", kind, key.Name}, func() error {
		found := c.api.get(c.view(kind), kind, key)
		if found == nil {
			return apierrors.NewNotFound(schema.GroupResource{Resource: kind}, key.Name)
		}
		if only {
			*metadata = metadataOf(found)
			return nil
		}
		reflect.ValueOf(obj).Elem().Set(reflect.ValueOf(c.copyOf(found)).Elem())
		return nil
	})
}

func (c *simClient) List(_ context.Context, list client.ObjectList, opts ...client.ListOption) error {
	kind := kindOf(list)
	metadata, only := list.(*metav1.PartialObjectMetadataList)
	if only {
		kind = metadata.Kind
	}
	kind = kind[:len(kind)-len("List")]
	c.cacheable(kind, only)
	options := (&client.ListOptions{}).ApplyOptions(opts)
	return c.call(apiCall{"list", kind, ""}, func() error {
		var items []runtime.Object
		for _, obj := range c.api.list(c.view(kind), kind) {
			if options.LabelSelector != nil && !options.LabelSelector.Matches(labels.Set(obj.GetLabels())) {
				continue
			}
			if only {
				metadata.Items = append(metadata.Items, metadataOf(obj))
				continue
			}
			items = append(items, c.copyOf(obj))
		}
		if only {
			return nil
		}
		return meta.SetList(list, items)
	})
}

func metadataOf(obj client.Object) metav1.PartialObjectMetadata {
	return *meta.AsPartialObjectMetadata(obj.DeepCopyObject().(client.Object))
}

// copyOf is the object as the reader has it: the cache trims Pods.
func (c *simClient) copyOf(obj client.Object) runtime.Object {
	out := obj.DeepCopyObject()
	if !c.live {
		_, _ = trimPod(out)
	}
	return out
}

// cacheable stops reads that the real cache cannot answer: it has the metadata
// of ReplicaSets and nothing else of them.
func (c *simClient) cacheable(kind string, metadataOnly bool) {
	if !c.live && kind == "ReplicaSet" && !metadataOnly {
		panic("a whole ReplicaSet was read through the cache")
	}
}

func (c *simClient) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	return c.call(apiCall{"create", kindOf(obj), obj.GetName()}, func() error { return c.api.create(obj) })
}

func (c *simClient) Update(_ context.Context, obj client.Object, _ ...client.UpdateOption) error {
	return c.call(apiCall{"update", kindOf(obj), obj.GetName()}, func() error {
		return c.api.updateDeployment(obj.(*appsv1.Deployment))
	})
}

func (c *simClient) Status() client.SubResourceWriter { return simStatus{c: c} }

type simStatus struct {
	client.SubResourceWriter
	c *simClient
}

func (w simStatus) Patch(_ context.Context, obj client.Object, patch client.Patch, _ ...client.SubResourcePatchOption) error {
	return w.c.call(apiCall{"patch-status", kindOf(obj), obj.GetName()}, func() error {
		return w.c.api.patchStatus(obj.(*v1.FixSuggestion), patch)
	})
}

// What a container does is decided by its image and memory limit.
const (
	brokenImage   = "registry.example/app:broken"  // cannot be pulled
	broken2Image  = "registry.example/app:broken2" // cannot be pulled either
	oldImage      = "registry.example/app:v1"      // healthy, the previous revision
	goodImage     = "registry.example/app:v2"      // healthy
	humanImage    = "registry.example/app:human"   // healthy, set by somebody else
	unreadyImage  = "registry.example/app:unready" // runs but never becomes ready
	hungryImage   = "registry.example/app:hungry"  // needs 100Mi, otherwise OOMKilled
	neededMemory  = 100 << 20
	progressLimit = 10 * time.Minute // progressDeadlineSeconds default
)

// step lets the kubelet and then the Deployment controller act once. Real
// ones need a moment too, so a rollout takes several steps.
func (s *apiServer) step() {
	s.kubelet()
	s.deploymentController()
}

func (s *apiServer) kubelet() {
	for _, obj := range s.list(s.head(), "Pod") {
		pod := obj.DeepCopyObject().(*corev1.Pod)
		container := pod.Spec.Containers[0]
		status := corev1.ContainerStatus{Name: container.Name, Image: container.Image}
		if len(pod.Status.ContainerStatuses) > 0 {
			status = pod.Status.ContainerStatuses[0]
		}
		limit := container.Resources.Limits.Memory().Value()
		switch {
		case container.Image == brokenImage || container.Image == broken2Image:
			status.State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}
		case container.Image == hungryImage && limit < neededMemory && status.State.Running != nil:
			status.Ready = false
			status.RestartCount++
			status.State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
			status.LastTerminationState = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				Reason: "OOMKilled", ExitCode: 137, FinishedAt: metav1.NewTime(s.clock),
			}}
		case container.Image == hungryImage && limit < neededMemory && status.State.Waiting != nil:
			// Stay in backoff: a second start would only repeat the kill.
		default:
			status.Ready = container.Image != unreadyImage
			if status.State.Running == nil {
				status.State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(s.clock)}}
			}
		}
		if len(pod.Status.ContainerStatuses) == 0 || !reflect.DeepEqual(pod.Status.ContainerStatuses[0], status) {
			pod.Status.Phase = corev1.PodRunning
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{status}
			s.put(pod)
		}
	}
}

func templateHash(template corev1.PodTemplateSpec) string {
	raw, _ := json.Marshal(template)
	h := fnv.New32a()
	_, _ = h.Write(raw)
	return fmt.Sprintf("%08x", h.Sum32())
}

func (s *apiServer) deploymentController() {
	for _, obj := range s.list(s.head(), "Deployment") {
		s.reconcileDeployment(obj.DeepCopyObject().(*appsv1.Deployment))
	}
	// Garbage collection of Pods and ReplicaSets whose Deployment is gone.
	for _, obj := range s.list(s.head(), "ReplicaSet") {
		owner := metav1.GetControllerOf(obj)
		live := s.get(s.head(), "Deployment", client.ObjectKey{Namespace: obj.GetNamespace(), Name: owner.Name})
		if live != nil && live.GetUID() == owner.UID {
			continue
		}
		for _, pod := range s.podsOf(obj.GetUID()) {
			s.delete(pod)
		}
		s.delete(obj)
	}
}

func (s *apiServer) podsOf(uid types.UID) []*corev1.Pod {
	var out []*corev1.Pod
	for _, obj := range s.list(s.head(), "Pod") {
		if metav1.GetControllerOf(obj).UID == uid {
			out = append(out, obj.(*corev1.Pod))
		}
	}
	return out
}

// reconcileDeployment follows the real controller where the operator depends
// on it: Pods of the previous revision stay until the new ones are ready, and
// the Progressing condition of the previous rollout stays in place until a
// new ReplicaSet is created or the new rollout makes progress.
func (s *apiServer) reconcileDeployment(d *appsv1.Deployment) {
	hash := templateHash(d.Spec.Template)
	created := false
	latest := 0
	var current *appsv1.ReplicaSet
	var others []*corev1.Pod
	for _, obj := range s.list(s.head(), "ReplicaSet") {
		rs := obj.(*appsv1.ReplicaSet)
		if metav1.GetControllerOf(rs).UID != d.UID {
			continue
		}
		latest = max(latest, revisionOf(rs))
		if rs.Labels[appsv1.DefaultDeploymentUniqueLabelKey] == hash {
			current = rs.DeepCopy()
		} else {
			others = append(others, s.podsOf(rs.UID)...)
		}
	}
	if current == nil {
		created = true
		current = &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
			Name: d.Name + "-" + hash, Namespace: d.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(d, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
		}, Spec: appsv1.ReplicaSetSpec{Template: *d.Spec.Template.DeepCopy()}}
		current.Spec.Template.Labels[appsv1.DefaultDeploymentUniqueLabelKey] = hash
		current.Labels = maps.Clone(current.Spec.Template.Labels)
		_ = s.create(current)
	}
	// The current ReplicaSet gets the highest revision number and a copy of the
	// Deployment's annotations. "kubectl rollout undo" puts them back.
	number := revisionOf(current)
	if number == 0 || number < latest {
		number = latest + 1
	}
	annotations := map[string]string{revisionAnnotation: strconv.Itoa(number)}
	maps.Copy(annotations, d.Annotations)
	if !sameMap(annotations, current.Annotations) {
		current.Annotations = annotations
		s.put(current)
	}
	desired := int(*d.Spec.Replicas)
	pods := s.podsOf(current.UID)
	for i := len(pods); i < desired; i++ {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("%s-%d", current.Name, s.uids), Namespace: d.Namespace,
			Labels:          maps.Clone(current.Spec.Template.Labels),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(current, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))},
		}, Spec: *current.Spec.Template.Spec.DeepCopy()}
		pod.Spec.NodeName = "node-1"
		_ = s.create(pod)
	}
	for i := desired; i < len(pods); i++ {
		s.delete(pods[i])
	}
	pods = s.podsOf(current.UID)
	ready := func(list []*corev1.Pod) (n int) {
		for _, pod := range list {
			if len(pod.Status.ContainerStatuses) > 0 && pod.Status.ContainerStatuses[0].Ready {
				n++
			}
		}
		return n
	}
	// Scaling down shows in the status one step later: the real controller adds
	// up the counts the ReplicaSets reported before this change.
	if ready(pods) >= desired {
		for _, pod := range others {
			s.delete(pod)
		}
	}

	old, status := d.Status, *d.Status.DeepCopy()
	status.ObservedGeneration = d.Generation
	status.UpdatedReplicas = int32(len(pods))
	status.Replicas = int32(len(pods) + len(others))
	status.ReadyReplicas = int32(ready(pods) + ready(others))
	complete := len(others) == 0 && ready(pods) == desired
	progressed := status.UpdatedReplicas > old.UpdatedReplicas || status.ReadyReplicas > old.ReadyReplicas ||
		status.Replicas-status.UpdatedReplicas < old.Replicas-old.UpdatedReplicas
	last := progressing(old)
	set := func(ok corev1.ConditionStatus, reason string) {
		if last == nil || last.Reason != reason || last.Status != ok {
			status.Conditions = []appsv1.DeploymentCondition{{
				Type: appsv1.DeploymentProgressing, Status: ok, Reason: reason, LastUpdateTime: metav1.NewTime(s.clock),
			}}
		}
	}
	switch {
	case created:
		set(corev1.ConditionTrue, "NewReplicaSetCreated")
	case complete:
		set(corev1.ConditionTrue, "NewReplicaSetAvailable")
	case progressed:
		set(corev1.ConditionTrue, "ReplicaSetUpdated")
	case last != nil && last.Reason != "NewReplicaSetAvailable" && s.clock.Sub(last.LastUpdateTime.Time) > progressLimit:
		set(corev1.ConditionFalse, "ProgressDeadlineExceeded")
	}
	if !reflect.DeepEqual(old, status) {
		d.Status = status
		s.put(d)
	}
}

const revisionAnnotation = "deployment.kubernetes.io/revision"

func revisionOf(rs *appsv1.ReplicaSet) int {
	number, _ := strconv.Atoi(rs.Annotations[revisionAnnotation])
	return number
}

// undo is "kubectl rollout undo": it restores the Pod template and the
// annotations of the previous revision, and so removes the operator's mark.
func (s *apiServer) undo(d *appsv1.Deployment) {
	var newest, previous *appsv1.ReplicaSet
	for _, obj := range s.list(s.head(), "ReplicaSet") {
		rs := obj.(*appsv1.ReplicaSet)
		switch {
		case metav1.GetControllerOf(rs).UID != d.UID:
		case newest == nil || revisionOf(rs) > revisionOf(newest):
			newest, previous = rs, newest
		case previous == nil || revisionOf(rs) > revisionOf(previous):
			previous = rs
		}
	}
	if previous == nil || previous.Labels[appsv1.DefaultDeploymentUniqueLabelKey] == templateHash(d.Spec.Template) {
		return
	}
	d.Spec.Template = *previous.Spec.Template.DeepCopy()
	delete(d.Spec.Template.Labels, appsv1.DefaultDeploymentUniqueLabelKey)
	d.Annotations = maps.Clone(previous.Annotations)
	delete(d.Annotations, revisionAnnotation)
}

func progressing(status appsv1.DeploymentStatus) *appsv1.DeploymentCondition {
	for i := range status.Conditions {
		if status.Conditions[i].Type == appsv1.DeploymentProgressing {
			return &status.Conditions[i]
		}
	}
	return nil
}

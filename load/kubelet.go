package main

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// crash makes every Pod fail at once, as when a database they all need goes
// down, and returns when the API server knew of each. Until ctx ends, the
// containers are restarted and crash again with the kubelet's growing delays.
func (l *lab) crash(ctx context.Context, pods []corev1.Pod) (map[string]time.Time, error) {
	var mu sync.Mutex
	failedAt := map[string]time.Time{}
	err := each(pods, func(pod corev1.Pod) error {
		if err := l.setStatus(ctx, &pod, 0, corev1.ContainerState{Terminated: exited()}, corev1.ContainerState{}); err != nil {
			return err
		}
		mu.Lock()
		failedAt[pod.Labels["app"]] = time.Now()
		mu.Unlock()
		go l.crashLoop(ctx, &pod)
		return nil
	})
	return failedAt, err
}

func (l *lab) crashLoop(ctx context.Context, pod *corev1.Pod) {
	backoff := time.Duration(0)
	for restarts := int32(1); ; restarts++ {
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff + rand.N(2*time.Second)):
		}
		last := corev1.ContainerState{Terminated: exited()}
		_ = l.setStatus(ctx, pod, restarts, corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.Now()}}, last)
		time.Sleep(time.Second)
		if ctx.Err() != nil {
			return
		}
		last = corev1.ContainerState{Terminated: exited()}
		_ = l.setStatus(ctx, pod, restarts, corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
			Reason: "CrashLoopBackOff", Message: "back-off restarting failed container",
		}}, last)
		if restarts == 1 {
			_ = l.events(ctx, pod, "BackOff")
		}
		backoff = min(max(2*backoff, 10*time.Second), 5*time.Minute)
	}
}

func exited() *corev1.ContainerStateTerminated {
	return &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error", FinishedAt: metav1.Now()}
}

func (l *lab) setStatus(ctx context.Context, pod *corev1.Pod, restarts int32, state, last corev1.ContainerState) error {
	container, started := pod.Spec.Containers[0], state.Running != nil
	patch, err := json.Marshal(map[string]any{"status": map[string]any{
		"conditions": []map[string]any{{"type": "Ready", "status": "False", "reason": "ContainersNotReady"}},
		"containerStatuses": []corev1.ContainerStatus{{
			Name: container.Name, Image: container.Image, RestartCount: restarts, Started: &started, State: state, LastTerminationState: last,
		}},
	}})
	if err != nil {
		return err
	}
	return l.client.Status().Patch(ctx, pod.DeepCopy(), client.RawPatch(types.StrategicMergePatchType, patch))
}

// events are what the kubelet reports about a container's life. They matter,
// because the operator searches all events of the namespace for those of a Pod.
func (l *lab) events(ctx context.Context, pod *corev1.Pod, reasons ...string) error {
	for _, reason := range reasons {
		now := metav1.Now()
		event := &corev1.Event{
			ObjectMeta: metav1.ObjectMeta{GenerateName: pod.Name + ".", Namespace: pod.Namespace},
			InvolvedObject: corev1.ObjectReference{
				Kind: "Pod", Namespace: pod.Namespace, Name: pod.Name, UID: pod.UID, APIVersion: "v1", FieldPath: "spec.containers{app}",
			},
			Reason: reason, Message: reason + " container app of Pod " + pod.Name, Type: corev1.EventTypeNormal, Count: 1,
			Source: corev1.EventSource{Component: "kubelet", Host: pod.Spec.NodeName}, FirstTimestamp: now, LastTimestamp: now,
		}
		if err := l.client.Create(ctx, event); err != nil {
			return err
		}
	}
	return nil
}

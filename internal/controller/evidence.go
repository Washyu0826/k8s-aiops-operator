package controller

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"

	"ai-operator/ai"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"
)

const (
	// maxLogBytes is how much of each log is kept, counted from its end: the
	// last lines before an exit are the ones that explain it.
	maxLogBytes = 8192
	// maxLogRead bounds what is read. limitBytes keeps the start of the
	// requested lines, so it must stay well above maxLogBytes.
	maxLogRead int64 = 1 << 20
)

type KubernetesCollector struct {
	Client kubernetes.Interface
}

func (c *KubernetesCollector) Collect(ctx context.Context, pod *corev1.Pod, container string) Evidence {
	var evidence Evidence
	events, err := c.Client.CoreV1().Events(pod.Namespace).List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("involvedObject.uid", string(pod.UID)).String(),
		Limit:         100,
	})
	if err != nil {
		evidence.Warnings = append(evidence.Warnings, "Pod events could not be collected.")
	} else {
		if events.Continue != "" {
			evidence.Warnings = append(evidence.Warnings, "Event collection was limited to the first 100 matching events.")
		}
		sort.Slice(events.Items, func(i, j int) bool {
			return events.Items[i].LastTimestamp.After(events.Items[j].LastTimestamp.Time)
		})
		var messages strings.Builder
		for i, event := range events.Items {
			if i >= 20 {
				break
			}
			fmt.Fprintf(&messages, "[%s] %s\n", event.Reason, event.Message)
		}
		evidence.Events = messages.String()
	}
	if container == "" {
		return evidence
	}
	for _, previous := range []bool{false, true} {
		if previous && !hasPreviousContainer(pod, container) {
			continue
		}
		logs, err := c.logs(ctx, pod, container, previous)
		if err != nil {
			evidence.Warnings = append(evidence.Warnings, fmt.Sprintf("Container logs unavailable (previous=%t).", previous))
			continue
		}
		if logs != "" {
			evidence.Logs += fmt.Sprintf("[previous=%t]\n%s\n", previous, logs)
		}
	}
	return evidence
}

func (c *KubernetesCollector) logs(ctx context.Context, pod *corev1.Pod, container string, previous bool) (string, error) {
	tailLines, limit := int64(100), maxLogRead
	stream, err := c.Client.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
		Container: container, Previous: previous, TailLines: &tailLines, LimitBytes: &limit,
	}).Stream(ctx)
	if err != nil {
		return "", err
	}
	defer stream.Close()
	data, err := io.ReadAll(io.LimitReader(stream, maxLogRead))
	// Redact before cutting: a cut can separate a secret from the name that
	// identifies it as one.
	return keepEnd(ai.Redact(string(data)), maxLogBytes), err
}

// keepEnd returns the last limit bytes of s, starting at a line boundary when
// there is one.
func keepEnd(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	s = s[len(s)-limit:]
	if i := strings.IndexByte(s, '\n'); i >= 0 && i+1 < len(s) {
		return s[i+1:]
	}
	return strings.ToValidUTF8(s, "")
}

func hasPreviousContainer(pod *corev1.Pod, name string) bool {
	for _, statuses := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for _, status := range statuses {
			if status.Name == name {
				return status.RestartCount > 0 || status.LastTerminationState.Terminated != nil
			}
		}
	}
	return false
}

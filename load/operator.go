package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// operator is one version of the operator, installed with its own manifest and
// therefore its own limits.
type operator struct {
	*lab
	namespace string
	manifest  string // path of its Deployment
	modelURL  string // of the stand-in for a model, if the scenario has one
}

// start returns when the operator's container started.
func (o *operator) start(ctx context.Context, image string) (time.Time, error) {
	raw, err := os.ReadFile(o.manifest)
	if err != nil {
		return time.Time{}, err
	}
	deployment := &appsv1.Deployment{}
	if err := yaml.UnmarshalStrict(raw, deployment); err != nil {
		return time.Time{}, err
	}
	deployment.Namespace = o.namespace
	container := &deployment.Spec.Template.Spec.Containers[0]
	container.Image = image
	if o.modelURL != "" {
		container.Env = append(container.Env, corev1.EnvVar{Name: "LLM_ENDPOINT", Value: o.modelURL}, corev1.EnvVar{Name: "SSL_CERT_FILE", Value: "/model/ca.crt"})
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: "model", MountPath: "/model"})
		deployment.Spec.Template.Spec.Volumes = append(deployment.Spec.Template.Spec.Volumes, corev1.Volume{Name: "model", VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "model"}},
		}})
	}
	if err := o.client.Create(ctx, deployment); err != nil {
		return time.Time{}, err
	}
	var began time.Time
	err = eventually(ctx, "leading operator", 3*time.Minute, func() (bool, string) {
		pod, err := o.pod(ctx)
		if err != nil {
			return false, err.Error()
		}
		if running := pod.Status.ContainerStatuses[0].State.Running; running != nil {
			began = running.StartedAt.Time
		}
		return !began.IsZero() && o.leads(ctx, o.namespace), fmt.Sprint(pod.Status.ContainerStatuses[0].State)
	})
	return began, err
}

func (o *operator) pod(ctx context.Context) (*corev1.Pod, error) {
	pods := &corev1.PodList{}
	if err := o.client.List(ctx, pods, client.InNamespace(o.namespace), client.MatchingLabels{"app": "ai-operator"}); err != nil {
		return nil, err
	}
	if len(pods.Items) != 1 || len(pods.Items[0].Status.ContainerStatuses) != 1 {
		return nil, fmt.Errorf("the operator has no container yet")
	}
	return &pods.Items[0], nil
}

// condition is how the operator got through the run.
func (o *operator) condition() (peakMiB float64, restarts int, reason string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	peakMiB = round(o.process(ctx)["VmHWM:"] / 1024)
	if pod, err := o.pod(ctx); err == nil {
		status := pod.Status.ContainerStatuses[0]
		restarts = int(status.RestartCount)
		if last := status.LastTerminationState.Terminated; last != nil {
			reason = fmt.Sprintf("%s (exit %d)", last.Reason, last.ExitCode)
		}
	}
	return peakMiB, restarts, reason
}

// process reads what the kernel knows about the operator: VmHWM is the peak of
// its memory in KiB, throttled_usec how long the CPU limit held it back.
func (o *operator) process(ctx context.Context) map[string]float64 {
	script := `pid=$(pgrep -f '^/operator --namespace=` + o.namespace + `') && cat /proc/$pid/status "/sys/fs/cgroup$(cut -d: -f3 /proc/$pid/cgroup)/cpu.stat"`
	out, _ := exec.CommandContext(ctx, "docker", "exec", o.node, "bash", "-c", script).Output()
	values := map[string]float64{}
	for line := range strings.Lines(string(out)) {
		if fields := strings.Fields(line); len(fields) >= 2 {
			if v, err := strconv.ParseFloat(fields[1], 64); err == nil {
				values[fields[0]] = v
			}
		}
	}
	return values
}

func (o *operator) log() string {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(ctx, "kubectl", "--namespace", o.namespace, "logs", "deployment/ai-operator", "--tail=30").CombinedOutput()
	return string(out)
}

// usage is what happened between two snapshots.
type usage struct {
	Seconds         float64            `json:"seconds"`
	OperatorCPU     float64            `json:"operatorCPU"` // seconds
	Throttled       float64            `json:"throttled"`   // seconds the CPU limit held it back
	Requests        float64            `json:"requests"`    // the operator sent
	APIServerCPU    float64            `json:"apiServerCPU"`
	EventLists      float64            `json:"eventLists"`      // only the operator lists events
	EventListMillis float64            `json:"eventListMillis"` // mean, inside the API server
	HostBusy        float64            `json:"hostBusy"`        // share of the machine's CPU, 1 means it was the limit
	Reconciles      map[string]float64 `json:"reconciles"`
	ReconcileMillis map[string]float64 `json:"reconcileMillis"` // mean
}

type snapshot struct {
	at             time.Time
	busy, total    float64 // CPU time of the host
	throttled      float64
	operator, apis map[string]*dto.MetricFamily
}

func (l *lab) snapshot(ctx context.Context, o *operator) (snapshot, error) {
	s := snapshot{at: time.Now()}
	s.busy, s.total = hostCPU()
	raw, err := l.core.CoreV1().RESTClient().Get().AbsPath("/metrics").DoRaw(ctx)
	if err != nil {
		return s, err
	}
	if s.apis, err = parse(raw); err != nil || o == nil {
		return s, err
	}
	// The operator may just be restarting.
	err = eventually(ctx, "metrics of the operator", time.Minute, func() (bool, string) {
		pod, err := o.pod(ctx)
		if err != nil {
			return false, err.Error()
		}
		raw, err := l.core.CoreV1().RESTClient().Get().Namespace(o.namespace).Resource("pods").Name(pod.Name + ":8083").
			SubResource("proxy").Suffix("metrics").DoRaw(ctx)
		if err != nil {
			return false, err.Error()
		}
		s.operator, err = parse(raw)
		return err == nil, fmt.Sprint(err)
	})
	s.throttled = o.process(ctx)["throttled_usec"] / 1e6
	return s, err
}

func parse(raw []byte) (map[string]*dto.MetricFamily, error) {
	parser := expfmt.NewTextParser(model.UTF8Validation)
	return parser.TextToMetricFamilies(bytes.NewReader(raw))
}

// sum adds the series of a metric that have all the labels, as the number of
// observations and their total for a histogram.
func sum(families map[string]*dto.MetricFamily, name string, labels ...string) (count, total float64) {
	family := families[name]
	if family == nil {
		return 0, 0
	}
series:
	for _, m := range family.Metric {
		for i := 0; i < len(labels); i += 2 {
			if label(m, labels[i]) != labels[i+1] {
				continue series
			}
		}
		if h := m.Histogram; h != nil {
			count += float64(h.GetSampleCount())
			total += h.GetSampleSum()
		} else {
			total += m.GetCounter().GetValue() + m.GetGauge().GetValue()
		}
	}
	return count, total
}

func label(m *dto.Metric, name string) string {
	for _, pair := range m.Label {
		if pair.GetName() == name {
			return pair.GetValue()
		}
	}
	return ""
}

func (s snapshot) since(before snapshot) usage {
	// A restarted process counts from zero again.
	grown := func(after, before float64) float64 {
		if after < before {
			return after
		}
		return after - before
	}
	counter := func(after, before map[string]*dto.MetricFamily, name string) float64 {
		_, a := sum(after, name)
		_, b := sum(before, name)
		return round(grown(a, b))
	}
	u := usage{
		Seconds:      round(s.at.Sub(before.at).Seconds()),
		OperatorCPU:  counter(s.operator, before.operator, "process_cpu_seconds_total"),
		Requests:     counter(s.operator, before.operator, "rest_client_requests_total"),
		APIServerCPU: counter(s.apis, before.apis, "process_cpu_seconds_total"),
		Throttled:    round(grown(s.throttled, before.throttled)),
		Reconciles:   map[string]float64{}, ReconcileMillis: map[string]float64{},
	}
	if s.total > before.total {
		u.HostBusy = round((s.busy - before.busy) / (s.total - before.total))
	}
	lists := []string{"resource", "events", "verb", "LIST"}
	n, t := sum(s.apis, "apiserver_request_duration_seconds", lists...)
	n0, t0 := sum(before.apis, "apiserver_request_duration_seconds", lists...)
	if u.EventLists = n - n0; u.EventLists > 0 {
		u.EventListMillis = round(1000 * (t - t0) / u.EventLists)
	}
	const reconciles = "controller_runtime_reconcile_time_seconds"
	if family := s.operator[reconciles]; family != nil {
		for _, m := range family.Metric {
			name := label(m, "controller")
			n, t := sum(s.operator, reconciles, "controller", name)
			n0, t0 := sum(before.operator, reconciles, "controller", name)
			if n, t = grown(n, n0), grown(t, t0); n > 0 {
				u.Reconciles[name], u.ReconcileMillis[name] = n, round(1000*t/n)
			}
		}
	}
	return u
}

// hostCPU is the CPU time the machine has spent, working and overall. It is
// zero where there is no /proc.
func hostCPU() (busy, total float64) {
	raw, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, 0
	}
	first, _, _ := strings.Cut(string(raw), "\n")
	for i, field := range strings.Fields(first)[1:] {
		v, _ := strconv.ParseFloat(field, 64)
		if i >= 8 { // guest time is already in user time
			break
		}
		total += v
		if i != 3 && i != 4 { // idle and iowait
			busy += v
		}
	}
	return busy, total
}

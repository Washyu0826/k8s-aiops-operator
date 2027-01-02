package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	v1 "ai-operator/api/v1"

	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	brokenImage = "registry.invalid/app:broken" // also in cluster/stages.yaml
	goodImage   = "registry.example/app:1.0"
	fixedImage  = "registry.example/app:1.1"
	fakeNodes   = 20
	// oldRevisions is how many ReplicaSets Kubernetes keeps of past rollouts,
	// unless told otherwise.
	oldRevisions = 10
	workers      = 64 // requests the load generator has open at the same time
)

// lab is the cluster the runs take place in, one namespace per run.
type lab struct {
	admin  *rest.Config
	scheme *runtime.Scheme
	client client.Client
	core   kubernetes.Interface
	node   string // the container that runs the control plane and the operator
}

func newLab(ctx context.Context) (*lab, error) {
	config, err := clientcmd.NewDefaultClientConfigLoadingRules().Load()
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(config.CurrentContext, "kind-") {
		return nil, fmt.Errorf("the load test overloads the cluster on purpose; the current context %q is not a kind cluster", config.CurrentContext)
	}
	l := &lab{node: strings.TrimPrefix(config.CurrentContext, "kind-") + "-control-plane", scheme: runtime.NewScheme()}
	if l.admin, err = clientcmd.NewDefaultClientConfig(*config, nil).ClientConfig(); err != nil {
		return nil, err
	}
	l.admin.QPS = -1
	if err := errors.Join(clientgoscheme.AddToScheme(l.scheme), v1.AddToScheme(l.scheme)); err != nil {
		return nil, err
	}
	if l.client, err = client.New(l.admin, client.Options{Scheme: l.scheme}); err != nil {
		return nil, err
	}
	if l.core, err = kubernetes.NewForConfig(l.admin); err != nil {
		return nil, err
	}
	if err := kubectl(ctx, "", "apply", "-f", "crd.yaml"); err != nil {
		return nil, err
	}
	if err := kubectl(ctx, "", "wait", "--for=condition=Established", "crd/fixsuggestions.ai-operator.io", "--timeout=60s"); err != nil {
		return nil, err
	}
	for i := range fakeNodes {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("fake-%02d", i), Labels: map[string]string{"type": "fake"}, Annotations: map[string]string{"kwok.x-k8s.io/node": "fake"},
		}, Spec: corev1.NodeSpec{Taints: []corev1.Taint{{Key: "fake", Effect: corev1.TaintEffectNoSchedule}}}}
		if err := l.client.Create(ctx, node); err != nil && !apierrors.IsAlreadyExists(err) {
			return nil, err
		}
	}
	return l, nil
}

func kubectl(ctx context.Context, stdin string, args ...string) error {
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	cmd.Stdin = strings.NewReader(stdin)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("kubectl %s: %w: %s", strings.Join(args, " "), err, out)
	}
	return nil
}

// apply creates the objects of a manifest in namespace.
func apply(ctx context.Context, path, namespace string, replace ...string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	replace = append(replace, "namespace: default", "namespace: "+namespace)
	return kubectl(ctx, strings.NewReplacer(replace...).Replace(string(raw)), "apply", "-f", "-")
}

// each calls do for every item, a limited number at a time.
func each[T any](items []T, do func(T) error) error {
	slots, failures := make(chan struct{}, workers), make([]error, len(items))
	var wait sync.WaitGroup
	for i, item := range items {
		slots <- struct{}{}
		wait.Go(func() {
			defer func() { <-slots }()
			failures[i] = do(item)
		})
	}
	wait.Wait()
	return errors.Join(failures...)
}

func eventually(ctx context.Context, what string, limit time.Duration, ok func() (bool, string)) error {
	for deadline := time.Now().Add(limit); ; {
		done, state := ok()
		if done {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no %s within %s: %s", what, limit, state)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// progress is when each workload got its suggestion, and when that was finished.
type progress struct {
	mu          sync.Mutex
	noticed     map[string]time.Time
	finished    map[string]time.Time
	explained   map[string]time.Time
	phases      map[string]string
	suggestions map[string]bool
	outcomes    map[string]int // of the final diagnoses
}

func (p *progress) see(object any) {
	fix, ok := object.(*v1.FixSuggestion)
	if !ok {
		return
	}
	now, name := time.Now(), fix.Spec.Workload.Name
	p.mu.Lock()
	defer p.mu.Unlock()
	p.suggestions[fix.Name] = true
	p.phases[name] = fix.Status.Phase
	if _, known := p.noticed[name]; !known {
		p.noticed[name] = now
	}
	if _, known := p.finished[name]; !known && v1.IsTerminalPhase(fix.Status.Phase) {
		p.finished[name] = now
	}
	if _, known := p.explained[name]; !known && fix.Status.Diagnosis.Final() {
		p.explained[name] = now
		p.outcomes[fix.Status.Diagnosis.Outcome+" "+fix.Status.Diagnosis.Message]++
	}
}

// delays are the times from start to until, for the workloads that got there.
func (p *progress) delays(start, until map[string]time.Time) []float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	var delays []float64
	for name, at := range until {
		delays = append(delays, at.Sub(start[name]).Seconds())
	}
	return delays
}

func (p *progress) count(phase func(string) bool) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, value := range p.phases {
		if phase(value) {
			n++
		}
	}
	return n
}

func (l *lab) measure(ctx context.Context, r *result, manifest string, deadline time.Duration) (err error) {
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "load-"}}
	if err := l.client.Create(ctx, namespace); err != nil {
		return err
	}
	ns := namespace.Name
	ctx, cancel := context.WithCancel(ctx)
	defer func() {
		cancel()
		err = errors.Join(err, l.remove(namespace))
	}()
	if err := apply(ctx, "rbac.yaml", ns); err != nil {
		return err
	}
	seen := &progress{noticed: map[string]time.Time{}, finished: map[string]time.Time{}, explained: map[string]time.Time{}, phases: map[string]string{}, suggestions: map[string]bool{}, outcomes: map[string]int{}}
	store, err := cache.New(l.admin, cache.Options{Scheme: l.scheme, DefaultNamespaces: map[string]cache.Config{ns: {}}})
	if err != nil {
		return err
	}
	informer, err := store.GetInformer(ctx, &v1.FixSuggestion{})
	if err != nil {
		return err
	}
	if _, err := informer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc: seen.see, UpdateFunc: func(_, object any) { seen.see(object) },
	}); err != nil {
		return err
	}
	go func() { _ = store.Start(ctx) }()

	image := goodImage
	if r.Scenario == "image" {
		image = brokenImage
	}
	names := make([]string, r.Size)
	for i := range names {
		names[i] = fmt.Sprintf("app-%04d", i)
	}
	if err := each(names, func(name string) error { return l.deploy(ctx, ns, name, image) }); err != nil {
		return err
	}
	pods := &corev1.PodList{}
	if err := eventually(ctx, "simulated Pods", 10*time.Minute, func() (bool, string) {
		if err := store.List(ctx, pods, client.InNamespace(ns)); err != nil {
			return false, err.Error()
		}
		settled := 0
		for _, pod := range pods.Items {
			if len(pod.Status.ContainerStatuses) > 0 {
				settled++
			}
		}
		return settled == r.Size, fmt.Sprintf("%d of %d", settled, r.Size)
	}); err != nil {
		return err
	}
	// Without the log, the operator would have less to read than in reality, and
	// nothing to ask a model about.
	log, err := l.core.CoreV1().Pods(ns).GetLogs(pods.Items[0].Name, &corev1.PodLogOptions{Container: "app"}).DoRaw(ctx)
	if err != nil || !strings.Contains(string(log), "connection refused") {
		return fmt.Errorf("the simulated containers have no usable log: %w: %.200q", err, log)
	}
	raw, err := json.Marshal(pods.Items[0])
	if err != nil {
		return err
	}
	r.PodKiB = round(float64(len(raw)) / 1024)
	if err := each(pods.Items, func(pod corev1.Pod) error { return l.events(ctx, &pod, "Pulled", "Created", "Started") }); err != nil {
		return err
	}
	// Let the control plane finish with the new objects.
	time.Sleep(5*time.Second + time.Duration(r.Size)*10*time.Millisecond)

	o := &operator{lab: l, namespace: ns, manifest: manifest}
	if r.Scenario == "model" {
		model, err := l.startModel(ctx, ns)
		if err != nil {
			return err
		}
		defer model.Close()
		o.modelURL = model.URL
	}
	defer func() {
		r.PeakMemoryMiB, r.Restarts, r.StoppedFor = o.condition()
		if err != nil || r.Missed > 0 || r.Restarts > 0 {
			r.Log = o.log()
		}
	}()
	failedAt := map[string]time.Time{}
	var start snapshot
	if r.Scenario == "image" {
		// The operator starts into an outage, as after a crash of its own.
		if start, err = l.snapshot(ctx, nil); err != nil {
			return err
		}
		began, err := o.start(ctx, r.Operator)
		if err != nil {
			return err
		}
		for _, name := range names {
			failedAt[name] = began
		}
	} else {
		if _, err := o.start(ctx, r.Operator); err != nil {
			return err
		}
		time.Sleep(5 * time.Second)
		r.IdleMemoryMiB = round(o.process(ctx)["VmRSS:"] / 1024)
		if start, err = l.snapshot(ctx, o); err != nil {
			return err
		}
		if failedAt, err = l.crash(ctx, pods.Items); err != nil {
			return err
		}
	}

	// Steady counts from here if everything was noticed.
	_ = eventually(ctx, "suggestion for every failure", deadline, func() (bool, string) {
		return seen.count(func(phase string) bool { return phase != "" }) >= r.Size, ""
	})
	storm, err := l.snapshot(ctx, o)
	if err != nil {
		return err
	}
	r.Storm = storm.since(start)
	delays := seen.delays(failedAt, seen.noticed)
	r.Noticed, r.Missed = spreadOf(delays), r.Size-len(delays)
	if r.Scenario == "model" {
		err := eventually(ctx, "explanation of every failure", deadline, func() (bool, string) {
			n := len(seen.delays(failedAt, seen.explained))
			return n >= r.Size, fmt.Sprintf("%d of %d", n, r.Size)
		})
		explained := spreadOf(seen.delays(failedAt, seen.explained))
		r.Explained = &explained
		seen.mu.Lock()
		defer seen.mu.Unlock()
		r.Results = map[string]int{}
		for outcome, n := range seen.outcomes {
			r.Results[outcome] = n
			if err == nil && !strings.HasPrefix(outcome, "Answered") {
				err = fmt.Errorf("the model was not asked or not understood")
			}
		}
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Minute):
	}
	steady, err := l.snapshot(ctx, o)
	if err != nil {
		return err
	}
	r.Steady = steady.since(storm)
	if r.Scenario == "image" {
		if err := l.repair(ctx, r, ns, seen, deadline); err != nil {
			return err
		}
		end, err := l.snapshot(ctx, o)
		if err != nil {
			return err
		}
		repair := end.since(steady)
		r.Repair = &repair
	}
	// Load must not make the operator do anything twice.
	seen.mu.Lock()
	defer seen.mu.Unlock()
	if extra := len(seen.suggestions) - len(seen.noticed); extra > 0 {
		return fmt.Errorf("%d suggestions more than failures", extra)
	}
	return nil
}

// repair approves every suggestion at once and waits for the results.
func (l *lab) repair(ctx context.Context, r *result, ns string, seen *progress, deadline time.Duration) error {
	fixes := &v1.FixSuggestionList{}
	if err := l.client.List(ctx, fixes, client.InNamespace(ns)); err != nil {
		return err
	}
	var mu sync.Mutex
	approvedAt := map[string]time.Time{}
	if err := each(fixes.Items, func(fix v1.FixSuggestion) error {
		base, now := fix.DeepCopy(), metav1.Now()
		fix.Status.Phase = v1.PhaseApproved
		fix.Status.Approval = &v1.ApprovalInfo{Image: fixedImage, By: "load", At: &now}
		err := l.client.Status().Patch(ctx, &fix, client.MergeFrom(base))
		mu.Lock()
		defer mu.Unlock()
		approvedAt[fix.Spec.Workload.Name] = time.Now()
		return err
	}); err != nil {
		return err
	}
	_ = eventually(ctx, "result for every approval", deadline, func() (bool, string) {
		return seen.count(v1.IsTerminalPhase) >= len(fixes.Items), ""
	})
	repaired := spreadOf(seen.delays(approvedAt, seen.finished))
	r.Repaired = &repaired
	r.Results = map[string]int{}
	seen.mu.Lock()
	for _, phase := range seen.phases {
		r.Results[phase]++
	}
	seen.mu.Unlock()

	deployments := &appsv1.DeploymentList{}
	if err := l.client.List(ctx, deployments, client.InNamespace(ns), client.HasLabels{"load"}); err != nil {
		return err
	}
	wrong := 0
	for _, d := range deployments.Items {
		if d.Generation != 2 || d.Spec.Template.Spec.Containers[0].Image != fixedImage {
			wrong++
		}
	}
	if wrong > 0 {
		return fmt.Errorf("%d Deployments were not changed exactly once", wrong)
	}
	return nil
}

func (l *lab) remove(namespace *corev1.Namespace) error {
	ctx := context.Background()
	if err := l.client.Delete(ctx, namespace); err != nil {
		return err
	}
	return eventually(ctx, "end of the namespace", 10*time.Minute, func() (bool, string) {
		err := l.client.Get(ctx, client.ObjectKeyFromObject(namespace), &corev1.Namespace{})
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
}

// deploy creates a Deployment that has been rolled out before.
func (l *lab) deploy(ctx context.Context, namespace, name, image string) error {
	deployment := workload(namespace, name, image)
	if err := l.client.Create(ctx, deployment); err != nil {
		return err
	}
	for i := range oldRevisions {
		revision, replicas := fmt.Sprintf("old%d", i), int32(0)
		rs := &appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: name + "-" + revision, Namespace: namespace, Annotations: map[string]string{"deployment.kubernetes.io/revision": fmt.Sprint(i + 1)},
				Labels:          map[string]string{"app": name, appsv1.DefaultDeploymentUniqueLabelKey: revision},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(deployment, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
			},
			Spec: appsv1.ReplicaSetSpec{Replicas: &replicas, Template: *workload(namespace, name, "registry.example/app:0."+fmt.Sprint(i)).Spec.Template.DeepCopy()},
		}
		rs.Spec.Selector = &metav1.LabelSelector{MatchLabels: rs.Labels}
		rs.Spec.Template.Labels = rs.Labels
		if err := l.client.Create(ctx, rs); err != nil {
			return err
		}
	}
	return nil
}

// workload is a Deployment with one simulated Pod and about as much
// configuration as a real one, because the operator keeps all of it in memory.
func workload(namespace, name, image string) *appsv1.Deployment {
	labels := map[string]string{"app": name}
	var env []corev1.EnvVar
	for i := range 20 {
		env = append(env, corev1.EnvVar{Name: fmt.Sprintf("APP_SETTING_%02d", i), Value: fmt.Sprintf("http://dependency-%02d.%s.svc.cluster.local:8080/v1", i, namespace)})
	}
	probe := func(path string) *corev1.Probe {
		return &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: path, Port: intstr.FromInt32(8080)}}}
	}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{"load": "true"}},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: map[string]string{
					"prometheus.io/scrape": "true", "prometheus.io/port": "8080", "checksum/config": strings.Repeat("0123456789abcdef", 4),
				}},
				Spec: corev1.PodSpec{
					NodeSelector: map[string]string{"type": "fake"},
					Tolerations:  []corev1.Toleration{{Key: "fake", Operator: corev1.TolerationOpExists}},
					Containers: []corev1.Container{{
						Name: "app", Image: image, Env: env,
						Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
						},
						ReadinessProbe: probe("/readyz"), LivenessProbe: probe("/healthz"),
						VolumeMounts: []corev1.VolumeMount{{Name: "config", MountPath: "/etc/app"}, {Name: "tmp", MountPath: "/tmp"}},
					}},
					Volumes: []corev1.Volume{
						{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "app"}}}},
						{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
					},
				},
			},
		},
	}
}

// leads reports whether some operator has the leader lease of namespace.
func (l *lab) leads(ctx context.Context, namespace string) bool {
	lease := &coordinationv1.Lease{}
	err := l.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "ai-operator.ai-operator.io"}, lease)
	return err == nil && lease.Spec.HolderIdentity != nil && *lease.Spec.HolderIdentity != ""
}

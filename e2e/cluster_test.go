//go:build e2e

// Package e2e runs the operator against a real cluster and makes it fail at
// chosen moments. It only accepts a kind cluster, which it does not clean up.
package e2e

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	v1 "ai-operator/api/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

const (
	brokenImage = "registry.invalid/app:broken"
	worseImage  = "registry.invalid/app:broken-too"
	goodImage   = "busybox:1.36"
	otherImage  = "busybox:1.37" // what somebody else sets
)

var (
	admin          *rest.Config
	node           string // the container that runs the control plane
	cluster        client.Client
	operatorBinary = os.Getenv("OPERATOR_BIN")
	nextPort       atomic.Int32
)

func TestMain(m *testing.M) {
	code, err := setUp(m)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(code)
}

func setUp(m *testing.M) (int, error) {
	config, err := clientcmd.NewDefaultClientConfigLoadingRules().Load()
	if err != nil {
		return 0, err
	}
	if !strings.HasPrefix(config.CurrentContext, "kind-") {
		return 0, fmt.Errorf("these tests break workloads on purpose; the current context %q is not a kind cluster", config.CurrentContext)
	}
	if admin, err = clientcmd.NewDefaultClientConfig(*config, nil).ClientConfig(); err != nil {
		return 0, err
	}
	node = strings.TrimPrefix(config.CurrentContext, "kind-") + "-control-plane"
	admin.QPS, admin.Burst = 200, 400
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return 0, err
	}
	if err := v1.AddToScheme(scheme); err != nil {
		return 0, err
	}
	if out, err := kubectl("", "apply", "-f", "../crd.yaml"); err != nil {
		return 0, fmt.Errorf("%w: %s", err, out)
	}
	if out, err := kubectl("", "wait", "--for=condition=Established", "crd/fixsuggestions.ai-operator.io", "--timeout=60s"); err != nil {
		return 0, fmt.Errorf("%w: %s", err, out)
	}
	if cluster, err = client.New(admin, client.Options{Scheme: scheme}); err != nil {
		return 0, err
	}
	if operatorBinary == "" {
		dir, err := os.MkdirTemp("", "operator")
		if err != nil {
			return 0, err
		}
		defer os.RemoveAll(dir)
		operatorBinary = filepath.Join(dir, "operator")
		if out, err := exec.Command("go", "build", "-o", operatorBinary, "ai-operator").CombinedOutput(); err != nil {
			return 0, fmt.Errorf("building the operator: %w: %s", err, out)
		}
	}
	nextPort.Store(21000)
	return m.Run(), nil
}

func kubectl(stdin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// env is one namespace with one Deployment, so that tests can run side by side.
type env struct {
	*testing.T
	namespace string
	operators []*operator
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{T: t}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "e2e-"}}
	if err := cluster.Create(t.Context(), namespace); err != nil {
		t.Fatal(err)
	}
	e.namespace = namespace.Name
	t.Cleanup(func() {
		for _, o := range e.operators {
			o.kill()
			o.proxy.server.CloseClientConnections()
			o.proxy.server.Close()
		}
		if t.Failed() {
			e.dump()
		}
		_ = cluster.Delete(context.Background(), namespace)
	})
	e.apply("../rbac.yaml")
	return e
}

// apply creates the objects of a manifest in the namespace of the test.
func (e *env) apply(path string, replace ...string) {
	e.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		e.Fatal(err)
	}
	replace = append(replace, "namespace: default", "namespace: "+e.namespace)
	if out, err := kubectl(strings.NewReplacer(replace...).Replace(string(raw)), "apply", "-f", "-"); err != nil {
		e.Fatalf("applying %s: %v: %s", path, err, out)
	}
}

func (e *env) dump() {
	fixes, deployment := &v1.FixSuggestionList{}, &appsv1.Deployment{}
	_ = cluster.List(context.Background(), fixes, client.InNamespace(e.namespace))
	_ = cluster.Get(context.Background(), client.ObjectKey{Namespace: e.namespace, Name: "web"}, deployment)
	deployment.ManagedFields = nil
	for _, fix := range fixes.Items {
		status, _ := yaml.Marshal(fix.Status)
		e.Logf("suggestion %s (caused by %q):\n%s", fix.Name, fix.Spec.CausedBy, status)
	}
	state, _ := yaml.Marshal(deployment)
	e.Logf("Deployment:\n%s", state)
	for i, o := range e.operators {
		text := o.output.String()
		e.Logf("operator %d, answers to its changes %v, end of its log:\n%s", i+1, o.proxy.answers(), text[max(0, len(text)-6000):])
	}
}

func (e *env) eventually(what string, limit time.Duration, ok func() (bool, string)) {
	e.Helper()
	for deadline := time.Now().Add(limit); ; time.Sleep(200 * time.Millisecond) {
		done, state := ok()
		if done {
			return
		}
		if time.Now().After(deadline) {
			e.Fatalf("no %s within %s: %s", what, limit, state)
		}
	}
}

// deploy creates a Deployment that cannot pull its image, unless changed.
func (e *env) deploy(progressDeadline int32, change ...func(*corev1.Container)) {
	e.Helper()
	labels, grace, replicas := map[string]string{"app": "web"}, int64(1), int32(1)
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: e.namespace},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas, Selector: &metav1.LabelSelector{MatchLabels: labels}, ProgressDeadlineSeconds: &progressDeadline,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{TerminationGracePeriodSeconds: &grace, Containers: []corev1.Container{{
					Name: "app", Image: brokenImage, Command: []string{"sleep", "3600"},
				}}},
			},
		},
	}
	for _, do := range change {
		do(&deployment.Spec.Template.Spec.Containers[0])
	}
	if err := cluster.Create(e.Context(), deployment); err != nil {
		e.Fatal(err)
	}
}

func (e *env) deployment() *appsv1.Deployment {
	deployment := &appsv1.Deployment{}
	if err := cluster.Get(context.Background(), client.ObjectKey{Namespace: e.namespace, Name: "web"}, deployment); err != nil {
		e.Errorf("reading the Deployment: %v", err)
	}
	return deployment
}

func image(deployment *appsv1.Deployment) string {
	if len(deployment.Spec.Template.Spec.Containers) == 0 {
		return ""
	}
	return deployment.Spec.Template.Spec.Containers[0].Image
}

// setImage is somebody else changing the Deployment.
func (e *env) setImage(image string) {
	patch := fmt.Sprintf(`{"spec":{"template":{"spec":{"containers":[{"name":"app","image":%q}]}}}}`, image)
	if err := cluster.Patch(context.Background(), e.deployment(), client.RawPatch(types.StrategicMergePatchType, []byte(patch))); err != nil {
		e.Errorf("setting the image: %v", err)
	}
}

// kubectl is somebody else at a terminal.
func (e *env) kubectl(args ...string) {
	if out, err := kubectl("", append([]string{"--namespace", e.namespace}, args...)...); err != nil {
		e.Errorf("kubectl %s: %v: %s", strings.Join(args, " "), err, out)
	}
}

// controllerManager stops or continues the process that runs rollouts.
func (e *env) controllerManager(signal string) {
	if out, err := exec.Command("docker", "exec", node, "pkill", "-"+signal, "-f", "^kube-controller-manager").CombinedOutput(); err != nil {
		e.Errorf("sending %s to the controller manager: %v: %s", signal, err, out)
	}
}

func (e *env) suggestion(name string) *v1.FixSuggestion {
	fix := &v1.FixSuggestion{}
	if err := cluster.Get(context.Background(), client.ObjectKey{Namespace: e.namespace, Name: name}, fix); err != nil {
		e.Errorf("reading the suggestion: %v", err)
	}
	return fix
}

// proposed waits for the suggestion about the broken Deployment and returns its name.
func (e *env) proposed() string {
	e.Helper()
	var fix v1.FixSuggestion
	e.eventually("suggestion", 2*time.Minute, func() (bool, string) {
		fixes := &v1.FixSuggestionList{}
		if err := cluster.List(e.Context(), fixes, client.InNamespace(e.namespace)); err != nil {
			return false, err.Error()
		}
		for _, fix = range fixes.Items {
			if fix.Status.Phase == v1.PhaseProposed {
				return true, ""
			}
		}
		return false, fmt.Sprintf("%d suggestions", len(fixes.Items))
	})
	return fix.Name
}

// stillVerifying gives the operator time for more than one look at the rollout
// and fails the test if it draws a conclusion.
func (e *env) stillVerifying(fix, because string) {
	e.Helper()
	time.Sleep(8 * time.Second)
	if status := e.suggestion(fix).Status; status.Phase != v1.PhaseVerifying {
		e.Errorf("concluded %s although %s: %s", status.Phase, because, status.Message)
	}
}

// approve approves the image on the review page at address.
func (e *env) approve(address, fix, image string) {
	e.Helper()
	page := &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	e.eventually("approval", time.Minute, func() (bool, string) {
		answer, err := page.PostForm("http://"+address+"/suggestions/"+fix+"/approve", url.Values{"image": {image}, "approvedBy": {"e2e"}})
		state := fmt.Sprint(err)
		if err == nil {
			answer.Body.Close()
			if state = answer.Status; answer.StatusCode == http.StatusSeeOther {
				return true, ""
			}
		}
		// The operator may have died after storing the approval.
		return e.suggestion(fix).Status.Approval != nil, state
	})
}

type outcome struct {
	phase   string
	image   string
	changes int // made by the operator
	says    string
}

func (e *env) expect(fix string, want outcome) {
	e.Helper()
	e.eventually("result", 3*time.Minute, func() (bool, string) {
		status := e.suggestion(fix).Status
		return v1.IsTerminalPhase(status.Phase), status.Phase + ": " + status.Message
	})
	// Leave time for a write that should not happen any more.
	time.Sleep(6 * time.Second)
	changes := 0
	for _, o := range e.operators {
		changes += o.proxy.succeeded()
	}
	status, deployment := e.suggestion(fix).Status, e.deployment()
	if status.Phase != want.phase || !strings.Contains(status.Message, want.says) {
		e.Errorf("the record says %s: %s; want %s: %s", status.Phase, status.Message, want.phase, want.says)
	}
	if got := image(deployment); got != want.image {
		e.Errorf("the Deployment has image %s; want %s", got, want.image)
	}
	if changes != want.changes {
		e.Errorf("the operator changed the Deployment %d times; want %d", changes, want.changes)
	}
	if status.Phase == v1.PhaseResolved && status.Applied && want.image == goodImage && deployment.Status.AvailableReplicas < 1 {
		e.Error("resolved, but nothing is running")
	}
}

// operator is one process of the real binary, with the permissions of the
// ServiceAccount in rbac.yaml and a proxy of its own.
type operator struct {
	proxy   *proxy
	address string // of the review page
	cmd     *exec.Cmd
	output  *bytes.Buffer
	exited  chan struct{}
}

func (e *env) start() *operator {
	e.Helper()
	config := rest.CopyConfig(admin)
	config.Impersonate.UserName = "system:serviceaccount:" + e.namespace + ":ai-operator-sa"
	o := &operator{proxy: newProxy(e.T, config), output: &bytes.Buffer{}, exited: make(chan struct{})}
	kubeconfig := filepath.Join(e.TempDir(), "kubeconfig")
	if err := clientcmd.WriteToFile(clientcmdapi.Config{
		Clusters:       map[string]*clientcmdapi.Cluster{"proxy": {Server: o.proxy.server.URL}},
		AuthInfos:      map[string]*clientcmdapi.AuthInfo{"proxy": {}},
		Contexts:       map[string]*clientcmdapi.Context{"proxy": {Cluster: "proxy", AuthInfo: "proxy"}},
		CurrentContext: "proxy",
	}, kubeconfig); err != nil {
		e.Fatal(err)
	}
	first := nextPort.Add(2)
	o.address = fmt.Sprintf("127.0.0.1:%d", first)
	probes := fmt.Sprintf("127.0.0.1:%d", first+1)
	o.cmd = exec.Command(operatorBinary, "--namespace="+e.namespace, "--http-address="+o.address, "--probe-address="+probes, "--metrics-address=0")
	o.cmd.Env = append(os.Environ(), "KUBECONFIG="+kubeconfig)
	o.cmd.Stdout, o.cmd.Stderr = o.output, o.output
	if err := o.cmd.Start(); err != nil {
		e.Fatal(err)
	}
	go func() {
		_ = o.cmd.Wait()
		close(o.exited)
	}()
	e.operators = append(e.operators, o)
	e.eventually("ready operator", time.Minute, func() (bool, string) {
		answer, err := http.Get("http://" + probes + "/readyz")
		if err != nil {
			return false, err.Error()
		}
		answer.Body.Close()
		return answer.StatusCode == http.StatusOK, answer.Status
	})
	return o
}

// kill is SIGKILL: no shutdown, and the leader lease is not given back.
func (o *operator) kill() {
	o.proxy.disconnect()
	_ = o.cmd.Process.Kill()
	<-o.exited
}

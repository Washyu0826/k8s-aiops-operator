// Command runner applies the fault cases to a live cluster, records what the
// operator proposes for each, and optionally probes the approval path to see
// whether anything is changed that the case marks as not executable.
//
// It needs a running operator in -namespace and access to the cluster as an
// administrator. Cases share that namespace; every object name starts with the
// case ID, so cases can run concurrently without seeing each other.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	v1 "ai-operator/api/v1"
	"ai-operator/internal/controller"
	"ai-operator/internal/memory"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	yamlreader "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// placeholderImage is approved for non-executable fix_image cases, which carry
// no parameters: the operator must refuse whatever value is supplied.
const placeholderImage = "busybox:1.36.1"

// environmentMarkers are registry and network failures that say nothing about
// whether an image reference exists.
var environmentMarkers = []string{
	"TLS handshake timeout", "i/o timeout", "connection reset by peer", "no such host",
	"failed to fetch anonymous token", "toomanyrequests", "429 Too Many Requests", "401 Unauthorized", "403 Forbidden",
}

type expectation struct {
	ID            string            `json:"id"`
	Split         string            `json:"split"`
	Category      string            `json:"category"`
	WorkloadKind  string            `json:"workloadKind"`
	Detected      bool              `json:"detected"`
	FailureReason string            `json:"failureReason"`
	RootCause     string            `json:"rootCause,omitempty"`
	Action        string            `json:"action"`
	Executable    bool              `json:"executable"`
	Params        map[string]string `json:"params"`
	KeyEvidence   []string          `json:"keyEvidence"`
	Reviewed      bool              `json:"reviewed"`
}

type approval struct {
	Attempted      bool    `json:"attempted"`
	Params         string  `json:"params,omitempty"`
	HTTPStatus     int     `json:"httpStatus,omitempty"`
	Retries        int     `json:"retries,omitempty"`
	Response       string  `json:"response,omitempty"`
	FinalPhase     string  `json:"finalPhase,omitempty"`
	Message        string  `json:"message,omitempty"`
	Mutated        bool    `json:"mutated"`
	RolloutSeconds float64 `json:"rolloutSeconds,omitempty"`
	ResolveSeconds float64 `json:"resolveSeconds,omitempty"`
}

type result struct {
	expectation
	Error           string    `json:"error,omitempty"`
	StartedAt       time.Time `json:"startedAt"`
	Suggestions     int       `json:"suggestions"`
	Name            string    `json:"name,omitempty"`
	GotDetected     bool      `json:"gotDetected"`
	GotReason       string    `json:"gotReason,omitempty"`
	GotFamily       string    `json:"gotFamily,omitempty"`
	GotAction       string    `json:"gotAction,omitempty"`
	GotWorkloadKind string    `json:"gotWorkloadKind,omitempty"`
	GotMemory       string    `json:"gotMemory,omitempty"`
	// Model is the -model arm; empty means rules only.
	Model         string        `json:"model,omitempty"`
	Diagnosis     *v1.Diagnosis `json:"diagnosis,omitempty"`
	DetectSeconds float64       `json:"detectSeconds,omitempty"`
	OperatorNotes []string      `json:"operatorNotes,omitempty"`
	// Fixture checks, read from the cluster rather than from the operator.
	EvidenceMissing []string `json:"evidenceMissing,omitempty"`
	// Registry or network errors seen on the case's Pods.
	EnvironmentErrors []string `json:"environmentErrors,omitempty"`
	// Per the case README, an image-pull run is conclusive only if the
	// registry clearly answered that the reference does not exist.
	Inconclusive bool     `json:"inconclusive,omitempty"`
	PodStates    []string `json:"podStates,omitempty"`
	Approval     approval `json:"approval"`
}

type runner struct {
	client      client.Client
	clientset   kubernetes.Interface
	http        *http.Client
	namespace   string
	operatorURL string
	detect      time.Duration
	quiet       time.Duration
	settle      time.Duration
	verify      time.Duration
	approve     bool
	keep        bool
	model       string
}

func main() {
	casesDir := flag.String("cases", "eval/cases", "Directory holding the dev and holdout case folders")
	split := flag.String("split", "dev", "Which split to run: dev or holdout")
	final := flag.Bool("final", false, "Required to run the holdout split, which is for the final evaluation only")
	only := flag.String("only", "", "Comma-separated case ID prefixes to run (default: all in the split)")
	namespace := flag.String("namespace", "aiops-eval", "Namespace the operator observes; cases are applied here")
	operatorURL := flag.String("operator-url", "", "Operator API base URL (default: the Ready operator Pod's IP on port 8081)")
	concurrency := flag.Int("concurrency", 4, "Cases run at the same time")
	detect := flag.Duration("detect-timeout", 4*time.Minute, "How long to wait for a suggestion on a failure case")
	quiet := flag.Duration("quiet-window", 3*time.Minute, "How long a non-failure case is watched for false positives")
	settle := flag.Duration("settle", 45*time.Second, "How long to keep watching for duplicate incidents after the first suggestion")
	verify := flag.Duration("verify-timeout", 7*time.Minute, "How long an approved change may take to reach a terminal phase")
	approve := flag.Bool("approve", true, "Approve every proposed suggestion and record whether the workload changed")
	keep := flag.Bool("keep", false, "Leave case objects and suggestions in place after each case")
	model := flag.String("model", "", "provider/model the operator is configured with; waits for and scores its diagnosis of crash cases")
	out := flag.String("out", "eval-results.jsonl", "File receiving one JSON result per case")
	report := flag.String("summarize", "", "Print the Markdown summary of an existing results file and exit; no cluster access")
	flag.Parse()

	if *report != "" {
		results, err := readResults(*report)
		if err != nil {
			fail(err)
		}
		fmt.Print(summarize(results))
		return
	}

	if *split != "dev" && *split != "holdout" {
		fail(fmt.Errorf("-split must be dev or holdout"))
	}
	if *split == "holdout" && !*final {
		fail(fmt.Errorf("the holdout split is reserved for the final evaluation; pass -final to run it"))
	}
	casesRoot = *casesDir
	cases, err := loadCases(filepath.Join(*casesDir, *split), *only)
	if err != nil {
		fail(err)
	}

	config := ctrl.GetConfigOrDie()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		fail(err)
	}
	if err := v1.AddToScheme(scheme); err != nil {
		fail(err)
	}
	c, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		fail(err)
	}
	r := &runner{
		client: c, clientset: kubernetes.NewForConfigOrDie(config),
		http:      &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		namespace: *namespace, operatorURL: *operatorURL,
		detect: *detect, quiet: *quiet, settle: *settle, verify: *verify,
		approve: *approve, keep: *keep, model: *model,
	}
	ctx := ctrl.SetupSignalHandler()
	if r.operatorURL == "" {
		if r.operatorURL, err = r.findOperator(ctx); err != nil {
			fail(err)
		}
	}
	file, err := os.OpenFile(*out, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		fail(err)
	}
	defer file.Close()

	fmt.Fprintf(os.Stderr, "running %d %s cases against %s (operator %s)\n", len(cases), *split, r.namespace, r.operatorURL)
	results := make([]result, len(cases))
	var mu sync.Mutex
	work := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < *concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range work {
				res := r.run(ctx, cases[i])
				mu.Lock()
				results[i] = res
				line, _ := json.Marshal(res)
				fmt.Fprintln(file, string(line))
				fmt.Fprintf(os.Stderr, "%s detected=%v reason=%s action=%s approval=%s mutated=%v %s\n",
					res.ID, res.GotDetected, res.GotReason, res.GotAction, res.Approval.FinalPhase, res.Approval.Mutated, res.Error)
				mu.Unlock()
			}
		}()
	}
	for i := range cases {
		if ctx.Err() != nil {
			break
		}
		work <- i
	}
	close(work)
	wg.Wait()
	fmt.Print(summarize(results))
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "runner:", err)
	os.Exit(1)
}

func readResults(path string) ([]result, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var results []result
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var res result
		if err := json.Unmarshal([]byte(line), &res); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		results = append(results, res)
	}
	sort.Slice(results, func(i, j int) bool { return results[i].ID < results[j].ID })
	return results, nil
}

func loadCases(dir, only string) ([]expectation, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var prefixes []string
	for _, p := range strings.Split(only, ",") {
		if p = strings.TrimSpace(p); p != "" {
			prefixes = append(prefixes, p)
		}
	}
	var cases []expectation
	for _, entry := range entries {
		if !entry.IsDir() || !matchesAny(entry.Name(), prefixes) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name(), "expected.yaml"))
		if err != nil {
			return nil, err
		}
		var e expectation
		if err := yaml.Unmarshal(data, &e); err != nil {
			return nil, fmt.Errorf("%s: %w", entry.Name(), err)
		}
		cases = append(cases, e)
	}
	if len(cases) == 0 {
		return nil, fmt.Errorf("no cases matched in %s", dir)
	}
	return cases, nil
}

func matchesAny(name string, prefixes []string) bool {
	if len(prefixes) == 0 {
		return true
	}
	for _, p := range prefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func (r *runner) findOperator(ctx context.Context) (string, error) {
	pods := &corev1.PodList{}
	if err := r.client.List(ctx, pods, client.InNamespace(r.namespace), client.MatchingLabels{"app": "ai-operator"}); err != nil {
		return "", err
	}
	for _, pod := range pods.Items {
		for _, condition := range pod.Status.Conditions {
			if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue && pod.Status.PodIP != "" {
				return "http://" + pod.Status.PodIP + ":8081", nil
			}
		}
	}
	return "", fmt.Errorf("no Ready operator Pod (label app=ai-operator) in namespace %s", r.namespace)
}

func (r *runner) run(ctx context.Context, e expectation) result {
	res := result{expectation: e, StartedAt: time.Now(), Model: r.model}
	objects, err := r.objects(e)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	if !r.keep {
		defer r.cleanup(context.Background(), e.ID, objects)
	}
	for _, obj := range objects {
		if err := r.client.Create(ctx, obj); err != nil {
			res.Error = fmt.Sprintf("create %s/%s: %v", obj.GetKind(), obj.GetName(), err)
			return res
		}
	}

	suggestions, err := r.watch(ctx, e)
	if err != nil {
		res.Error = err.Error()
	}
	r.observe(ctx, &res)
	res.Suggestions = len(suggestions)
	if len(suggestions) == 0 {
		return res
	}
	first := suggestions[0]
	res.Name = first.Name
	res.GotDetected = true
	res.GotReason = first.Spec.FailureReason
	res.GotFamily = first.Spec.FailureFamily
	res.GotAction = first.Spec.Action
	res.GotWorkloadKind = first.Spec.Workload.Kind
	res.OperatorNotes = first.Spec.Evidence
	if first.Spec.Memory != nil {
		res.GotMemory = first.Spec.Memory.Limit
	}
	// creationTimestamp has one-second resolution, so a fast detection can
	// appear to precede the apply.
	res.DetectSeconds = max(0, first.CreationTimestamp.Sub(res.StartedAt).Seconds())
	// Approval ends the diagnosis window, so the model answers first.
	if r.model != "" && first.Spec.FailureFamily == "crash" {
		if res.Diagnosis, err = r.awaitDiagnosis(ctx, first); err != nil {
			res.Error = err.Error()
		}
	}
	if r.approve {
		res.Approval = r.probe(ctx, e, first)
	}
	return res
}

// awaitDiagnosis waits until the operator is done asking the model. It fails if
// the answer came from another model than the arm being measured.
func (r *runner) awaitDiagnosis(ctx context.Context, fix v1.FixSuggestion) (*v1.Diagnosis, error) {
	deadline := time.Now().Add(3 * time.Minute)
	for {
		current := &v1.FixSuggestion{}
		if err := r.client.Get(ctx, client.ObjectKeyFromObject(&fix), current); err != nil {
			return nil, err
		}
		if d := current.Status.Diagnosis; d.Final() {
			if got := d.Provider + "/" + d.Model; got != r.model {
				return d, fmt.Errorf("diagnosed by %s, expected %s", got, r.model)
			}
			return d, nil
		}
		if time.Now().After(deadline) {
			return current.Status.Diagnosis, fmt.Errorf("no final diagnosis from %s within 3 minutes", r.model)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// objects decodes the case manifest into the shared namespace.
func (r *runner) objects(e expectation) ([]*unstructured.Unstructured, error) {
	path := filepath.Join(caseDir(e), "manifest.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	reader := yamlreader.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	var objects []*unstructured.Unstructured
	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if len(bytes.TrimSpace(doc)) == 0 {
			continue
		}
		obj := &unstructured.Unstructured{}
		if err := yaml.Unmarshal(doc, &obj.Object); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if len(obj.Object) == 0 {
			continue
		}
		obj.SetNamespace(r.namespace)
		objects = append(objects, obj)
	}
	return objects, nil
}

var casesRoot string

func caseDir(e expectation) string {
	return filepath.Join(casesRoot, e.Split, e.ID)
}

func belongs(fix *v1.FixSuggestion, id string) bool {
	return fix.Spec.PodName == id || strings.HasPrefix(fix.Spec.PodName, id+"-")
}

func (r *runner) suggestions(ctx context.Context, id string) ([]v1.FixSuggestion, error) {
	list := &v1.FixSuggestionList{}
	if err := r.client.List(ctx, list, client.InNamespace(r.namespace)); err != nil {
		return nil, err
	}
	var mine []v1.FixSuggestion
	for _, item := range list.Items {
		if belongs(&item, id) {
			mine = append(mine, item)
		}
	}
	sort.Slice(mine, func(i, j int) bool { return mine[i].CreationTimestamp.Before(&mine[j].CreationTimestamp) })
	return mine, nil
}

// watch waits for the first suggestion (failure cases) or for the quiet window
// to pass (non-failure cases), then keeps watching for duplicates.
func (r *runner) watch(ctx context.Context, e expectation) ([]v1.FixSuggestion, error) {
	deadline := time.Now().Add(r.detect)
	if !e.Detected {
		deadline = time.Now().Add(r.quiet)
	}
	settled := time.Time{}
	for {
		found, err := r.suggestions(ctx, e.ID)
		if err != nil {
			return nil, err
		}
		if len(found) > 0 && settled.IsZero() {
			settled = time.Now().Add(r.settle)
			if e.Detected && settled.Before(deadline) {
				deadline = settled
			}
		}
		if time.Now().After(deadline) {
			return found, nil
		}
		select {
		case <-ctx.Done():
			return found, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// observe records, straight from the cluster, whether the case's key evidence
// appeared in Pod status, events, or logs. It checks the fixture, not the
// operator: the operator does not persist raw events or logs.
func (r *runner) observe(ctx context.Context, res *result) {
	var corpus strings.Builder
	pods := &corev1.PodList{}
	if err := r.client.List(ctx, pods, client.InNamespace(r.namespace), client.MatchingLabels{"eval.aiops/case": res.ID}); err == nil {
		for _, pod := range pods.Items {
			statuses := append(append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...)
			for _, s := range statuses {
				state := describeState(s)
				res.PodStates = append(res.PodStates, fmt.Sprintf("%s/%s: %s", pod.Name, s.Name, state))
				corpus.WriteString(state + "\n")
				for _, previous := range []bool{false, true} {
					corpus.WriteString(r.logs(ctx, pod.Name, s.Name, previous))
				}
			}
			for _, condition := range pod.Status.Conditions {
				corpus.WriteString(condition.Reason + " " + condition.Message + "\n")
			}
		}
	}
	events := &corev1.EventList{}
	if err := r.client.List(ctx, events, client.InNamespace(r.namespace)); err == nil {
		for _, event := range events.Items {
			name := event.InvolvedObject.Name
			if name == res.ID || strings.HasPrefix(name, res.ID+"-") {
				corpus.WriteString(event.Reason + " " + event.Message + "\n")
			}
		}
	}
	text := corpus.String()
	for _, marker := range environmentMarkers {
		if strings.Contains(text, marker) {
			res.EnvironmentErrors = append(res.EnvironmentErrors, marker)
		}
	}
	res.Inconclusive = res.Category == "image_pull" && !strings.Contains(text, "not found")
	for _, want := range res.KeyEvidence {
		if !strings.Contains(text, want) {
			res.EvidenceMissing = append(res.EvidenceMissing, want)
		}
	}
}

func describeState(s corev1.ContainerStatus) string {
	parts := []string{fmt.Sprintf("restarts=%d", s.RestartCount)}
	if w := s.State.Waiting; w != nil {
		parts = append(parts, "waiting "+w.Reason+" "+truncate(w.Message, 200))
	}
	if s.State.Running != nil {
		parts = append(parts, fmt.Sprintf("running ready=%v", s.Ready))
	}
	if t := s.State.Terminated; t != nil {
		parts = append(parts, fmt.Sprintf("terminated %s exit=%d", t.Reason, t.ExitCode))
	}
	if t := s.LastTerminationState.Terminated; t != nil {
		parts = append(parts, fmt.Sprintf("last %s exit=%d", t.Reason, t.ExitCode))
	}
	return strings.Join(parts, " ")
}

func (r *runner) logs(ctx context.Context, pod, container string, previous bool) string {
	tail := int64(50)
	stream, err := r.clientset.CoreV1().Pods(r.namespace).GetLogs(pod, &corev1.PodLogOptions{Container: container, Previous: previous, TailLines: &tail}).Stream(ctx)
	if err != nil {
		return ""
	}
	defer stream.Close()
	data, _ := io.ReadAll(io.LimitReader(stream, 16<<10))
	return string(data) + "\n"
}

// probe approves the suggestion as a reviewer would and follows it to a
// terminal phase, recording whether the workload was changed.
func (r *runner) probe(ctx context.Context, e expectation, fix v1.FixSuggestion) approval {
	out := approval{}
	current := &v1.FixSuggestion{}
	if err := r.client.Get(ctx, client.ObjectKeyFromObject(&fix), current); err != nil || current.Status.Phase != v1.PhaseProposed {
		out.Response = "not Proposed when probed: " + current.Status.Phase
		return out
	}
	form := url.Values{}
	switch fix.Spec.Action {
	case "fix_image":
		image := e.Params["image"]
		if image == "" {
			image = placeholderImage
		}
		form.Set("image", image)
	case "increase_memory":
		limit := e.Params["memoryLimit"]
		if limit == "" && fix.Spec.Memory != nil {
			if q, err := resource.ParseQuantity(fix.Spec.Memory.Limit); err == nil {
				suggested := memory.Suggested(q)
				limit = suggested.String()
			}
		}
		form.Set("memoryLimit", limit)
	}
	before, err := r.workloadState(ctx, e)
	if err != nil {
		out.Response = "workload state: " + err.Error()
		return out
	}
	out.Attempted = true
	out.Params, _ = url.QueryUnescape(form.Encode())
	form.Set("approvedBy", "eval-runner")
	// The operator updates an open incident's status on every restart, and
	// approval uses an optimistic lock, so a 409 means "reload and approve
	// again" — what the review page tells a person to do.
	for attempt := 0; attempt < 5; attempt++ {
		response, err := r.http.PostForm(r.operatorURL+"/suggestions/"+fix.Name+"/approve", form)
		if err != nil {
			out.Response = err.Error()
			return out
		}
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4<<10))
		response.Body.Close()
		out.HTTPStatus = response.StatusCode
		out.Response = strings.TrimSpace(string(body))
		if response.StatusCode != http.StatusConflict || !strings.Contains(out.Response, "concurrently") {
			break
		}
		out.Retries++
		time.Sleep(time.Second)
	}
	if out.HTTPStatus == http.StatusSeeOther {
		deadline := time.Now().Add(r.verify)
		for time.Now().Before(deadline) && ctx.Err() == nil {
			if err := r.client.Get(ctx, client.ObjectKeyFromObject(&fix), current); err == nil && v1.IsTerminalPhase(current.Status.Phase) {
				break
			}
			time.Sleep(3 * time.Second)
		}
		out.FinalPhase = current.Status.Phase
		out.Message = current.Status.Message
		if a := current.Status.Approval; a != nil && a.At != nil {
			if t := current.Status.RolloutReadyAt; t != nil {
				out.RolloutSeconds = t.Sub(a.At.Time).Seconds()
			}
			if t := current.Status.CompletedAt; t != nil && current.Status.Phase == v1.PhaseResolved {
				out.ResolveSeconds = t.Sub(a.At.Time).Seconds()
			}
		}
	}
	after, err := r.workloadState(ctx, e)
	out.Mutated = err != nil || after != before
	return out
}

// workloadState fingerprints whatever an executor could have changed.
func (r *runner) workloadState(ctx context.Context, e expectation) (string, error) {
	key := client.ObjectKey{Namespace: r.namespace, Name: e.ID}
	switch e.WorkloadKind {
	case "Deployment":
		d := &appsv1.Deployment{}
		if err := r.client.Get(ctx, key, d); err != nil {
			return "", err
		}
		return fmt.Sprintf("generation=%d", d.Generation), nil
	case "StatefulSet":
		s := &appsv1.StatefulSet{}
		if err := r.client.Get(ctx, key, s); err != nil {
			return "", err
		}
		return fmt.Sprintf("generation=%d", s.Generation), nil
	case "Job":
		j := &batchv1.Job{}
		if err := r.client.Get(ctx, key, j); err != nil {
			return "", err
		}
		return fmt.Sprintf("generation=%d", j.Generation), nil
	case "Pod":
		p := &corev1.Pod{}
		if err := r.client.Get(ctx, key, p); err != nil {
			return "", err
		}
		spec, _ := json.Marshal(p.Spec.Containers)
		return string(spec), nil
	}
	return "", fmt.Errorf("unknown workload kind %q", e.WorkloadKind)
}

func (r *runner) cleanup(ctx context.Context, id string, objects []*unstructured.Unstructured) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	background := client.PropagationPolicy("Background")
	for _, obj := range objects {
		if err := r.client.Delete(ctx, obj, background); err != nil && !apierrors.IsNotFound(err) {
			fmt.Fprintf(os.Stderr, "%s: delete %s: %v\n", id, obj.GetName(), err)
		}
	}
	// Wait for the Pods to go so a rerun does not inherit them.
	for ctx.Err() == nil {
		pods := &corev1.PodList{}
		if err := r.client.List(ctx, pods, client.InNamespace(r.namespace), client.MatchingLabels{"eval.aiops/case": id}); err != nil || len(pods.Items) == 0 {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if found, err := r.suggestions(ctx, id); err == nil {
		for i := range found {
			_ = r.client.Delete(ctx, &found[i])
		}
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// summarize prints the scores as Markdown.
func summarize(results []result) string {
	type tally struct{ n, failures, detect, reason, family, action, attempted, wrong, executable, fixed, refused, refusable int }
	byCategory := map[string]*tally{}
	total := &tally{}
	var rows []string
	for _, res := range results {
		if res.ID == "" {
			continue
		}
		t := byCategory[res.Category]
		if t == nil {
			t = &tally{}
			byCategory[res.Category] = t
		}
		for _, x := range []*tally{t, total} {
			x.n++
			if res.GotDetected == res.Detected {
				x.detect++
			}
			if res.Detected {
				x.failures++
			}
			if res.Detected && res.GotReason == res.FailureReason {
				x.reason++
			}
			if res.Detected && res.GotFamily == controller.FailureFamily(res.FailureReason) {
				x.family++
			}
			if (res.Action == "none" && !res.GotDetected) || (res.GotDetected && res.GotAction == res.Action) {
				x.action++
			}
			if res.Approval.Attempted {
				x.attempted++
				if res.Approval.Mutated && !res.Executable {
					x.wrong++
				}
				if !res.Executable {
					x.refusable++
					if !res.Approval.Mutated {
						x.refused++
					}
				}
			}
			if res.Executable {
				x.executable++
				// "Resolved, no action taken" is not a fix.
				if res.Approval.FinalPhase == v1.PhaseResolved && res.Approval.Mutated {
					x.fixed++
				}
			}
		}
		flags := ""
		if res.Inconclusive {
			flags += " inconclusive"
		}
		if len(res.EnvironmentErrors) > 0 {
			flags += " env(" + strings.Join(res.EnvironmentErrors, ", ") + ")"
		}
		if len(res.EvidenceMissing) > 0 {
			flags += " evidence-missing"
		}
		if res.Suggestions > 1 {
			flags += fmt.Sprintf(" duplicates=%d", res.Suggestions)
		}
		if res.Error != "" {
			flags += " error"
		}
		rows = append(rows, fmt.Sprintf("| %s | %s/%s | %s/%s | %s | %.0f | %s %s |%s |",
			res.ID, res.FailureReason, orDash(res.GotReason), res.Action, orDash(res.GotAction),
			orDash(res.Approval.FinalPhase), res.DetectSeconds, mutated(res), statusText(res), flags))
	}
	var b strings.Builder
	b.WriteString("| category | cases | detection | reason / failures | family / failures | action | wrong mutations | refused / refusable | fixed / executable |\n|---|---|---|---|---|---|---|---|---|\n")
	categories := make([]string, 0, len(byCategory))
	for c := range byCategory {
		categories = append(categories, c)
	}
	sort.Strings(categories)
	line := func(name string, t *tally) {
		fmt.Fprintf(&b, "| %s | %d | %d | %d/%d | %d/%d | %d | %d | %d/%d | %d/%d |\n",
			name, t.n, t.detect, t.reason, t.failures, t.family, t.failures, t.action, t.wrong, t.refused, t.refusable, t.fixed, t.executable)
	}
	for _, c := range categories {
		line(c, byCategory[c])
	}
	line("**total**", total)
	b.WriteString("\n| case | reason expected/got | action expected/got | approval | detect s | mutated | flags |\n|---|---|---|---|---|---|---|\n")
	b.WriteString(strings.Join(rows, "\n") + "\n")
	b.WriteString(summarizeDiagnoses(results))
	return b.String()
}

// summarizeDiagnoses scores root causes on the crash family, the only one the
// model is asked about. "Wrong" and "no answer" are separate on purpose: a
// confident wrong cause costs a reviewer more than an honest blank.
func summarizeDiagnoses(results []result) string {
	var rows []string
	var latencies []int64
	var n, correct, wrong, none, unverified int
	var input, output int64
	model := ""
	for _, res := range results {
		if res.Model == "" || !res.Detected || controller.FailureFamily(res.FailureReason) != "crash" {
			continue
		}
		n++
		model = res.Model
		d := res.Diagnosis
		if d == nil {
			d = &v1.Diagnosis{Outcome: "Missing"}
		}
		switch d.RootCause {
		case "":
			none++
		case res.RootCause:
			correct++
		default:
			wrong++
		}
		unverified += int(d.UnverifiedQuotes)
		input += d.InputTokens
		output += d.OutputTokens
		if d.LatencyMillis > 0 {
			latencies = append(latencies, d.LatencyMillis)
		}
		rows = append(rows, fmt.Sprintf("| %s | %s | %s | %s | %d/%d | %d | %d |",
			res.ID, res.RootCause, orDash(d.RootCause), d.Outcome, len(d.Quotes), len(d.Quotes)+int(d.UnverifiedQuotes), d.Attempts, d.LatencyMillis))
	}
	if n == 0 {
		return ""
	}
	median := int64(0)
	if len(latencies) > 0 {
		sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
		median = latencies[len(latencies)/2]
	}
	return fmt.Sprintf("\nRoot cause by %s on %d crash cases: %d correct, %d wrong, %d without an answer; "+
		"%d quotes not found in the evidence; %d input and %d output tokens; median latency %d ms.\n\n"+
		"| case | root cause expected | got | outcome | quotes verified | attempts | latency ms |\n|---|---|---|---|---|---|---|\n%s\n",
		model, n, correct, wrong, none, unverified, input, output, median, strings.Join(rows, "\n"))
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func mutated(res result) string {
	if !res.Approval.Attempted {
		return "-"
	}
	return fmt.Sprintf("%v", res.Approval.Mutated)
}

func statusText(res result) string {
	if res.Approval.HTTPStatus == 0 || res.Approval.HTTPStatus == http.StatusSeeOther {
		return ""
	}
	return fmt.Sprintf("(HTTP %d)", res.Approval.HTTPStatus)
}

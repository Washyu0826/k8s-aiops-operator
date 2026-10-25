package eval

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	v1 "ai-operator/api/v1"
	"ai-operator/internal/memory"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	yamlreader "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

type expectation struct {
	ID             string            `json:"id"`
	Split          string            `json:"split"`
	Category       string            `json:"category"`
	Title          string            `json:"title"`
	WorkloadKind   string            `json:"workloadKind"`
	Detected       *bool             `json:"detected"`
	FailureReason  string            `json:"failureReason"`
	RootCause      string            `json:"rootCause"`
	Action         string            `json:"action"`
	Executable     *bool             `json:"executable"`
	RefusalReason  string            `json:"refusalReason"`
	Params         map[string]string `json:"params"`
	KeyEvidence    []string          `json:"keyEvidence"`
	NativeRecovery string            `json:"nativeRecovery"`
	Reviewed       *bool             `json:"reviewed"`
	Notes          string            `json:"notes"`
}

var caseID = regexp.MustCompile(`^([0-9]{3})-[a-z0-9]+(?:-[a-z0-9]+)*$`)
var tagPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
var repositoryPattern = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*$`)
var digestPattern = regexp.MustCompile(`^sha256:[a-fA-F0-9]{64}$`)

func oneOf(value, values string) bool {
	for _, candidate := range strings.Fields(values) {
		if value == candidate {
			return true
		}
	}
	return false
}

func validateImage(image string) error {
	if strings.TrimSpace(image) != image || image == "" {
		return fmt.Errorf("image is empty or padded")
	}
	ref, digest, hasDigest := strings.Cut(image, "@")
	if hasDigest && !digestPattern.MatchString(digest) {
		return fmt.Errorf("invalid sha256 digest: %q", image)
	}
	lastSlash := strings.LastIndex(ref, "/")
	lastColon := strings.LastIndex(ref, ":")
	tag := ""
	if lastColon > lastSlash {
		tag = ref[lastColon+1:]
		ref = ref[:lastColon]
		if !tagPattern.MatchString(tag) || strings.EqualFold(tag, "latest") {
			return fmt.Errorf("invalid or latest tag: %q", image)
		}
	}
	if tag == "" && !hasDigest {
		return fmt.Errorf("image lacks a tag or digest: %q", image)
	}
	registry := "docker.io"
	repository := ref
	if first, rest, found := strings.Cut(ref, "/"); found && (strings.ContainsAny(first, ".:") || first == "localhost") {
		registry, repository = first, rest
	}
	if !oneOf(registry, "docker.io registry.k8s.io ghcr.io quay.io") {
		return fmt.Errorf("registry is not allowed: %q", registry)
	}
	if !repositoryPattern.MatchString(repository) {
		return fmt.Errorf("invalid repository: %q", repository)
	}
	return nil
}

func TestCases(t *testing.T) {
	entries, err := os.ReadDir("cases")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("cases must contain exactly dev and holdout, got %d entries", len(entries))
	}
	counts, negatives := map[string]int{}, map[string]int{}
	seen, numbers := map[string]bool{}, map[string]bool{}
	unreviewed := 0
	for _, split := range []string{"dev", "holdout"} {
		dirs, err := os.ReadDir(filepath.Join("cases", split))
		if err != nil {
			t.Fatal(err)
		}
		for _, dir := range dirs {
			if !dir.IsDir() {
				t.Errorf("unexpected file in %s: %s", split, dir.Name())
				continue
			}
			id := dir.Name()
			match := caseID.FindStringSubmatch(id)
			if match == nil {
				t.Errorf("invalid case id %q", id)
				continue
			}
			if seen[id] || numbers[match[1]] {
				t.Errorf("duplicate id or numeric prefix: %s", id)
			}
			seen[id], numbers[match[1]] = true, true
			counts[split]++
			t.Run(split+"/"+id, func(t *testing.T) {
				path := filepath.Join("cases", split, id)
				files, err := os.ReadDir(path)
				if err != nil {
					t.Fatal(err)
				}
				if len(files) != 2 {
					t.Errorf("case must contain exactly manifest.yaml and expected.yaml")
				}
				data, err := os.ReadFile(filepath.Join(path, "expected.yaml"))
				if err != nil {
					t.Fatal(err)
				}
				var e expectation
				if err := yaml.UnmarshalStrict(data, &e); err != nil {
					t.Fatalf("expected.yaml: %v", err)
				}
				var fields map[string]interface{}
				if err := yaml.UnmarshalStrict(data, &fields); err != nil {
					t.Fatal(err)
				}
				for _, field := range strings.Fields("id split category title workloadKind detected failureReason rootCause action executable refusalReason params keyEvidence nativeRecovery reviewed notes") {
					if _, ok := fields[field]; !ok {
						t.Errorf("missing expected field %s", field)
					}
				}
				if e.ID != id || e.Split != split {
					t.Errorf("id/split do not match directory")
				}
				validateExpectation(t, e)
				if e.Executable != nil && !*e.Executable {
					negatives[split]++
				}
				if e.Reviewed != nil && !*e.Reviewed {
					unreviewed++
				}
				validateManifest(t, filepath.Join(path, "manifest.yaml"), e)
			})
		}
	}
	for split, want := range map[string]int{"dev": 45, "holdout": 15} {
		if counts[split] != want {
			t.Errorf("%s: got %d cases, want %d", split, counts[split], want)
		}
	}
	for split, minimum := range map[string]int{"dev": 12, "holdout": 4} {
		if negatives[split] < minimum {
			t.Errorf("%s: got %d negatives, need at least %d", split, negatives[split], minimum)
		}
	}
	for n := 1; n <= 60; n++ {
		if !numbers[fmt.Sprintf("%03d", n)] {
			t.Errorf("missing numeric id %03d", n)
		}
	}
	t.Logf("%d cases remain reviewed: false", unreviewed)
}

func validateExpectation(t *testing.T, e expectation) {
	t.Helper()
	for field, pair := range map[string][2]string{
		"category":       {e.Category, "image_pull oom crash config scheduling init_probe not_a_failure"},
		"workloadKind":   {e.WorkloadKind, "Deployment Pod Job StatefulSet"},
		"rootCause":      {e.RootCause, "image_reference_invalid image_pull_auth_missing memory_limit_too_low memory_limit_missing app_bad_command app_missing_env app_exits_error missing_configmap missing_secret invalid_probe init_container_failure insufficient_resources node_selector_mismatch taint_not_tolerated transient_recovers not_a_failure ambiguous"},
		"action":         {e.Action, "fix_image increase_memory investigate none"},
		"nativeRecovery": {e.NativeRecovery, "never recovers"},
	} {
		if !oneOf(pair[0], pair[1]) {
			t.Errorf("invalid %s: %q", field, pair[0])
		}
	}
	if strings.TrimSpace(e.Title) == "" || strings.TrimSpace(e.Notes) == "" {
		t.Error("title and notes must be nonempty")
	}
	if e.Detected == nil || e.Executable == nil || e.Reviewed == nil {
		t.Fatal("detected, executable and reviewed must be booleans")
	}
	if *e.Detected {
		if !oneOf(e.FailureReason, "ImagePullFailure CrashLoopBackOff OOMKilled CreateContainerConfigError CreateContainerError RunContainerError Error PodFailed DeadlineExceeded Unschedulable") && !regexp.MustCompile(`^ExitCode[1-9][0-9]*$`).MatchString(e.FailureReason) {
			t.Errorf("unsupported failureReason: %q", e.FailureReason)
		}
	} else if e.FailureReason != "" {
		t.Error("undetected cases must have an empty failureReason")
	}
	if len(e.KeyEvidence) == 0 {
		t.Error("keyEvidence must contain at least one fragment")
	}
	for _, evidence := range e.KeyEvidence {
		if strings.TrimSpace(evidence) == "" {
			t.Error("keyEvidence contains an empty fragment")
		}
	}
	if *e.Executable {
		if !*e.Detected || e.WorkloadKind != "Deployment" || e.RefusalReason != "" {
			t.Error("executable cases require a detected Deployment failure and no refusal")
		}
		switch e.Action {
		case "fix_image":
			if len(e.Params) != 1 {
				t.Error("fix_image requires only params.image")
			}
			if err := validateImage(e.Params["image"]); err != nil {
				t.Errorf("params.image: %v", err)
			}
		case "increase_memory":
			if len(e.Params) != 1 {
				t.Error("increase_memory requires only params.memoryLimit")
			}
			q, err := resource.ParseQuantity(e.Params["memoryLimit"])
			if err != nil || q.Sign() <= 0 {
				t.Error("params.memoryLimit must be a positive quantity")
			}
		default:
			t.Errorf("action %q cannot be executable", e.Action)
		}
	} else {
		if !oneOf(e.RefusalReason, "no_deployment_owner unsupported_workload_kind missing_pull_secret no_memory_limit requires_code_change ambiguous_evidence transient not_a_failure") {
			t.Errorf("invalid refusalReason: %q", e.RefusalReason)
		}
		if len(e.Params) != 0 {
			t.Error("nonexecutable cases must not supply approval parameters")
		}
	}
}

func validateManifest(t *testing.T, path string, e expectation) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	reader := yamlreader.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	objects, workloads := 0, 0
	for {
		doc, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(bytes.TrimSpace(doc)) == 0 {
			t.Error("empty manifest document")
			continue
		}
		var obj unstructured.Unstructured
		if err := yaml.UnmarshalStrict(doc, &obj.Object); err != nil {
			t.Fatalf("manifest yaml: %v", err)
		}
		objects++
		if obj.GetAPIVersion() == "" || obj.GetKind() == "" || obj.GetName() == "" {
			t.Error("object requires apiVersion, kind and metadata.name")
		}
		checkMetadata(t, obj.Object, e.ID)
		var spec map[string]interface{}
		switch obj.GetKind() {
		case "Pod":
			workloads++
			spec, _, err = unstructured.NestedMap(obj.Object, "spec")
		case "Deployment", "StatefulSet", "Job":
			workloads++
			template, found, getErr := unstructured.NestedMap(obj.Object, "spec", "template")
			if getErr != nil || !found {
				t.Fatal("workload has no pod template")
			}
			checkMetadata(t, template, e.ID)
			spec, _, err = unstructured.NestedMap(template, "spec")
			if obj.GetKind() != "Job" {
				replicas, found, getErr := unstructured.NestedFieldNoCopy(obj.Object, "spec", "replicas")
				if getErr != nil || !found || fmt.Sprint(replicas) != "1" {
					t.Error("workload replicas must be 1")
				}
				selector, _, getErr := unstructured.NestedStringMap(obj.Object, "spec", "selector", "matchLabels")
				if getErr != nil || selector["eval.aiops/case"] != e.ID {
					t.Error("workload selector must match the case label")
				}
			}
		case "Service":
			if problems := validation.IsDNS1035Label(obj.GetName()); len(problems) != 0 {
				t.Errorf("invalid service name: %v", problems)
			}
			continue
		case "ConfigMap", "Secret":
			continue
		default:
			t.Fatalf("unsupported manifest kind %q", obj.GetKind())
		}
		if err != nil {
			t.Fatal(err)
		}
		if obj.GetKind() != e.WorkloadKind {
			t.Errorf("workload kind %s differs from expected %s", obj.GetKind(), e.WorkloadKind)
		}
		var pod corev1.PodSpec
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(spec, &pod); err != nil {
			t.Fatalf("invalid pod spec: %v", err)
		}
		if len(pod.Containers) == 0 {
			t.Error("pod needs a container")
		}
		containers := append(append([]corev1.Container{}, pod.InitContainers...), pod.Containers...)
		for _, c := range containers {
			if err := validateImage(c.Image); err != nil {
				t.Errorf("container %s: %v", c.Name, err)
			}
			for name, limit := range map[corev1.ResourceName]string{corev1.ResourceCPU: "50m", corev1.ResourceMemory: "64Mi"} {
				q, found := c.Resources.Requests[name]
				if !found {
					t.Errorf("container %s lacks %s request", c.Name, name)
				}
				if q.Sign() < 0 || (e.Category != "scheduling" && q.Cmp(resource.MustParse(limit)) > 0) {
					t.Errorf("container %s request %s exceeds budget", c.Name, name)
				}
			}
			if *e.Executable && e.Action == "increase_memory" {
				old, found := c.Resources.Limits[corev1.ResourceMemory]
				next, parseErr := resource.ParseQuantity(e.Params["memoryLimit"])
				if !found || old.Sign() <= 0 || parseErr != nil || next.Cmp(old) <= 0 {
					t.Error("memory repair must increase an existing positive limit")
				}
				// The expected value must be one the approval API would accept.
				if plan, err := memory.NewPlan(v1.MemoryResources{Limit: old.String()}, e.Params["memoryLimit"], 1); err != nil {
					t.Error(err)
				} else if err := plan.Validate(nil, nil); err != nil {
					t.Errorf("params.memoryLimit violates the memory policy: %v", err)
				}
			}
		}
	}
	if objects == 0 || workloads != 1 {
		t.Errorf("manifest needs exactly one workload; objects=%d workloads=%d", objects, workloads)
	}
}

func checkMetadata(t *testing.T, obj map[string]interface{}, id string) {
	t.Helper()
	if _, found, err := unstructured.NestedFieldNoCopy(obj, "metadata", "namespace"); found || err != nil {
		t.Error("metadata.namespace must be omitted")
	}
	labels, found, err := unstructured.NestedStringMap(obj, "metadata", "labels")
	if err != nil || !found || labels["eval.aiops/case"] != id {
		t.Error("metadata.labels must contain the matching eval.aiops/case")
	}
}

func TestValidateImage(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	for _, image := range []string{"nginx:1.27-alpine", "docker.io/library/busybox:1.36.1", "registry.k8s.io/pause:3.10", "ghcr.io/org/image:v1", "quay.io/org/image@" + digest, "alpine:3.20@" + digest} {
		if err := validateImage(image); err != nil {
			t.Errorf("valid image %q: %v", image, err)
		}
	}
	for _, image := range []string{"", "nginx", "nginx:latest", "nginx:LATEST", "nginx:latest@" + digest, "nginx:", "nginx:bad tag", "nginx@sha256:abc", "nginx@@" + digest, "example.org/image:v1", "localhost:5000/image:v1", "registry.k8s.io/image", "docker.io:443/image:v1", "UPPER/image:v1", "/image:v1"} {
		if err := validateImage(image); err == nil {
			t.Errorf("invalid image accepted: %q", image)
		}
	}
}

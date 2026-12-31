// Command demo serves the review page with invented incidents, so it can be
// tried and changed without a cluster. Approvals go through the real handlers;
// what the operator does next is only acted out.
//
//	go run ./web/demo
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"ai-operator/ai"
	v1 "ai-operator/api/v1"
	"ai-operator/internal/controller"
	"ai-operator/web"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	namespace = "shop"
	soak      = 40 * time.Second
	rollout   = 8 * time.Second
)

var started = time.Now()

func ago(d time.Duration) *metav1.Time {
	t := metav1.NewTime(started.Add(-d))
	return &t
}

func incident(name, kind, workload, reason, family string, age time.Duration, pods int32) *v1.FixSuggestion {
	advice := ai.Diagnose(ai.Input{Reason: reason, Events: "x", Logs: "x"})
	pod := workload + "-6f7c9d5b8-x2k4p"
	fix := &v1.FixSuggestion{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, CreationTimestamp: *ago(age)},
		Spec: v1.FixSuggestionSpec{
			Problem: advice.Problem, Reason: advice.Reason, Suggestion: advice.Suggestion, Action: advice.Action, Evidence: advice.Evidence,
			PodName: pod, PodNamespace: namespace, PodUID: name, ContainerName: "app", FailureReason: reason, FailureFamily: family,
			Workload: v1.WorkloadRef{Kind: kind, Name: workload, UID: workload},
		},
		Status: v1.FixSuggestionStatus{Phase: v1.PhaseProposed, Occurrences: pods},
	}
	for i := int32(0); i < pods; i++ {
		fix.Status.AffectedPods = append(fix.Status.AffectedPods, v1.AffectedPod{Name: pod[:len(pod)-1] + string(rune('p'+i)), Restarts: 4 - i%3, LastSeen: ago(time.Duration(i+1) * 20 * time.Second)})
	}
	return fix
}

func approved(fix *v1.FixSuggestion, by string, wait time.Duration, approval v1.ApprovalInfo, before v1.RemediationTarget) *v1.FixSuggestion {
	at := metav1.NewTime(fix.CreationTimestamp.Add(wait))
	done := metav1.NewTime(at.Add(time.Second))
	deadline := metav1.NewTime(done.Add(controller.VerifyTimeout))
	approval.By, approval.At = by, &at
	fix.Status.Approval, fix.Status.Target = &approval, &before
	fix.Status.Applied, fix.Status.AppliedAt, fix.Status.ExecutedAt, fix.Status.VerifyDeadline = true, &done, &done, &deadline
	fix.Status.Phase = v1.PhaseVerifying
	return fix
}

func closed(fix *v1.FixSuggestion, phase string, after time.Duration, message string) *v1.FixSuggestion {
	from := fix.CreationTimestamp
	if fix.Status.ExecutedAt != nil {
		from = *fix.Status.ExecutedAt
	}
	at := metav1.NewTime(from.Add(after))
	fix.Status.Phase, fix.Status.CompletedAt, fix.Status.Message = phase, &at, message
	return fix
}

func samples() []client.Object {
	crash := incident("fs-checkout-1", "Deployment", "checkout-api", "CrashLoopBackOff", "crash", 6*time.Minute, 3)
	crash.Status.Diagnosis = &v1.Diagnosis{
		Outcome: "Answered", RootCause: "app_missing_env", Provider: "stand-in", Model: "sample", Attempts: 1, UnverifiedQuotes: 1,
		Summary:   "The program stops during startup because the setting PAYMENT_API_URL is not provided.",
		NextCheck: "Check whether the Deployment still takes PAYMENT_API_URL from the ConfigMap checkout-settings.",
		Quotes:    []string{"FATAL config: PAYMENT_API_URL is not set", "startup aborted: 1 required setting is missing"},
		At:        ago(6*time.Minute - 4*time.Second),
	}
	oom := incident("fs-reports-1", "Deployment", "report-worker", "OOMKilled", "oom", 11*time.Minute, 2)
	oom.Spec.Action, oom.Spec.Memory = "increase_memory", &v1.MemoryResources{Limit: "512Mi", Request: "256Mi"}
	oom.Spec.Suggestion = "The container exceeded its own 512Mi limit on a node without memory pressure. Approve a limit between 1.25x and 2x the current one; the request scales with it."

	soaking := incident("fs-search-1", "Deployment", "search-indexer", "OOMKilled", "oom", 9*time.Minute, 1)
	soaking.Spec.Action, soaking.Spec.Memory = "increase_memory", &v1.MemoryResources{Limit: "1Gi"}
	approved(soaking, "mei", 9*time.Minute-20*time.Second, v1.ApprovalInfo{Memory: &v1.MemoryResources{Limit: "1536Mi"}}, v1.RemediationTarget{PreviousMemory: &v1.MemoryResources{Limit: "1Gi"}})
	soaking.Status.RolloutReadyAt, soaking.Status.Message = ago(6*time.Second), "rollout completed; watching for OOMKilled for 40s"

	fixed := approved(incident("fs-frontend-1", "Deployment", "web-frontend", "ImagePullFailure", "image", 3*time.Hour, 4), "mei", 95*time.Second,
		v1.ApprovalInfo{Image: "registry.example/web-frontend:2.8.1"}, v1.RemediationTarget{PreviousImage: "registry.example/web-frontend:2.8.l"})
	closed(fixed, v1.PhaseResolved, 11*time.Second, "rollout completed; 4/4 replicas ready on the approved image")

	back := approved(incident("fs-mailer-1", "Deployment", "mailer", "ImagePullFailure", "image", 26*time.Hour, 1), "jun", 4*time.Minute,
		v1.ApprovalInfo{Image: "registry.example/mailer:5.0"}, v1.RemediationTarget{PreviousImage: "registry.example/mailer:4.9-rc"})
	closed(back, v1.PhaseRolledBack, 21*time.Second, "the approved change was followed by a new failure on the workload (fs-mailer-2); rolled back to the previous image registry.example/mailer:4.9-rc")
	after := incident("fs-mailer-2", "Deployment", "mailer", "CrashLoopBackOff", "crash", 26*time.Hour-5*time.Minute, 1)
	after.Spec.CausedBy = back.Name
	after.Status.Diagnosis = &v1.Diagnosis{Outcome: "Rejected", Message: "model quoted nothing that occurs in the evidence", Provider: "stand-in", Model: "sample", Attempts: 2, At: ago(25 * time.Hour)}
	after.Status.RejectedReason = "5.0 needs a new database schema, going back to 4.9"
	closed(after, v1.PhaseRejected, 12*time.Minute, "rejected: "+after.Status.RejectedReason)

	refused := incident("fs-ledger-1", "Deployment", "ledger", "OOMKilled", "oom", 50*time.Hour, 1)
	refused.Spec.Action, refused.Spec.Memory = "increase_memory", &v1.MemoryResources{Limit: "256Mi"}
	refused.Status.Approval = &v1.ApprovalInfo{Memory: &v1.MemoryResources{Limit: "512Mi"}, By: "jun", At: ago(49 * time.Hour)}
	closed(refused, v1.PhaseFailed, time.Hour, "the memory limit changed from 256Mi to 384Mi since diagnosis; the approval no longer applies")

	return []client.Object{
		crash, incident("fs-resizer-1", "Deployment", "image-resizer", "ImagePullFailure", "image", 90*time.Second, 2), oom, soaking,
		incident("fs-stock-1", "StatefulSet", "stock-db", "CreateContainerConfigError", "config", 31*time.Minute, 1),
		fixed, back, after, refused,
	}
}

// output returns the sample output through the real redaction.
func output(_ context.Context, pod *corev1.Pod, _ string) web.Output {
	if !strings.HasPrefix(pod.Name, "checkout-api") {
		return web.Output{Events: "[Failed] Error: ErrImagePull\n[Failed] Failed to pull image: manifest unknown\n", Warnings: []string{"Container logs unavailable (previous=false)."}}
	}
	run := ai.Redact(`2026-05-19T10:02:11Z INFO  checkout-api 3.4.0 starting
2026-05-19T10:02:11Z INFO  loading settings from environment
2026-05-19T10:02:11Z DEBUG database user=checkout password=hunter2hunter2
2026-05-19T10:02:12Z INFO  database connection ok
2026-05-19T10:02:12Z WARN  CACHE_TTL is not set, using 60s
2026-05-19T10:02:12Z FATAL config: PAYMENT_API_URL is not set
2026-05-19T10:02:12Z ERROR startup aborted: 1 required setting is missing
`)
	return web.Output{
		Logs:   "[previous=false]\n" + run + "\n[previous=true]\n" + run + "\n",
		Events: "[BackOff] Back-off restarting failed container app\n[Started] Started container app\n",
	}
}

func main() {
	address := flag.String("http-address", "127.0.0.1:8085", "Listen address")
	flag.Parse()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{v1.AddToScheme, corev1.AddToScheme, appsv1.AddToScheme} {
		if err := add(scheme); err != nil {
			log.Fatal(err)
		}
	}
	objects := samples()
	for _, object := range objects {
		fix := object.(*v1.FixSuggestion)
		if fix.Status.CompletedAt == nil && fix.Spec.Workload.Name != "stock-db" {
			objects = append(objects, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: fix.Spec.PodName, Namespace: namespace, UID: types.UID(fix.Spec.PodUID)}})
		}
	}
	for name, image := range map[string]string{"image-resizer": "registry.example/image-resizer:1.12.O", "report-worker": "registry.example/report-worker:7"} {
		deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
		deployment.Spec.Template.Spec.Containers = []corev1.Container{{Name: "app", Image: image}}
		objects = append(objects, deployment)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1.FixSuggestion{}).WithObjects(objects...).Build()
	go act(c)
	server := &web.Server{Client: c, Writer: c, Namespace: namespace, ReadOutput: output, Model: "stand-in/sample", VerifyTimeout: controller.VerifyTimeout, MemorySoak: soak, Demo: true}
	fmt.Printf("Sample data only. Open http://%s\n", *address)
	log.Fatal(http.ListenAndServe(*address, server.Handler()))
}

// act plays the operator for approved incidents. An image whose name contains
// "broken" fails its rollout.
func act(c client.Client) {
	ctx := context.Background()
	for range time.Tick(time.Second) {
		list := &v1.FixSuggestionList{}
		if err := c.List(ctx, list); err != nil {
			continue
		}
		for i := range list.Items {
			fix, now := &list.Items[i], metav1.Now()
			s := &fix.Status
			switch {
			case s.Phase == v1.PhaseApproved:
				s.Phase, s.Message, s.Target = v1.PhaseExecuting, "applying the approved "+fix.Spec.Action+" change", &v1.RemediationTarget{}
				if fix.Spec.Memory != nil {
					s.Target.PreviousMemory = fix.Spec.Memory
				} else {
					s.Target.PreviousImage = "registry.example/image-resizer:1.12.O"
				}
			case s.Phase == v1.PhaseExecuting:
				deadline := metav1.NewTime(now.Add(controller.VerifyTimeout))
				s.Phase, s.Applied, s.ExecutedAt, s.VerifyDeadline = v1.PhaseVerifying, true, &now, &deadline
				s.Message = fix.Spec.Action + " applied; waiting for the rollout to become ready"
			case s.Phase != v1.PhaseVerifying:
				continue
			case s.RolloutReadyAt != nil:
				if now.Sub(s.RolloutReadyAt.Time) < soak {
					continue
				}
				s.Phase, s.CompletedAt, s.Message = v1.PhaseResolved, &now, "rollout completed and no OOMKilled for 40s; 2/2 replicas ready"
			case now.Sub(s.ExecutedAt.Time) < rollout:
				continue
			case fix.Spec.Memory != nil:
				s.RolloutReadyAt, s.Message = &now, "rollout completed; watching for OOMKilled for 40s"
			case strings.Contains(s.Approval.Image, "broken"):
				s.Phase, s.CompletedAt, s.Message = v1.PhaseRolledBack, &now, "the rollout did not become ready; rolled back to the previous image "+s.Target.PreviousImage
			default:
				s.Phase, s.CompletedAt, s.Message = v1.PhaseResolved, &now, "rollout completed; 2/2 replicas ready on the approved image"
			}
			_ = c.Status().Update(ctx, fix)
		}
	}
}

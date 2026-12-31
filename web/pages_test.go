package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	v1 "ai-operator/api/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func get(t *testing.T, s *Server, path string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	s.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
	return recorder
}

var t0 = time.Date(2026, 5, 19, 10, 0, 0, 0, time.UTC)

func at(d time.Duration) *metav1.Time {
	t := metav1.NewTime(t0.Add(d))
	return &t
}

func sample(name, action, phase string, age time.Duration) *v1.FixSuggestion {
	fix := &v1.FixSuggestion{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", CreationTimestamp: *at(-age)},
		Spec: v1.FixSuggestionSpec{
			Action: action, PodName: name + "-pod", PodUID: "uid-" + name, ContainerName: "app", Problem: "Problem of " + name,
			FailureReason: "CrashLoopBackOff", FailureFamily: "crash", Workload: v1.WorkloadRef{Kind: "Deployment", Name: name},
		},
		Status: v1.FixSuggestionStatus{Phase: phase},
	}
	if action == "increase_memory" {
		fix.Spec.Memory = &v1.MemoryResources{Limit: "100M", Request: "50M"}
	}
	return fix
}

// A page the reviewer happens to have open must not be able to approve a
// change through the port-forward.
func TestOtherSitesCannotDecide(t *testing.T) {
	for _, decision := range []string{"approve", "reject"} {
		for name, headers := range map[string]map[string]string{
			"modern browser": {"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"},
			"old browser":    {"Origin": "https://evil.example"},
		} {
			c := writerClient(t, proposedSuggestion("fix_image"))
			request := httptest.NewRequest(http.MethodPost, "/suggestions/fix-1/"+decision, strings.NewReader(url.Values{"image": {"evil:v1"}}.Encode()))
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			for key, value := range headers {
				request.Header.Set(key, value)
			}
			recorder := httptest.NewRecorder()
			(&Server{Client: c, Writer: c, Namespace: "default"}).Handler().ServeHTTP(recorder, request)
			got := &v1.FixSuggestion{}
			if err := c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "fix-1"}, got); err != nil {
				t.Fatal(err)
			}
			if recorder.Code != http.StatusForbidden || got.Status.Phase != v1.PhaseProposed {
				t.Errorf("%s from %s: status %d, phase %s", decision, name, recorder.Code, got.Status.Phase)
			}
		}
	}
}

func TestOwnFormsAndScriptsCanDecide(t *testing.T) {
	for name, headers := range map[string]map[string]string{
		"page":   {"Sec-Fetch-Site": "same-origin", "Origin": "http://example.com"},
		"script": {},
	} {
		c := writerClient(t, proposedSuggestion("fix_image"))
		request := httptest.NewRequest(http.MethodPost, "/suggestions/fix-1/approve", strings.NewReader("image=good:v1"))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for key, value := range headers {
			request.Header.Set(key, value)
		}
		recorder := httptest.NewRecorder()
		(&Server{Client: c, Writer: c, Namespace: "default"}).Handler().ServeHTTP(recorder, request)
		if recorder.Code != http.StatusSeeOther || recorder.Header().Get("Location") != "/incidents/fix-1" {
			t.Errorf("%s: got %d to %q: %s", name, recorder.Code, recorder.Header().Get("Location"), recorder.Body)
		}
	}
}

func TestPagesForbidForeignContent(t *testing.T) {
	policy := get(t, &Server{Client: writerClient(t), Namespace: "default"}, "/").Header().Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'none'", "script-src 'self'", "frame-ancestors 'none'"} {
		if !strings.Contains(policy, want) {
			t.Errorf("policy lacks %q: %s", want, policy)
		}
	}
}

// Every state the controllers can store must render on every page.
func TestEveryStateRenders(t *testing.T) {
	phases := []string{"", v1.PhaseProposed, v1.PhaseApproved, v1.PhaseExecuting, v1.PhaseVerifying, v1.PhaseResolved, v1.PhaseFailed, v1.PhaseRolledBack, v1.PhaseRejected, v1.PhaseObsolete}
	for _, action := range []string{"fix_image", "increase_memory", "investigate", ""} {
		for _, phase := range phases {
			for _, full := range []bool{false, true} {
				fix := sample("web", action, phase, time.Hour)
				if full {
					fix.Status.Approval = &v1.ApprovalInfo{By: "mei", At: at(0), Image: "new:v1", Memory: &v1.MemoryResources{Limit: "150M"}}
					fix.Status.Target = &v1.RemediationTarget{PreviousImage: "old:v1", PreviousMemory: &v1.MemoryResources{Limit: "100M"}}
					fix.Status.Applied, fix.Status.ExecutedAt, fix.Status.VerifyDeadline = true, at(0), at(time.Minute)
					fix.Status.RolloutReadyAt, fix.Status.CompletedAt = at(time.Second), at(time.Minute)
					fix.Status.AffectedPods = []v1.AffectedPod{{Name: "p", LastSeen: at(0)}}
					fix.Status.Diagnosis = &v1.Diagnosis{Outcome: "Answered", RootCause: "app_bad_command", Quotes: []string{"no such file"}}
				}
				s := &Server{Client: writerClient(t, fix), Namespace: "default", Model: "m"}
				for _, path := range []string{"/", "/incidents/web", "/incidents/web/report", "/incidents/web/report.md", "/incidents/web/output"} {
					got := get(t, s, path)
					if body := got.Body.String(); got.Code != http.StatusOK || strings.Contains(body, "<no value>") || strings.Contains(body, "ZgotmplZ") {
						t.Errorf("action %q phase %q full %t: %s returned %d", action, phase, full, path, got.Code)
					}
				}
			}
		}
	}
}

// The operator stopped after choosing a target and could not tell later whether
// the change was made. "Refused, no change made" would be a guess.
func TestUncertainChangeIsNotReportedAsRefused(t *testing.T) {
	for _, phase := range []string{v1.PhaseFailed, v1.PhaseObsolete} {
		fix := sample("web", "fix_image", phase, time.Hour)
		fix.Status.Target = &v1.RemediationTarget{Name: "web"}
		body := get(t, &Server{Client: writerClient(t, fix), Namespace: "default"}, "/incidents/web").Body.String()
		if !strings.Contains(body, "May have been made") || strings.Contains(body, "no change made") || strings.Contains(body, "Not made") {
			t.Errorf("%s: the page claims to know whether the change was made", phase)
		}
	}
}

// Approving these can only end in a refusal, so the page must not offer it.
func TestNoApprovalWithoutAPossibleChange(t *testing.T) {
	stateful := sample("db", "fix_image", v1.PhaseProposed, 0)
	stateful.Spec.Workload.Kind = "StatefulSet"
	for _, fix := range []*v1.FixSuggestion{stateful, sample("db", "investigate", v1.PhaseProposed, 0)} {
		body := get(t, &Server{Client: writerClient(t, fix), Namespace: "default"}, "/").Body.String()
		if strings.Contains(body, "/approve") || !strings.Contains(body, "/reject") {
			t.Errorf("%s/%s: approve offered or dismiss missing", fix.Spec.Workload.Kind, fix.Spec.Action)
		}
	}
}

func TestWhoeverMustActComesFirst(t *testing.T) {
	c := writerClient(t,
		sample("done-old", "investigate", v1.PhaseRejected, 8*time.Minute),
		sample("done", "investigate", v1.PhaseRejected, time.Minute),
		sample("running", "fix_image", v1.PhaseVerifying, 2*time.Minute),
		sample("waits-short", "fix_image", v1.PhaseProposed, 3*time.Minute),
		sample("waits-long", "fix_image", v1.PhaseProposed, 9*time.Minute),
	)
	s := &Server{Client: c, Namespace: "default"}
	order := func(path string) string {
		body := get(t, s, path).Body.String()
		var names []string
		for _, part := range strings.Split(body, `id="to-`)[1:] {
			names = append(names, part[:strings.IndexByte(part, '"')])
		}
		return strings.Join(names, " ")
	}
	for path, want := range map[string]string{
		"/":              "waits-long waits-short running done done-old",
		"/?show=waiting": "waits-long waits-short",
		"/?show=closed":  "done done-old",
		"/?q=WAITS-S":    "waits-short",
		"/?q=nothing":    "",
	} {
		if got := order(path); got != want {
			t.Errorf("%s: got %q, want %q", path, got, want)
		}
	}
	if body := get(t, s, "/").Body.String(); !strings.Contains(body, "2 incidents need you") || !strings.Contains(body, "Problem of waits-long") {
		t.Error("the page does not open the longest-waiting incident")
	}
	if code := get(t, s, "/incidents/absent").Code; code != http.StatusNotFound {
		t.Errorf("unknown incident: %d", code)
	}
}

func outputServer(t *testing.T, podUID types.UID, out Output) *Server {
	fix := sample("web", "investigate", v1.PhaseProposed, 0)
	fix.Status.Diagnosis = &v1.Diagnosis{Outcome: "Answered", RootCause: "app_missing_env", Quotes: []string{"API_TOKEN is not set", "a line that has scrolled away"}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web-pod", Namespace: "default", UID: podUID}}
	return &Server{Client: writerClient(t, fix, pod), Namespace: "default",
		ReadOutput: func(context.Context, *corev1.Pod, string) Output { return out }}
}

func TestOutputPointsToTheQuotedLines(t *testing.T) {
	body := get(t, outputServer(t, "uid-web", Output{
		Logs:     "[previous=false]\nstarting\nFATAL  API_TOKEN   is not set <b>\nbye\n\n[previous=true]\nFATAL API_TOKEN is not set\n",
		Events:   "[Failed] login with password=hunter2hunter2\n",
		Warnings: []string{"Pod events could not be collected."},
	}), "/incidents/web/output").Body.String()
	for _, want := range []string{
		"<span class=\"hit\" id=\"quote-1\">FATAL API_TOKEN is not set\n", // the older run is shown first
		"<span class=\"hit\">FATAL  API_TOKEN   is not set &lt;b&gt;\n",
		"<span>starting\n", "Run before the last restart", "Latest run",
		"1 of the quoted lines is not in the output any more",
		"Pod events could not be collected.", "password=[REDACTED]",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("output lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "hunter2") {
		t.Error("a secret in an event was shown")
	}
}

// A new Pod can have the old one's name; its output is not evidence.
func TestOutputOfAReplacedPodIsNotShown(t *testing.T) {
	body := get(t, outputServer(t, "another", Output{Logs: "[previous=false]\nunrelated\n"}), "/incidents/web/output").Body.String()
	if strings.Contains(body, "unrelated") || !strings.Contains(body, "no longer exists, and its output was not stored") {
		t.Fatalf("wrong output page:\n%s", body)
	}
}

func TestFailedReadIsNotAnEmptyOutput(t *testing.T) {
	const empty = "The container has printed nothing"
	if body := get(t, outputServer(t, "uid-web", Output{}), "/incidents/web/output").Body.String(); !strings.Contains(body, empty) {
		t.Error("an empty output is not called empty")
	}
	body := get(t, outputServer(t, "uid-web", Output{Warnings: []string{"Container logs unavailable (previous=false)."}}), "/incidents/web/output").Body.String()
	if strings.Contains(body, empty) || !strings.Contains(body, "Container logs unavailable") {
		t.Error("a failed read is shown as an empty output")
	}
}

func TestReportSaysWhatItLeavesOut(t *testing.T) {
	fix := sample("web", "fix_image", v1.PhaseRolledBack, 10*time.Minute)
	fix.Spec.Evidence = []string{"Observed Kubernetes reason: X", "Pod events could not be collected."}
	fix.Status = v1.FixSuggestionStatus{
		Phase: v1.PhaseRolledBack, Applied: true, Occurrences: 30, AffectedPods: []v1.AffectedPod{{Name: "p"}},
		Approval: &v1.ApprovalInfo{By: "mei|x", At: at(-8 * time.Minute), Image: "new:v1"}, Target: &v1.RemediationTarget{PreviousImage: "old:v1"},
		ExecutedAt: at(-8*time.Minute + time.Second), CompletedAt: at(-7 * time.Minute), Message: "rolled back",
		Diagnosis: &v1.Diagnosis{Outcome: "Answered", RootCause: "app_exits_error", Summary: "[x](http://evil)", UnverifiedQuotes: 2, Quotes: []string{"panic: `boom`"}},
	}
	s := &Server{Client: writerClient(t, fix), Namespace: "default"}
	page, download := get(t, s, "/incidents/web/report").Body.String(), get(t, s, "/incidents/web/report.md")
	for _, want := range []string{
		"30 Pods had this fault", "Only the 1 most recent of 30", "Pod events could not be collected.", "not in the output, and were dropped: 2.", "not verified by a login",
		"3 min", // detection to the end
		"2 min", // detection to approval
	} {
		if !strings.Contains(page, want) || !strings.Contains(download.Body.String(), want) {
			t.Errorf("a report lacks %q", want)
		}
	}
	for _, want := range []string{`Approved by mei\|x`, `\[x\](http://evil)`, "from old:v1 to new:v1. It did not help, so old:v1 was restored."} {
		if !strings.Contains(download.Body.String(), want) {
			t.Errorf("the Markdown report lacks %q:\n%s", want, download.Body)
		}
	}
	if got := download.Header().Get("Content-Disposition"); got != `attachment; filename="incident-web.md"` {
		t.Errorf("unexpected file name: %s", got)
	}
}

func TestDuration(t *testing.T) {
	for in, want := range map[time.Duration]string{
		400 * time.Millisecond: "0 s", 59 * time.Second: "59 s", 60 * time.Second: "1 min", 95 * time.Second: "1 min 35 s",
		time.Hour + 5*time.Minute: "1 h 5 min", 49 * time.Hour: "2 d 1 h",
	} {
		if got := duration(in); got != want {
			t.Errorf("duration(%s) = %q, want %q", in, got, want)
		}
	}
}

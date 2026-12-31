package web

import (
	"context"
	"embed"
	"html/template"
	"io/fs"
	"net/http"
	"strings"
	texttemplate "text/template"
	"time"

	"ai-operator/ai"
	v1 "ai-operator/api/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The pages are rendered here and work without JavaScript; app.js only keeps
// them current. Everything is compiled into the binary, because the page is
// used through kubectl port-forward, often without internet access. Logs and
// model answers are untrusted, and html/template escapes them.
//
//go:embed ui
var ui embed.FS

const maxListed = 200

var funcs = map[string]any{
	"rfc":  func(t *metav1.Time) string { return t.UTC().Format(time.RFC3339) },
	"utc":  func(t *metav1.Time) string { return t.UTC().Format("2006-01-02 15:04:05 UTC") },
	"inc":  func(i int) int { return i + 1 },
	"line": markdownLine,
	// The controllers store messages without a capital; names like fix_image
	// must stay as they are.
	"sentence": func(s string) string {
		if word, _, _ := strings.Cut(s, " "); s == "" || strings.Contains(word, "_") {
			return s
		}
		return strings.ToUpper(s[:1]) + s[1:]
	},
}

var (
	pages    = template.Must(template.New("").Funcs(funcs).ParseFS(ui, "ui/*.html"))
	markdown = texttemplate.Must(texttemplate.New("").Funcs(funcs).ParseFS(ui, "ui/report.md.tmpl"))
)

// markdownLine makes untrusted text safe as part of one Markdown line.
func markdownLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	return strings.NewReplacer(`\`, `\\`, "`", "\\`", "*", `\*`, "_", `\_`, "[", `\[`, "]", `\]`, "<", `\<`, ">", `\>`, "|", `\|`, "#", `\#`).Replace(s)
}

type page struct {
	Server
	Incidents    []incident // the ones that match the filter
	Selected     *incident
	Overview     overview
	Show, Query  string
	CurrentImage string // what the Deployment runs now, if it could be read
	Verify       string
	Soak         string
}

// load reads the incidents and selects one. A nil page means that the
// response has been written.
func (s *Server) load(w http.ResponseWriter, r *http.Request) *page {
	list := &v1.FixSuggestionList{}
	if err := s.Client.List(r.Context(), list, client.InNamespace(s.Namespace), client.Limit(maxListed)); err != nil {
		http.Error(w, "suggestions are temporarily unavailable", http.StatusServiceUnavailable)
		return nil
	}
	name := r.PathValue("name")
	if name != "" && !contains(list.Items, name) {
		// Not necessarily gone: it may be beyond the listed ones.
		fix := &v1.FixSuggestion{}
		if err := s.Client.Get(r.Context(), client.ObjectKey{Namespace: s.Namespace, Name: name}, fix); err != nil {
			if apierrors.IsNotFound(err) {
				http.Error(w, "incident not found", http.StatusNotFound)
			} else {
				http.Error(w, "suggestions are temporarily unavailable", http.StatusServiceUnavailable)
			}
			return nil
		}
		list.Items = append(list.Items, *fix)
	}
	all, sum := buildIncidents(list.Items, s.Model, s.MemorySoak)
	sum.Truncated = list.Continue != ""
	p := &page{
		Server: *s, Overview: sum, Show: r.URL.Query().Get("show"), Query: r.URL.Query().Get("q"),
		Verify: duration(s.VerifyTimeout), Soak: duration(s.MemorySoak),
	}
	for i := range all {
		if matches(all[i], p.Show, p.Query) {
			p.Incidents = append(p.Incidents, all[i])
		}
		if all[i].Name == name {
			p.Selected = &all[i]
		}
	}
	if name == "" && len(p.Incidents) > 0 {
		p.Selected = &p.Incidents[0]
	}
	return p
}

func contains(items []v1.FixSuggestion, name string) bool {
	for _, item := range items {
		if item.Name == name {
			return true
		}
	}
	return false
}

func (s *Server) incidentPage(w http.ResponseWriter, r *http.Request) {
	p := s.load(w, r)
	if p == nil {
		return
	}
	if in := p.Selected; in != nil && in.Group == groupWaiting && in.Changeable && in.Spec.Action == "fix_image" {
		deployment := &appsv1.Deployment{}
		// Only a hint for the reviewer; the executor reads it again.
		if err := s.Client.Get(r.Context(), client.ObjectKey{Namespace: s.Namespace, Name: in.Spec.Workload.Name}, deployment); err == nil {
			for _, c := range deployment.Spec.Template.Spec.Containers {
				if c.Name == in.Spec.ContainerName {
					p.CurrentImage = c.Image
				}
			}
		}
	}
	render(w, "page", p)
}

func (s *Server) reportPage(w http.ResponseWriter, r *http.Request) {
	if p := s.load(w, r); p != nil {
		render(w, "report-page", p)
	}
}

func (s *Server) reportMarkdown(w http.ResponseWriter, r *http.Request) {
	p := s.load(w, r)
	if p == nil {
		return
	}
	var b strings.Builder
	if err := markdown.ExecuteTemplate(&b, "report.md.tmpl", p); err != nil {
		http.Error(w, "the report could not be rendered", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="incident-`+p.Selected.Name+`.md"`)
	_, _ = w.Write([]byte(b.String()))
}

type outputPage struct {
	Server
	Incident *incident
	Parts    []outputPart
	Missing  int // quotes that the live output no longer shows
	Warnings []string
	Message  string
	ReadAt   metav1.Time
}

// output reads the container output again, live and redacted. It is never
// stored, so a Pod that is gone has none, and the page says that.
func (s *Server) output(w http.ResponseWriter, r *http.Request) {
	fix := &v1.FixSuggestion{}
	if err := s.Client.Get(r.Context(), client.ObjectKey{Namespace: s.Namespace, Name: r.PathValue("name")}, fix); err != nil {
		if apierrors.IsNotFound(err) {
			http.Error(w, "incident not found", http.StatusNotFound)
			return
		}
		http.Error(w, "suggestions are temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	in := newIncident(*fix, s.Model, s.MemorySoak)
	p := &outputPage{Server: *s, Incident: &in, ReadAt: metav1.Now()}
	pod := &corev1.Pod{}
	err := s.Client.Get(r.Context(), client.ObjectKey{Namespace: s.Namespace, Name: fix.Spec.PodName}, pod)
	switch {
	case s.ReadOutput == nil:
		p.Message = "This server cannot read container output."
	case apierrors.IsNotFound(err), err == nil && string(pod.UID) != fix.Spec.PodUID:
		p.Message = "Pod " + fix.Spec.PodName + " no longer exists, and its output was not stored."
	case err != nil:
		p.Message = "The Pod could not be read. Try again."
	default:
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		evidence := s.ReadOutput(ctx, pod, fix.Spec.ContainerName)
		// The collector redacts logs; events are only redacted before use.
		evidence.Events = ai.Redact(evidence.Events)
		p.Warnings = evidence.Warnings
		var quotes []string
		if fix.Status.Diagnosis != nil {
			quotes = fix.Status.Diagnosis.Quotes
		}
		var found []bool
		p.Parts, found = splitOutput(evidence, quotes)
		for _, ok := range found {
			if !ok {
				p.Missing++
			}
		}
		// Nothing read is not nothing printed.
		if len(p.Parts) == 0 && len(p.Warnings) == 0 {
			p.Message = "The container has printed nothing, and there are no events for its Pod."
		}
	}
	render(w, "output-page", p)
}

func render(w http.ResponseWriter, name string, data any) {
	var b strings.Builder
	if err := pages.ExecuteTemplate(&b, name, data); err != nil {
		http.Error(w, "the page could not be rendered", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(b.String()))
}

// Handler serves the API and the pages.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.incidentPage)
	mux.HandleFunc("GET /incidents/{name}", s.incidentPage)
	mux.HandleFunc("GET /incidents/{name}/output", s.output)
	mux.HandleFunc("GET /incidents/{name}/report", s.reportPage)
	mux.HandleFunc("GET /incidents/{name}/report.md", s.reportMarkdown)
	mux.HandleFunc("/suggestions", ListSuggestionsHandler(s.Client, s.Namespace))
	mux.HandleFunc("POST /suggestions/{name}/approve", ApproveHandler(s.Writer, s.Namespace))
	mux.HandleFunc("POST /suggestions/{name}/reject", RejectHandler(s.Writer, s.Namespace))
	static, _ := fs.Sub(ui, "ui/static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))

	// Without this, any website open in the reviewer's browser could approve a
	// change by posting a form to the port-forwarded address.
	guarded := http.NewCrossOriginProtection().Handler(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; script-src 'self'; img-src 'self' data:; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		guarded.ServeHTTP(w, r)
	})
}

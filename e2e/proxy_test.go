//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"k8s.io/client-go/rest"
)

// point is a write of the repair path: the nth change of a Deployment, or the
// moment a suggestion is moved to a phase.
type point struct {
	change int
	phase  string
}

// proxy stands between one operator process and the API server. It forwards
// everything, and lets a test act at an exact write: before the API server
// sees it, or after it was carried out but before the operator learns of it.
// It can also hold back watch events, which is what a lagging cache is.
type proxy struct {
	server   *httptest.Server
	upstream http.RoundTripper
	host     *url.URL

	mu      sync.Mutex
	before  map[point]func() (send bool)
	after   map[point]func()
	held    map[string]chan struct{}
	failing map[string]bool // resources whose next read fails
	cut     bool
	changes []int // the API server's answers to changes of a Deployment
}

func newProxy(t *testing.T, config *rest.Config) *proxy {
	t.Helper()
	upstream, err := rest.TransportFor(config)
	if err != nil {
		t.Fatal(err)
	}
	host, err := url.Parse(config.Host)
	if err != nil {
		t.Fatal(err)
	}
	p := &proxy{upstream: upstream, host: host,
		before: map[point]func() bool{}, after: map[point]func(){}, held: map[string]chan struct{}{}, failing: map[string]bool{}}
	p.server = httptest.NewServer(p)
	return p
}

// disconnect fails every further request. Requests already sent still arrive.
func (p *proxy) disconnect() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cut = true
}

func (p *proxy) disconnected() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cut
}

// hold stops the watch events of a resource until the result is called.
func (p *proxy) hold(resource string) (release func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	gate := make(chan struct{})
	p.held[resource] = gate
	return sync.OnceFunc(func() { close(gate) })
}

// failNextRead answers the next read of a resource with an error.
func (p *proxy) failNextRead(resource string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failing[resource] = true
}

func (p *proxy) failsRead(resource string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	fails := p.failing[resource]
	delete(p.failing, resource)
	return fails
}

func (p *proxy) gate(resource string) <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.held[resource]
}

// onceBefore runs do before the write at is sent, which it then decides.
func (p *proxy) onceBefore(at point, do func() (send bool)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.before[at] = do
}

// onceAfter runs do after the write at succeeded and before the operator is told.
func (p *proxy) onceAfter(at point, do func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.after[at] = do
}

func take[F any](p *proxy, hooks map[point]F, at point) (do F, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	do, ok = hooks[at]
	delete(hooks, at)
	return do, ok
}

// succeeded counts the changes the API server accepted.
func (p *proxy) succeeded() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, code := range p.changes {
		if code < 300 {
			n++
		}
	}
	return n
}

func (p *proxy) answers() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]int(nil), p.changes...)
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if p.disconnected() {
		panic(http.ErrAbortHandler)
	}
	resource, subresource := target(r.URL.Path)
	watch := r.Method == http.MethodGet && r.URL.Query().Get("watch") != ""
	changing := r.Method == http.MethodPut && resource == "deployments" && subresource == ""

	if r.Method == http.MethodGet && p.failsRead(resource) {
		http.Error(w, "injected by the test", http.StatusInternalServerError)
		return
	}
	ctx, at := r.Context(), point{}
	var body io.Reader = http.NoBody
	if r.Method != http.MethodGet {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		body = bytes.NewReader(raw)
		// A write that has left the operator arrives even if the operator dies.
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(context.WithoutCancel(ctx))
		defer cancel()
		switch {
		case changing:
			at.change = p.succeeded() + 1
		case r.Method == http.MethodPatch && resource == "fixsuggestions" && subresource == "status":
			at.phase = phaseIn(raw)
		}
	}
	if do, ok := take(p, p.before, at); ok && !do() {
		panic(http.ErrAbortHandler)
	}

	out, err := http.NewRequestWithContext(ctx, r.Method, r.URL.String(), body)
	if err != nil {
		panic(http.ErrAbortHandler)
	}
	out.URL.Scheme, out.URL.Host = p.host.Scheme, p.host.Host
	out.Header = r.Header.Clone()
	answer, err := p.upstream.RoundTrip(out)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer answer.Body.Close()
	if changing {
		p.mu.Lock()
		p.changes = append(p.changes, answer.StatusCode)
		p.mu.Unlock()
	}
	if answer.StatusCode < 300 {
		if do, ok := take(p, p.after, at); ok {
			do()
		}
	}
	if p.disconnected() {
		panic(http.ErrAbortHandler)
	}
	for key, values := range answer.Header {
		w.Header()[key] = values
	}
	w.WriteHeader(answer.StatusCode)
	flush := http.NewResponseController(w)
	_ = flush.Flush()
	chunk := make([]byte, 32<<10)
	for {
		n, err := answer.Body.Read(chunk)
		if gate := p.gate(resource); watch && gate != nil {
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
		}
		if n > 0 {
			if _, err := w.Write(chunk[:n]); err != nil {
				return
			}
			_ = flush.Flush()
		}
		if err != nil {
			return
		}
	}
}

// target returns the resource and subresource of an API path such as
// /apis/apps/v1/namespaces/default/deployments/web/scale or /api/v1/nodes/one.
func target(path string) (resource, subresource string) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	prefix := 2 // api, version
	if parts[0] == "apis" {
		prefix = 3 // apis, group, version
	}
	if len(parts) > prefix+2 && parts[prefix] == "namespaces" {
		prefix += 2
	}
	if len(parts) > prefix {
		resource = parts[prefix]
	}
	if len(parts) > prefix+2 {
		subresource = parts[prefix+2]
	}
	return resource, subresource
}

func TestTarget(t *testing.T) {
	for path, want := range map[string][2]string{
		"/api/v1/nodes/one":                          {"nodes", ""},
		"/api/v1/pods":                               {"pods", ""},
		"/api/v1/namespaces/a/pods/b/log":            {"pods", "log"},
		"/apis/apps/v1/namespaces/a/deployments/web": {"deployments", ""},
		"/apis/ai-operator.io/v1/namespaces/a/fixsuggestions/fix/status": {"fixsuggestions", "status"},
		"/apis": {"", ""},
	} {
		if resource, subresource := target(path); resource != want[0] || subresource != want[1] {
			t.Errorf("%s: got %q, %q", path, resource, subresource)
		}
	}
}

func phaseIn(patch []byte) string {
	var suggestion struct {
		Status struct {
			Phase string `json:"phase"`
		} `json:"status"`
	}
	_ = json.Unmarshal(patch, &suggestion)
	return suggestion.Status.Phase
}

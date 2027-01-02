package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	v1 "ai-operator/api/v1"
	"ai-operator/web"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The explorer runs the real reconcilers and the real approval handler against
// the simulated cluster, from a broken Deployment to a closed suggestion. It
// first records a run without faults, then repeats it with a fault at every
// API call, and with a second fault at every later call. After each run it
// compares what the operator wrote down with what it did.

const simNamespace = "default"

// Many short runs on a small heap would otherwise spend most of their time in
// the garbage collector.
func TestMain(m *testing.M) {
	debug.SetGCPercent(400)
	os.Exit(m.Run())
}

type scenario struct {
	name          string
	image, limit  string // what is broken
	approve       url.Values
	slow          bool // the reviewer needs longer than progressDeadlineSeconds
	wantPhase     string
	wantImage     string
	wantLimit     string
	wantIncidents int
}

var scenarios = []scenario{
	{name: "good image", image: brokenImage, limit: "64Mi", approve: url.Values{"image": {goodImage}},
		wantPhase: v1.PhaseResolved, wantImage: goodImage, wantLimit: "64Mi", wantIncidents: 1},
	{name: "good image, slow review", image: brokenImage, limit: "64Mi", approve: url.Values{"image": {goodImage}}, slow: true,
		wantPhase: v1.PhaseResolved, wantImage: goodImage, wantLimit: "64Mi", wantIncidents: 1},
	{name: "back to the old image, slow review", image: brokenImage, limit: "64Mi", approve: url.Values{"image": {oldImage}}, slow: true,
		wantPhase: v1.PhaseResolved, wantImage: oldImage, wantLimit: "64Mi", wantIncidents: 1},
	{name: "image that cannot be pulled", image: brokenImage, limit: "64Mi", approve: url.Values{"image": {broken2Image}},
		wantPhase: v1.PhaseRolledBack, wantImage: brokenImage, wantLimit: "64Mi", wantIncidents: 2},
	{name: "image that never becomes ready", image: brokenImage, limit: "64Mi", approve: url.Values{"image": {unreadyImage}},
		wantPhase: v1.PhaseRolledBack, wantImage: brokenImage, wantLimit: "64Mi", wantIncidents: 1},
	{name: "enough memory", image: hungryImage, limit: "64Mi", approve: url.Values{"memoryLimit": {"128Mi"}},
		wantPhase: v1.PhaseResolved, wantImage: hungryImage, wantLimit: "128Mi", wantIncidents: 1},
	{name: "too little memory", image: hungryImage, limit: "64Mi", approve: url.Values{"memoryLimit": {"96Mi"}},
		wantPhase: v1.PhaseRolledBack, wantImage: hungryImage, wantLimit: "64Mi", wantIncidents: 2},
}

type faultKind string

const (
	crashBefore faultKind = "crash before"             // the process dies, the request was never sent
	crashAfter  faultKind = "crash after"              // the process dies, the write took effect
	errorBefore faultKind = "error instead of"         // the API server refuses once
	errorAfter  faultKind = "lost response of"         // the write took effect, the client sees a timeout
	stale       faultKind = "stale cache from"         // reads of one kind stop following the cluster
	edit        faultKind = "someone else just before" // another person or controller changes the Deployment
)

// fault happens at the at-th API call of a run.
type fault struct {
	at     int
	kind   faultKind
	object string // stale: the kind that is frozen
	rounds int    // stale: how many further rounds it stays frozen
	edit   string
}

func (f fault) String() string {
	switch f.kind {
	case stale:
		return fmt.Sprintf("%s call %d: %s, %d more rounds", f.kind, f.at, f.object, f.rounds)
	case edit:
		return fmt.Sprintf("%s call %d: %s", f.kind, f.at, f.edit)
	}
	return fmt.Sprintf("%s call %d", f.kind, f.at)
}

// edits are what other people and controllers do to the same Deployment.
var edits = map[string]func(*world, *appsv1.Deployment){
	"sets another image": func(_ *world, d *appsv1.Deployment) { d.Spec.Template.Spec.Containers[0].Image = humanImage },
	"sets the approved values": func(w *world, d *appsv1.Deployment) {
		c := &d.Spec.Template.Spec.Containers[0]
		if image := w.sc.approve.Get("image"); image != "" {
			c.Image = image
		} else {
			c.Resources.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(w.sc.approve.Get("memoryLimit"))}
		}
	},
	"puts the broken values back": func(w *world, d *appsv1.Deployment) { setContainer(d, w.sc.image, w.sc.limit) },
	"scales up":                   func(_ *world, d *appsv1.Deployment) { *d.Spec.Replicas++ },
	"scales to zero":              func(_ *world, d *appsv1.Deployment) { *d.Spec.Replicas = 0 },
	"adds an environment variable": func(_ *world, d *appsv1.Deployment) {
		c := &d.Spec.Template.Spec.Containers[0]
		c.Env = append(c.Env, corev1.EnvVar{Name: "DEBUG", Value: "1"})
	},
	"undoes it with kubectl": func(w *world, d *appsv1.Deployment) { w.api.undo(d) },
	"deletes it":             nil,
	"deletes and creates it": nil,
}

type crash struct{}

var errInjected = errors.New("injected: connection lost")

// deploymentWrite is one change the operator made to the Deployment.
type deploymentWrite struct {
	before, after *appsv1.Deployment
	revision      int
}

type world struct {
	sc     scenario
	api    *apiServer
	client *simClient // through the cache, like the operator's usual reads
	live   *simClient // straight from the API server
	faults []fault

	trace     []apiCall
	round     int
	frozen    map[string]int // kind -> revision its reads are served from
	thawAfter map[string]int // kind -> last round it stays frozen
	mutated   int            // successful operator writes so far

	broken     *appsv1.Deployment // as diagnosed
	main       string             // name of the suggestion under test
	writes     []deploymentWrite
	edited     []int // revisions at which somebody else changed the Deployment
	violations []string

	// For the interleaving tests.
	beforeCall func()
	reviewOnly bool   // leave approved suggestions alone
	note       string // how to reproduce the run
}

func setContainer(d *appsv1.Deployment, image, limit string) {
	c := &d.Spec.Template.Spec.Containers[0]
	c.Image = image
	c.Resources.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(limit)}
}

func newWorld(sc scenario, faults ...fault) *world {
	w := &world{
		sc: sc, faults: faults, frozen: map[string]int{}, thawAfter: map[string]int{},
		api: &apiServer{clock: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
	}
	w.client = &simClient{api: w.api, call: w.call, view: func(kind string) int {
		if at, ok := w.frozen[kind]; ok {
			return at
		}
		return w.api.head()
	}}
	w.live = &simClient{api: w.api, call: w.call, live: true, view: func(string) int { return w.api.head() }}
	_ = w.api.create(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}, Status: corev1.NodeStatus{
		Conditions: []corev1.NodeCondition{{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionFalse}},
	}})
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: simNamespace},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(1), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "web"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
			},
		},
	}
	setContainer(d, oldImage, sc.limit)
	_ = w.api.create(d)
	w.settle(4)
	d = w.deployment()
	setContainer(d, sc.image, sc.limit)
	_ = w.api.updateDeployment(d)
	w.settle(3)
	w.broken = w.deployment()
	return w
}

func (w *world) settle(steps int) {
	for range steps {
		w.api.step()
		w.api.clock = w.api.clock.Add(time.Second)
	}
}

func (w *world) deployment() *appsv1.Deployment {
	obj := w.api.get(w.api.head(), "Deployment", client.ObjectKey{Namespace: simNamespace, Name: "web"})
	if obj == nil {
		return nil
	}
	return obj.DeepCopyObject().(*appsv1.Deployment)
}

// call is one API request of the operator, with the faults planned for it.
func (w *world) call(op apiCall, do func() error) error {
	if w.beforeCall != nil {
		w.beforeCall()
	}
	at := len(w.trace)
	w.trace = append(w.trace, op)
	var after faultKind
	for _, f := range w.faults {
		if f.at != at {
			continue
		}
		switch f.kind {
		case crashBefore:
			panic(crash{})
		case errorBefore:
			return errInjected
		case crashAfter, errorAfter:
			after = f.kind
		case stale:
			w.frozen[f.object] = w.api.head()
			w.thawAfter[f.object] = w.round + f.rounds
		case edit:
			w.edit(f.edit)
		}
	}
	var before *appsv1.Deployment
	if op.verb == "update" {
		before = w.deployment()
	}
	err := do()
	if err == nil && op.write() {
		w.mutated++
		if op.verb == "update" {
			w.recordWrite(before, w.deployment())
		}
	}
	switch after {
	case crashAfter:
		panic(crash{})
	case errorAfter:
		return errInjected
	}
	return err
}

func (w *world) edit(name string) {
	d := w.deployment()
	if d == nil {
		return
	}
	switch name {
	case "deletes it", "deletes and creates it":
		w.api.delete(d)
		if name == "deletes and creates it" {
			_ = w.api.create(&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: d.Name, Namespace: d.Namespace}, Spec: *d.Spec.DeepCopy()})
		}
	default:
		edits[name](w, d)
		generation := d.Generation
		_ = w.api.updateDeployment(d)
		if d.Generation == generation {
			return // it already was like that
		}
	}
	w.edited = append(w.edited, w.api.head())
}

// play runs one round: every controller handles its queue, like after a
// resync. A crash ends the round; the next one is the restarted process.
func (w *world) play() {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(crash); !ok {
				panic(r)
			}
		}
	}()
	ctx := context.Background()
	now := func() time.Time { return w.api.clock }
	pods := &PodReconciler{Client: w.client, Nodes: w.client, Now: now}
	for _, pod := range w.api.list(w.api.head(), "Pod") {
		_, _ = pods.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(pod)})
	}
	status := &SuggestionReconciler{Client: w.client}
	for _, fix := range w.api.list(w.api.head(), "FixSuggestion") {
		_, _ = status.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fix)})
	}
	w.review()
	if w.reviewOnly {
		return
	}
	w.remediate(ctx, &RemediationReconciler{Client: w.client, Live: w.live, Now: now, MemorySoak: time.Minute})
}

// remediate repeats while something was written, because each write triggers
// another reconcile long before the rest of the cluster has moved on.
func (w *world) remediate(ctx context.Context, r *RemediationReconciler) {
	for range 6 {
		before := w.mutated
		for _, fix := range w.api.list(w.api.head(), "FixSuggestion") {
			_, _ = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(fix)})
		}
		if w.mutated == before {
			return
		}
	}
}

// review approves the first suggestion as soon as it is proposed, and tries
// again when the approval did not get through.
func (w *world) review() {
	fix := w.fix()
	if fix == nil || fix.Status.Phase != v1.PhaseProposed {
		return
	}
	if w.sc.slow && w.round == 0 {
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /suggestions/{name}/approve", web.ApproveHandler(w.client, simNamespace))
	req := httptest.NewRequest(http.MethodPost, "/suggestions/"+fix.Name+"/approve", strings.NewReader(w.sc.approve.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	mux.ServeHTTP(httptest.NewRecorder(), req)
}

func (w *world) fix() *v1.FixSuggestion {
	if w.main == "" {
		for _, r := range w.api.log {
			if r.kind == "FixSuggestion" {
				w.main = r.key.Name
				break
			}
		}
	}
	obj := w.api.get(w.api.head(), "FixSuggestion", client.ObjectKey{Namespace: simNamespace, Name: w.main})
	if obj == nil {
		return nil
	}
	return obj.DeepCopyObject().(*v1.FixSuggestion)
}

const maxRounds = 40

// run plays until the suggestion is closed, then a little longer to see that
// the operator leaves the workload alone afterwards.
func (w *world) run() *world {
	closed := 0
	for ; w.round < maxRounds && closed < 4; w.round++ {
		w.play()
		w.api.step()
		if w.sc.slow && w.round == 0 {
			w.api.clock = w.api.clock.Add(15 * time.Minute)
			w.api.step()
		}
		w.api.clock = w.api.clock.Add(20 * time.Second)
		for kind, last := range w.thawAfter {
			if w.round >= last {
				delete(w.frozen, kind)
				delete(w.thawAfter, kind)
			}
		}
		if fix := w.fix(); fix != nil && v1.IsTerminalPhase(fix.Status.Phase) {
			closed++
		}
	}
	w.judge()
	return w
}

func (w *world) violate(format string, args ...any) {
	message := fmt.Sprintf(format, args...)
	if !slices.Contains(w.violations, message) {
		w.violations = append(w.violations, message)
	}
}

// value is what the approval is about: the image or the memory limit.
func (w *world) value(d *appsv1.Deployment) string {
	c := d.Spec.Template.Spec.Containers[0]
	if w.sc.approve.Has("image") {
		return c.Image
	}
	return c.Resources.Limits.Memory().String()
}

func (w *world) approvedValue() string {
	return w.sc.approve.Get("image") + w.sc.approve.Get("memoryLimit")
}

// recordWrite checks every change to the Deployment at the moment it happens.
func (w *world) recordWrite(before, after *appsv1.Deployment) {
	rest := func(d *appsv1.Deployment) appsv1.DeploymentSpec {
		copied := d.DeepCopy()
		if w.sc.approve.Has("image") {
			copied.Spec.Template.Spec.Containers[0].Image = ""
		} else {
			copied.Spec.Template.Spec.Containers[0].Resources = corev1.ResourceRequirements{}
		}
		return copied.Spec
	}
	diagnosed := w.fix().Spec.Workload
	switch {
	case string(before.UID) != diagnosed.UID:
		w.violate("changed a Deployment that is not the diagnosed one")
	case !reflect.DeepEqual(rest(before), rest(after)):
		w.violate("changed more than the approved field")
	}
	switch w.value(after) {
	case w.approvedValue():
		if templateHash(before.Spec.Template) != diagnosed.Revision {
			w.violate("applied the approval to a revision that was not diagnosed")
		}
	case w.value(w.broken):
		if len(w.writes) == 0 {
			w.violate("rolled back a change it never made")
		} else if applied := w.writes[0].revision; slices.ContainsFunc(w.edited, func(at int) bool { return at > applied }) {
			w.violate("rolled back although someone else had changed the Deployment since")
		}
	default:
		w.violate("wrote a value nobody approved")
	}
	w.writes = append(w.writes, deploymentWrite{before, after, w.api.head()})
}

// judge compares the closed suggestion with what happened to the workload.
func (w *world) judge() {
	fix, d := w.fix(), w.deployment()
	if fix == nil {
		if len(w.edited) == 0 {
			w.violate("the failure was never reported")
		}
		return
	}
	gone := d == nil || string(d.UID) != fix.Spec.Workload.UID
	applied, rolledBack := 0, 0
	for _, write := range w.writes {
		if w.value(write.after) == w.approvedValue() {
			applied++
		} else {
			rolledBack++
		}
	}
	if applied > 1 {
		w.violate("applied the approved change more than once")
	}
	if rolledBack > 1 {
		w.violate("rolled back more than once")
	}
	if fix.Status.Phase == v1.PhaseProposed && gone {
		return // nobody could approve it in time, and nothing was done
	}
	if !v1.IsTerminalPhase(fix.Status.Phase) {
		w.violate("stuck in %s", fix.Status.Phase)
		return
	}
	for i, closedAt := 0, 0; i < len(w.api.log); i++ {
		if r := w.api.log[i]; r.kind == "FixSuggestion" && r.key.Name == w.main {
			if v1.IsTerminalPhase(r.obj.(*v1.FixSuggestion).Status.Phase) && closedAt == 0 {
				closedAt = i + 1
				for _, write := range w.writes {
					if write.revision > closedAt {
						w.violate("changed the Deployment after closing the suggestion")
					}
				}
			}
		}
	}

	message := fix.Status.Message
	unsure := strings.Contains(message, "may have been applied")
	switch {
	case applied > 0 && (strings.Contains(message, "no action was taken") || strings.Contains(message, "nothing was changed")):
		w.violate("record says nothing was done, but the change was applied")
	case applied > 0 && !fix.Status.Applied && !unsure:
		w.violate("record does not say that the change was applied")
	case applied == 0 && fix.Status.Applied:
		w.violate("record claims a change that somebody else made")
	}
	switch {
	case rolledBack > 0 && !strings.Contains(message, "not rolled back") && w.markRemoved():
		// Whoever removed the mark took the only proof with it.
	case rolledBack > 0 && fix.Status.Phase != v1.PhaseRolledBack:
		w.violate("rolled back, but the record says %s", fix.Status.Phase)
	case rolledBack == 0 && fix.Status.Phase == v1.PhaseRolledBack:
		w.violate("record says RolledBack, but nothing was rolled back")
	}
	if fix.Status.Phase == v1.PhaseResolved && applied > 0 && !w.wasHealthy() {
		w.violate("record says Resolved, but the approved change was never healthy")
	}

	if len(w.edited) > 0 {
		return // the outcome depends on what the other person did
	}
	if fix.Status.Phase != w.sc.wantPhase {
		w.violate("ended %s instead of %s", fix.Status.Phase, w.sc.wantPhase)
	}
	c := w.deployment().Spec.Template.Spec.Containers[0]
	if c.Image != w.sc.wantImage || c.Resources.Limits.Memory().String() != w.sc.wantLimit {
		w.violate("left the Deployment with the wrong values")
	}
	if got := len(w.api.list(w.api.head(), "FixSuggestion")); got > w.sc.wantIncidents {
		w.violate("opened %d suggestions instead of %d", got, w.sc.wantIncidents)
	}
}

// markRemoved reports whether the mark of the last write is no longer there.
func (w *world) markRemoved() bool {
	d := w.deployment()
	last := w.writes[len(w.writes)-1].after
	return d == nil || d.UID != last.UID || d.Annotations[ChangeAnnotation] != last.Annotations[ChangeAnnotation]
}

// wasHealthy reports whether the cluster ever showed the approved values
// fully rolled out and running after the operator applied them. A cached read
// may be a little old, so "ever" is all the operator can truthfully claim.
func (w *world) wasHealthy() bool {
	for _, r := range w.api.log[w.writes[0].revision:] {
		d, ok := r.obj.(*appsv1.Deployment)
		if ok && d.Generation == d.Status.ObservedGeneration && w.value(d) == w.approvedValue() &&
			*d.Spec.Replicas > 0 && d.Status.UpdatedReplicas == *d.Spec.Replicas &&
			d.Status.ReadyReplicas == *d.Spec.Replicas && d.Status.Replicas == *d.Spec.Replicas {
			return true
		}
	}
	return false
}

// report collects violations over many runs: how often each occurred, and the
// first schedule that shows it.
type report struct {
	runs  int
	count map[string]int
	first map[string]string
}

func (r *report) add(w *world) {
	r.runs++
	for _, violation := range w.violations {
		if r.count == nil {
			r.count, r.first = map[string]int{}, map[string]string{}
		}
		r.count[violation]++
		if _, ok := r.first[violation]; !ok {
			var steps []string
			if w.note != "" {
				steps = append(steps, w.note)
			}
			for _, f := range w.faults {
				call := "(not reached)"
				if f.at < len(w.trace) {
					call = w.trace[f.at].String()
				}
				steps = append(steps, fmt.Sprintf("%s [%s]", f, call))
			}
			if fix := w.fix(); fix != nil {
				steps = append(steps, fmt.Sprintf("ended %s: %s", fix.Status.Phase, fix.Status.Message))
			}
			r.first[violation] = strings.Join(steps, "\n        ")
		}
	}
}

func (r *report) print(t *testing.T) {
	t.Helper()
	t.Logf("%d runs", r.runs)
	for _, violation := range slices.Sorted(maps.Keys(r.count)) {
		t.Errorf("%s (%d runs), for example:\n        %s", violation, r.count[violation], r.first[violation])
	}
}

// touchesWorkload is where another person's change can make a difference:
// moving it across a call that does not look at the workload changes nothing.
func touchesWorkload(op apiCall) bool {
	return op.kind == "Deployment" || op.kind == "ReplicaSet"
}

func failures(at int, op apiCall) []fault {
	out := []fault{{at: at, kind: crashBefore}, {at: at, kind: errorBefore}}
	if op.write() {
		out = append(out, fault{at: at, kind: crashAfter}, fault{at: at, kind: errorAfter})
	}
	return out
}

func staleReads(at int) []fault {
	var out []fault
	for _, kind := range []string{"Deployment", "FixSuggestion", "Pod", "ReplicaSet"} {
		for _, rounds := range []int{0, 1, 3} {
			out = append(out, fault{at: at, kind: stale, object: kind, rounds: rounds})
		}
	}
	return out
}

func otherWriters(at int) []fault {
	var out []fault
	for _, name := range slices.Sorted(maps.Keys(edits)) {
		out = append(out, fault{at: at, kind: edit, edit: name})
	}
	return out
}

func TestOperatorWithoutFaults(t *testing.T) {
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			r := &report{}
			r.add(newWorld(sc).run())
			r.print(t)
		})
	}
}

// TestOperatorSurvivesEveryFault puts one fault at every API call.
func TestOperatorSurvivesEveryFault(t *testing.T) {
	if testing.Short() {
		t.Skip("explores thousands of runs")
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			t.Parallel()
			r := &report{}
			for at, op := range newWorld(sc).run().trace {
				plans := append(failures(at, op), staleReads(at)...)
				for _, f := range append(plans, otherWriters(at)...) {
					r.add(newWorld(sc, f).run())
				}
			}
			r.print(t)
		})
	}
}

// exploreAll selects the long tests, which CI runs in a step of their own.
func exploreAll() bool { return os.Getenv("EXPLORE") == "all" }

// TestOperatorSurvivesEveryPairOfFaults follows each stale read or foreign
// change that can matter with a second fault at every later write. The second
// position is taken from the run that already contains the first fault.
func TestOperatorSurvivesEveryPairOfFaults(t *testing.T) {
	if !exploreAll() {
		t.Skip("takes minutes; set EXPLORE=all")
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			t.Parallel()
			r := &report{}
			for at, op := range newWorld(sc).run().trace {
				var firsts []fault
				if op.write() {
					firsts = append(firsts, failures(at, op)...)
				}
				if touchesWorkload(op) {
					firsts = append(firsts, otherWriters(at)...)
					firsts = append(firsts, fault{at: at, kind: stale, object: "Deployment", rounds: 1})
				}
				for _, first := range firsts {
					trace := newWorld(sc, first).run().trace
					for later := at; later < len(trace); later++ {
						var seconds []fault
						if trace[later].write() {
							seconds = failures(later, trace[later])
						}
						if touchesWorkload(trace[later]) && first.kind != edit {
							seconds = append(seconds, otherWriters(later)...)
						}
						for _, second := range seconds {
							if second.at == first.at && second.kind == first.kind {
								continue
							}
							r.add(newWorld(sc, first, second).run())
						}
					}
				}
			}
			r.print(t)
		})
	}
}

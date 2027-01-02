package controller

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	v1 "ai-operator/api/v1"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Leader election does not guarantee a single writer. A leader that is paused
// or cut off can send one more request after its lease has passed to another
// replica. The tests below run two operators at once and try the orders in
// which their API calls can reach the server, together with a third party.

// process is one operator, or another writer, that stops before each API call
// until the scheduler lets it continue. Only one process runs at any moment.
type process struct {
	name   string
	resume chan struct{}
	paused chan bool // true: waiting before a call, false: finished
}

type interleaving struct {
	w         *world
	processes []*process
	current   *process
}

func (s *interleaving) start(name string, body func()) {
	p := &process{name: name, resume: make(chan struct{}), paused: make(chan bool)}
	s.processes = append(s.processes, p)
	go func() {
		<-p.resume
		body()
		p.paused <- false
	}()
}

// step is called before every API call.
func (s *interleaving) step() {
	if p := s.current; p != nil {
		p.paused <- true
		<-p.resume
	}
}

// decision is a point where more than one process could go next.
type decision struct {
	chosen      int
	options     []int
	previous    int // the process that ran last, -1 at the start
	preemptions int // spent before this decision
}

// follow runs all processes to the end. It takes the given choices first and
// then keeps running the same process for as long as it can.
func (s *interleaving) follow(choices []int) []decision {
	var made []decision
	alive := make([]bool, len(s.processes))
	for i := range alive {
		alive[i] = true
	}
	previous, preemptions := -1, 0
	for {
		var options []int
		for i, ok := range alive {
			if ok {
				options = append(options, i)
			}
		}
		if len(options) == 0 {
			s.current = nil
			return made
		}
		next := options[0]
		if previous >= 0 && alive[previous] {
			next = previous
		}
		if len(made) < len(choices) {
			next = choices[len(made)]
		}
		made = append(made, decision{next, options, previous, preemptions})
		if previous >= 0 && alive[previous] && next != previous {
			preemptions++
		}
		s.current = s.processes[next]
		s.current.resume <- struct{}{}
		alive[next] = <-s.current.paused
		previous = next
	}
}

// explore runs every order with at most limit preemptions. Most concurrency
// bugs need only one or two, and the bound keeps the number of orders finite
// in practice.
func explore(limit int, run func(choices []int) []decision) {
	var visit func(prefix []int)
	visit = func(prefix []int) {
		made := run(prefix)
		choices := make([]int, len(made))
		for i, d := range made {
			choices[i] = d.chosen
		}
		for i := len(prefix); i < len(made); i++ {
			d := made[i]
			for _, other := range d.options {
				cost := d.preemptions
				if d.previous >= 0 && other != d.previous && slices.Contains(d.options, d.previous) {
					cost++
				}
				if other != d.chosen && cost <= limit {
					visit(append(append([]int{}, choices[:i]...), other))
				}
			}
		}
	}
	visit(nil)
}

// advance plays rounds until the suggestion reaches phase.
func (w *world) advance(phase string) bool {
	for ; w.round < maxRounds; w.round++ {
		if fix := w.fix(); fix != nil && fix.Status.Phase == phase {
			return true
		}
		w.play()
		w.api.step()
		w.api.clock = w.api.clock.Add(20 * time.Second)
	}
	return false
}

// TestTwoLeaders starts two operators on the same approved suggestion and lets
// them race through applying, verifying and rolling back.
func TestTwoLeaders(t *testing.T) {
	if testing.Short() {
		t.Skip("explores thousands of runs")
	}
	limit := 1
	if exploreAll() {
		limit = 2
	}
	others := []string{"", "sets another image", "sets the approved values", "scales up", "undoes it with kubectl", "deletes and creates it"}
	for _, sc := range scenarios {
		if sc.slow {
			continue
		}
		t.Run(sc.name, func(t *testing.T) {
			t.Parallel()
			r := &report{}
			for _, other := range others {
				// From approval to the change, and from a failed check to the rollback.
				for _, from := range []string{v1.PhaseApproved, v1.PhaseVerifying} {
					explore(limit, func(choices []int) []decision {
						w := newWorld(sc)
						if !w.approveOnly() || from == v1.PhaseVerifying && !w.advance(from) {
							t.Fatal("the scenario did not get that far")
						}
						if from == v1.PhaseVerifying {
							w.settle(3)
							w.api.clock = w.api.clock.Add(2 * VerifyTimeout)
						}
						s := &interleaving{w: w}
						w.beforeCall = s.step
						for _, name := range []string{"old leader", "new leader"} {
							s.start(name, func() { w.remediateTwice() })
						}
						if other != "" {
							s.start("someone else", func() { s.step(); w.edit(other) })
						}
						made := s.follow(choices)
						w.beforeCall = nil
						w.note = fmt.Sprintf("from %s with %q, order %v", from, other, names(s, made))
						r.add(w.run())
						return made
					})
				}
			}
			r.print(t)
		})
	}
}

func names(s *interleaving, made []decision) (out []string) {
	for i, d := range made {
		if i == 0 || made[i-1].chosen != d.chosen {
			out = append(out, s.processes[d.chosen].name)
		} else {
			out[len(out)-1] += "+"
		}
	}
	return out
}

// approveOnly stops right after the approval, before any controller acts on it.
func (w *world) approveOnly() bool {
	w.reviewOnly = true
	defer func() { w.reviewOnly = false }()
	return w.advance(v1.PhaseApproved)
}

func (w *world) remediateTwice() {
	r := &RemediationReconciler{Client: w.client, Live: w.live, Now: func() time.Time { return w.api.clock }, MemorySoak: time.Minute}
	for range 2 {
		_, _ = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: simNamespace, Name: w.main}})
	}
}

package web

import (
	"fmt"
	"sort"
	"strings"
	"time"

	v1 "ai-operator/api/v1"
	"ai-operator/internal/memory"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Groups an incident can be listed under.
const (
	groupWaiting = "waiting"
	groupRunning = "running"
	groupClosed  = "closed"
)

// incident is what the page and the report show about one FixSuggestion. It
// is derived from the stored object only, so both can be rebuilt at any time.
type incident struct {
	v1.FixSuggestion
	Workload string // e.g. Deployment/checkout-api
	Label    string // short name of the current state
	Tone     string // need, run, ok, bad, back or mute; selects the colour and icon
	Group    string
	Steps    []step

	Cause       string // the model's root cause in words, empty without one
	Explanation string // why there is no model explanation, empty with one

	Changeable bool   // approving can lead to a change
	WhyNot     string // why it cannot
	Field      string // what an approval changes: image or memory limit
	Before     string
	After      string
	Choices    []choice
	Total      string // from detection to the end
	Watch      *watch
	Gaps       []string // what this record does not contain
	FollowUps  []string // incidents that followed the approved change
}

// step is one stage of an incident. State is done, now (the operator is on
// it), wait (a person is), stop, back, skip or todo.
type step struct {
	Name, State, Note, Took string
	At                      *metav1.Time
}

// choice is one ready-made memory limit.
type choice struct{ Factor, Value string }

// watch is a waiting period that is running now.
type watch struct {
	Label    string
	From, To metav1.Time
}

var causeWords = map[string]string{
	"app_bad_command":        "The start command does not work",
	"app_missing_env":        "A required setting is missing",
	"app_exits_error":        "The program stops with its own error",
	"invalid_probe":          "A health probe keeps failing",
	"init_container_failure": "An init container fails",
}

func newIncident(fix v1.FixSuggestion, model string, soak time.Duration) incident {
	in := incident{FixSuggestion: fix, Workload: fix.Spec.PodName}
	if fix.Spec.Workload.Kind != "" {
		in.Workload = fix.Spec.Workload.Kind + "/" + fix.Spec.Workload.Name
	}
	in.explain(model)
	in.offer()
	in.Label, in.Tone, in.Group = in.state()
	in.Steps = in.steps(model)
	if done := fix.Status.CompletedAt; done != nil {
		in.Total = between(&fix.CreationTimestamp, done)
	}
	if fix.Status.Phase == v1.PhaseVerifying {
		switch s := fix.Status; {
		case s.RolloutReadyAt != nil:
			in.Watch = &watch{"All replicas are ready. Watching for another out-of-memory kill.", *s.RolloutReadyAt, metav1.NewTime(s.RolloutReadyAt.Add(soak))}
		case s.ExecutedAt != nil && s.VerifyDeadline != nil:
			in.Watch = &watch{"Waiting for every replica to become ready.", *s.ExecutedAt, *s.VerifyDeadline}
		}
	}
	in.Gaps = in.gaps()
	return in
}

// crashed reports whether Kubernetes only says that the container keeps
// stopping, not why. Those are the incidents a model is asked about.
func (in *incident) crashed() bool {
	return in.Spec.FailureFamily == "crash" || in.Spec.FailureReason == "RunContainerError"
}

func (in *incident) explain(model string) {
	d := in.Status.Diagnosis
	switch {
	case d != nil && d.Outcome == "Answered":
		if in.Cause = causeWords[d.RootCause]; in.Cause == "" {
			in.Cause = d.RootCause
		}
	case d != nil && d.Outcome == "Undetermined":
		in.Explanation = "The model read the output and found no cause in it."
	case d != nil && d.Outcome == "Rejected":
		in.Explanation = "The model's answer was thrown away: " + d.Message + "."
	case d != nil && d.Outcome == "Failed":
		in.Explanation = "The model gave no usable answer: " + d.Message + "."
	case d != nil:
		in.Explanation = "The model was not asked: " + d.Message + "."
	case !in.crashed():
		in.Explanation = "Kubernetes already names this fault, so no model was asked."
	case model == "":
		in.Explanation = "No model is configured. The rules can tell that the container keeps stopping, not why."
	case in.Status.Phase == v1.PhaseProposed || in.Status.Phase == "":
		in.Explanation = "Asking the model why. This does not hold up your decision."
	default:
		in.Explanation = "The decision was made before a model answered."
	}
}

// offer works out what an approval would change, and refuses to offer one that
// the executor is certain to turn down.
func (in *incident) offer() {
	approval, target := in.Status.Approval, in.Status.Target
	switch in.Spec.Action {
	case "fix_image":
		in.Field, in.Changeable = "image", true
		if target != nil {
			in.Before = target.PreviousImage
		}
		if approval != nil {
			in.After = approval.Image
		}
	case "increase_memory":
		in.Field, in.Changeable = "memory limit", in.Spec.Memory != nil
		if in.Spec.Memory != nil {
			in.Before, in.Choices = in.Spec.Memory.Limit, memoryChoices(in.Spec.Memory.Limit)
		}
		if approval != nil && approval.Memory != nil {
			in.After = approval.Memory.Limit
		}
	}
	switch kind := in.Spec.Workload.Kind; {
	case !in.Changeable:
		in.WhyNot = "There is no safe automatic change for this fault. Fix it by hand, then dismiss the incident."
	case kind != "" && kind != "Deployment":
		in.Changeable = false
		in.WhyNot = "This container belongs to a " + kind + ", and the operator only changes Deployments. Fix it by hand, then dismiss the incident."
	}
}

func memoryChoices(limit string) []choice {
	old, err := resource.ParseQuantity(limit)
	if err != nil || old.Sign() <= 0 {
		return nil
	}
	low, high := memory.Bounds(old)
	middle := memory.Suggested(old)
	return []choice{{"1.25×", low.String()}, {"1.5×", middle.String()}, {"2×", high.String()}}
}

func (in *incident) state() (label, tone, group string) {
	applied := in.Status.Applied
	switch in.Status.Phase {
	case "", v1.PhaseProposed:
		if in.Changeable {
			return "Needs approval", "need", groupWaiting
		}
		return "Needs a manual fix", "need", groupWaiting
	case v1.PhaseApproved, v1.PhaseExecuting:
		return "Applying", "run", groupRunning
	case v1.PhaseVerifying:
		return "Checking", "run", groupRunning
	case v1.PhaseResolved:
		if !applied {
			return "Cleared, no change made", "ok", groupClosed
		}
		return "Fixed", "ok", groupClosed
	case v1.PhaseRolledBack:
		return "Rolled back", "back", groupClosed
	case v1.PhaseFailed:
		if in.uncertain() {
			return "Stopped part-way, check it", "bad", groupClosed
		}
		if !applied {
			return "Refused, no change made", "bad", groupClosed
		}
		return "Failed, needs a person", "bad", groupClosed
	case v1.PhaseRejected:
		return "Dismissed", "mute", groupClosed
	case v1.PhaseObsolete:
		return "No longer applies", "mute", groupClosed
	}
	return in.Status.Phase, "mute", groupClosed
}

// uncertain reports that the operator stopped between deciding on the change
// and recording it, and could not find out later whether it was made.
func (in *incident) uncertain() bool {
	return v1.IsTerminalPhase(in.Status.Phase) && in.Status.Target != nil && !in.Status.Applied
}

func (in *incident) steps(model string) []step {
	s, created := in.Status, &in.CreationTimestamp
	open := s.Phase == "" || s.Phase == v1.PhaseProposed

	explained := step{Name: "Explanation", State: "skip", Note: "No explanation"}
	switch d := s.Diagnosis; {
	case in.Cause != "":
		explained = step{Name: "Explanation", State: "done", Note: in.Cause, At: d.At, Took: between(created, d.At)}
	case !in.crashed():
		explained = step{Name: "Explanation", State: "done", Note: "Kubernetes names the fault", At: created}
	case open && model != "" && !d.Final():
		explained = step{Name: "Explanation", State: "now", Note: "Asking the model"}
	}

	decided := step{Name: "Decision", State: "wait", Note: "Waiting for you"}
	switch a := s.Approval; {
	case s.Phase == v1.PhaseRejected:
		decided = step{Name: "Decision", State: "stop", Note: "Dismissed", At: s.CompletedAt, Took: between(created, s.CompletedAt)}
	case a != nil:
		decided = step{Name: "Decision", State: "done", Note: "Approved by " + a.By, At: a.At, Took: between(created, a.At)}
	case !open:
		decided = step{Name: "Decision", State: "done", Note: "Approved"}
	}

	changed, checked := step{Name: "Change", State: "todo"}, step{Name: "Check", State: "todo"}
	var approvedAt *metav1.Time
	if s.Approval != nil {
		approvedAt = s.Approval.At
	}
	switch {
	case s.Applied:
		changed = step{Name: "Change", State: "done", Note: "New " + in.Field, At: s.ExecutedAt, Took: between(approvedAt, s.ExecutedAt)}
	case in.uncertain():
		changed = step{Name: "Change", State: "stop", Note: "May have been made", At: s.CompletedAt}
	case s.Phase == v1.PhaseApproved || s.Phase == v1.PhaseExecuting:
		changed.State, changed.Note = "now", "Applying"
	case s.Phase == v1.PhaseFailed:
		changed = step{Name: "Change", State: "stop", Note: "Refused", At: s.CompletedAt}
	case s.Phase == v1.PhaseResolved:
		changed.State, changed.Note = "skip", "Not needed"
	case !open:
		changed.State, changed.Note = "skip", "Not made"
	}
	took := between(s.ExecutedAt, s.CompletedAt)
	switch {
	case s.Phase == v1.PhaseVerifying:
		checked.State, checked.Note = "now", "Watching the rollout"
	case s.Applied && s.Phase == v1.PhaseResolved:
		checked = step{Name: "Check", State: "done", Note: "Fixed", At: s.CompletedAt, Took: took}
	case s.Phase == v1.PhaseRolledBack:
		checked = step{Name: "Check", State: "back", Note: "Did not help, rolled back", At: s.CompletedAt, Took: took}
	case s.Applied && s.Phase == v1.PhaseFailed:
		checked = step{Name: "Check", State: "stop", Note: "Did not help", At: s.CompletedAt, Took: took}
	case v1.IsTerminalPhase(s.Phase):
		checked.State = "skip"
	}
	return []step{{Name: "Detection", State: "done", Note: in.Spec.FailureReason, At: created}, explained, decided, changed, checked}
}

// gaps lists what a reader might wrongly assume the record contains. A report
// that is silently incomplete reads exactly like a complete one.
func (in *incident) gaps() []string {
	gaps := []string{"The container output itself is not stored. Only the quoted lines are kept, with secrets removed."}
	if in.Status.Occurrences > 1 {
		gaps = append(gaps, fmt.Sprintf("%d Pods had this fault. The evidence comes from the first one, %s.", in.Status.Occurrences, in.Spec.PodName))
	}
	if listed := int32(len(in.Status.AffectedPods)); listed > 0 && in.Status.Occurrences > listed {
		gaps = append(gaps, fmt.Sprintf("Only the %d most recent of %d affected Pods are listed.", listed, in.Status.Occurrences))
	}
	for _, line := range in.Spec.Evidence {
		if strings.Contains(line, "could not be collected") || strings.Contains(line, "unavailable") || strings.Contains(line, "was limited") {
			gaps = append(gaps, line)
		}
	}
	if d := in.Status.Diagnosis; d != nil && d.UnverifiedQuotes > 0 {
		gaps = append(gaps, fmt.Sprintf("Quotes from the model that were not in the output, and were dropped: %d.", d.UnverifiedQuotes))
	}
	if in.Status.Approval != nil {
		gaps = append(gaps, "The name of the approver was typed in, not verified by a login.")
	}
	return gaps
}

type overview struct {
	Waiting, Running, Closed, All int
	OldestWaiting                 *metav1.Time
	Truncated                     bool
}

// buildIncidents orders incidents by who has to act: waiting for a person
// first, oldest at the top, then running and closed ones, newest at the top.
func buildIncidents(items []v1.FixSuggestion, model string, soak time.Duration) ([]incident, overview) {
	followUps := map[string][]string{}
	for _, item := range items {
		if item.Spec.CausedBy != "" {
			followUps[item.Spec.CausedBy] = append(followUps[item.Spec.CausedBy], item.Name)
		}
	}
	incidents, sum := make([]incident, 0, len(items)), overview{All: len(items)}
	for _, item := range items {
		in := newIncident(item, model, soak)
		in.FollowUps = followUps[item.Name]
		sort.Strings(in.FollowUps)
		switch in.Group {
		case groupWaiting:
			sum.Waiting++
			if created := in.CreationTimestamp; sum.OldestWaiting == nil || created.Before(sum.OldestWaiting) {
				sum.OldestWaiting = &created
			}
		case groupRunning:
			sum.Running++
		default:
			sum.Closed++
		}
		incidents = append(incidents, in)
	}
	rank := map[string]int{groupWaiting: 0, groupRunning: 1, groupClosed: 2}
	sort.SliceStable(incidents, func(i, j int) bool {
		a, b := incidents[i], incidents[j]
		if a.Group != b.Group {
			return rank[a.Group] < rank[b.Group]
		}
		if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
			return a.CreationTimestamp.Before(&b.CreationTimestamp) == (a.Group == groupWaiting)
		}
		return a.Name < b.Name
	})
	return incidents, sum
}

func matches(in incident, group, query string) bool {
	if group != "" && in.Group != group {
		return false
	}
	query = strings.ToLower(strings.TrimSpace(query))
	text := strings.ToLower(strings.Join([]string{in.Workload, in.Spec.ContainerName, in.Spec.PodName, in.Spec.FailureReason, in.Label, in.Name}, " "))
	return strings.Contains(text, query)
}

func between(from, to *metav1.Time) string {
	if from == nil || to == nil || from.IsZero() || to.IsZero() || to.Before(from) {
		return ""
	}
	return duration(to.Sub(from.Time))
}

func duration(d time.Duration) string {
	d = d.Round(time.Second)
	days, hours, minutes, seconds := int(d.Hours())/24, int(d.Hours())%24, int(d.Minutes())%60, int(d.Seconds())%60
	pair := func(a int, unitA string, b int, unitB string) string {
		if b == 0 {
			return fmt.Sprintf("%d %s", a, unitA)
		}
		return fmt.Sprintf("%d %s %d %s", a, unitA, b, unitB)
	}
	switch {
	case days > 0:
		return pair(days, "d", hours, "h")
	case hours > 0:
		return pair(hours, "h", minutes, "min")
	case minutes > 0:
		return pair(minutes, "min", seconds, "s")
	}
	return fmt.Sprintf("%d s", seconds)
}

// outputLine is one line of container output. Quote is the 1-based number of
// the first quoted line it contains, or 0.
type outputLine struct {
	Text  string
	Quote int
	First bool // the first line showing that quote, which links point to
}

type outputPart struct {
	Title string
	Lines []outputLine
}

// splitOutput turns collected evidence into titled parts and marks the lines
// the model quoted. found says which quotes are still there.
func splitOutput(evidence Output, quotes []string) (parts []outputPart, found []bool) {
	found = make([]bool, len(quotes))
	add := func(title, text string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		part := outputPart{Title: title}
		for _, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
			out, flat := outputLine{Text: line}, strings.Join(strings.Fields(line), " ")
			for i, quote := range quotes {
				if q := strings.TrimSuffix(quote, "…"); q != "" && strings.Contains(flat, q) {
					out.Quote, out.First = i+1, !found[i]
					found[i] = true
					break
				}
			}
			part.Lines = append(part.Lines, out)
		}
		parts = append(parts, part)
	}
	current, previous := evidence.Logs, ""
	if i := strings.Index(current, "[previous=true]\n"); i >= 0 {
		current, previous = current[:i], current[i+len("[previous=true]\n"):]
	}
	add("Run before the last restart", previous)
	add("Latest run", strings.TrimPrefix(current, "[previous=false]\n"))
	add("Pod events", evidence.Events)
	return parts, found
}

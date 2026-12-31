//go:build e2e

package e2e

import (
	"bufio"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"sync"
	"testing"
	"time"

	v1 "ai-operator/api/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

const (
	noHurry = 600 // seconds, the Kubernetes default for a progress deadline
	hurry   = 20
)

// await fails the test if the fault it waits for never happens.
func (e *env) await(what string, happened <-chan struct{}) {
	e.Helper()
	select {
	case <-happened:
	case <-time.After(2 * time.Minute):
		e.Fatalf("%s did not happen", what)
	}
}

// TestCrash kills the operator before and after every write of a repair and of
// a repair that has to be rolled back. A new process must bring both to the
// end they would have had anyway.
func TestCrash(t *testing.T) {
	for _, repair := range []struct {
		name  string
		image string
		want  outcome
		at    map[string]point
	}{
		{"good image", goodImage, outcome{phase: v1.PhaseResolved, image: goodImage, changes: 1}, map[string]point{
			"intent":  {phase: v1.PhaseExecuting},
			"change":  {change: 1},
			"record":  {phase: v1.PhaseVerifying},
			"outcome": {phase: v1.PhaseResolved},
		}},
		{"bad image", worseImage, outcome{phase: v1.PhaseRolledBack, image: brokenImage, changes: 2}, map[string]point{
			"rollback": {change: 2},
			"outcome":  {phase: v1.PhaseRolledBack},
		}},
	} {
		t.Run(repair.name+"/never", func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			o := e.start()
			e.deploy(noHurry)
			fix := e.proposed()
			e.approve(o.address, fix, repair.image)
			e.expect(fix, repair.want)
		})
		for name, at := range repair.at {
			for _, when := range []string{"before", "after"} {
				t.Run(repair.name+"/"+when+" the "+name, func(t *testing.T) {
					t.Parallel()
					e := newEnv(t)
					o := e.start()
					e.deploy(noHurry)
					fix := e.proposed()
					dead := make(chan struct{})
					if when == "before" {
						o.proxy.onceBefore(at, func() bool { o.kill(); close(dead); return false })
					} else {
						o.proxy.onceAfter(at, func() { o.kill(); close(dead) })
					}
					e.approve(o.address, fix, repair.image)
					e.await("the crash", dead)
					e.start()
					e.expect(fix, repair.want)
				})
			}
		}
	}
}

// TestSomebodyElse changes the Deployment while the operator is at work. What
// they set must stay, and the record must not claim it.
func TestSomebodyElse(t *testing.T) {
	setOther := func(e *env) { e.setImage(otherImage) }
	for _, tc := range []struct {
		name   string
		image  string // approved
		do     func(*env)
		before point
		after  point
		want   outcome
	}{
		{name: "sets an image just before the intent is stored", image: goodImage, do: setOther, before: point{phase: v1.PhaseExecuting},
			want: outcome{v1.PhaseFailed, otherImage, 0, "nothing was changed"}},
		{name: "sets an image just before the change", image: goodImage, do: setOther, before: point{change: 1},
			want: outcome{v1.PhaseFailed, otherImage, 0, "nothing was changed"}},
		{name: "makes the approved change first", image: goodImage, do: func(e *env) { e.setImage(goodImage) }, before: point{change: 1},
			want: outcome{v1.PhaseFailed, goodImage, 0, "nothing was changed"}},
		{name: "sets an image right after the change", image: goodImage, do: setOther, after: point{change: 1},
			want: outcome{v1.PhaseObsolete, otherImage, 1, "someone else replaced the approved value"}},
		{name: "sets an image just before the rollback", image: worseImage, do: setOther, before: point{change: 2},
			want: outcome{v1.PhaseObsolete, otherImage, 1, "someone else replaced the approved value"}},
		{name: "scales right after the change", image: worseImage, do: func(e *env) { e.kubectl("scale", "deployment/web", "--replicas=2") }, after: point{change: 1},
			want: outcome{v1.PhaseFailed, worseImage, 1, "left as it is"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			o := e.start()
			e.deploy(noHurry)
			fix := e.proposed()
			if tc.before != (point{}) {
				o.proxy.onceBefore(tc.before, func() bool { tc.do(e); return true })
			} else {
				o.proxy.onceAfter(tc.after, func() { tc.do(e) })
			}
			e.approve(o.address, fix, tc.image)
			e.expect(fix, tc.want)
		})
	}
}

// TestScaledToZero leaves nothing running that could show that the change works.
func TestScaledToZero(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	o := e.start()
	e.deploy(noHurry)
	fix := e.proposed()
	scaled := make(chan struct{})
	o.proxy.onceAfter(point{change: 1}, func() { e.kubectl("scale", "deployment/web", "--replicas=0"); close(scaled) })
	e.approve(o.address, fix, goodImage)
	e.await("the change", scaled)
	e.stillVerifying(fix, "nothing is running")
}

// TestNodeReadFails loses one read of the Node, which decides whether a memory
// change is offered for a container that ran out of memory.
func TestNodeReadFails(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.apply("../examples/node-reader-rbac.yaml")
	o := e.start()
	o.proxy.failNextRead("nodes")
	e.deploy(noHurry, func(c *corev1.Container) {
		c.Image, c.Command = goodImage, []string{"tail", "/dev/zero"}
		c.Resources.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("32Mi")}
	})
	fix := e.suggestion(e.proposed())
	if o.proxy.failsRead("nodes") {
		t.Error("the Node was never read")
	}
	if fix.Spec.Action != "increase_memory" {
		t.Errorf("offered %q for %s: %v", fix.Spec.Action, fix.Spec.FailureReason, fix.Spec.Evidence)
	}
}

// TestUndoneWhileDown runs "kubectl rollout undo" between the crash and the
// restart. It also removes the operator's mark, so nothing is left that says
// the change was made: the record has to say that it cannot know.
func TestUndoneWhileDown(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	o := e.start()
	e.deploy(noHurry)
	fix := e.proposed()
	dead := make(chan struct{})
	o.proxy.onceAfter(point{change: 1}, func() { o.kill(); close(dead) })
	e.approve(o.address, fix, goodImage)
	e.await("the crash", dead)
	e.kubectl("rollout", "status", "deployment/web", "--timeout=120s")
	e.kubectl("rollout", "undo", "deployment/web")
	e.start()
	e.expect(fix, outcome{v1.PhaseFailed, brokenImage, 1, "may have been applied"})
}

// missedDeadline waits until the broken rollout has exceeded its progress
// deadline, as it has after ten minutes with the default.
func (e *env) missedDeadline() {
	e.Helper()
	e.eventually("missed deadline", 2*time.Minute, func() (bool, string) {
		return slices.ContainsFunc(e.deployment().Status.Conditions, func(c appsv1.DeploymentCondition) bool {
			return c.Reason == "ProgressDeadlineExceeded"
		}), ""
	})
}

// TestBusyControllerManager stops the Deployment controller while a late
// approval is carried out. The Deployment then has the new image, but its
// status still tells of the deadline the broken rollout missed. The test is not
// parallel, because this stops every rollout of the cluster.
func TestBusyControllerManager(t *testing.T) {
	e := newEnv(t)
	o := e.start()
	e.deploy(hurry)
	fix := e.proposed()
	e.missedDeadline()
	resume := sync.OnceFunc(func() { e.controllerManager("CONT") })
	defer resume()
	e.controllerManager("STOP")
	e.approve(o.address, fix, goodImage)
	e.eventually("change", time.Minute, func() (bool, string) { return o.proxy.succeeded() > 0, "" })
	e.stillVerifying(fix, "the new rollout has not begun")
	resume()
	e.expect(fix, outcome{phase: v1.PhaseResolved, image: goodImage, changes: 1})
}

// TestSlowReview approves a good image after the broken rollout has already
// missed its progress deadline.
func TestSlowReview(t *testing.T) {
	for _, slowCache := range []bool{false, true} {
		name := "cache up to date"
		if slowCache {
			name = "cache behind"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			o := e.start()
			e.deploy(hurry)
			fix := e.proposed()
			e.missedDeadline()
			if !slowCache {
				e.approve(o.address, fix, goodImage)
				e.expect(fix, outcome{phase: v1.PhaseResolved, image: goodImage, changes: 1})
				return
			}
			held, release := make(chan struct{}), func() {}
			o.proxy.onceBefore(point{change: 1}, func() bool { release = o.proxy.hold("deployments"); close(held); return true })
			e.approve(o.address, fix, goodImage)
			e.await("the change", held)
			defer release()
			e.stillVerifying(fix, "it only saw the old Deployment")
			release()
			e.expect(fix, outcome{phase: v1.PhaseResolved, image: goodImage, changes: 1})
		})
	}
}

// TestDelayedLeader loses the first leader's change on the way. The second
// leader makes the change, somebody sets another image, and only then does the
// first one's request arrive.
func TestDelayedLeader(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first := e.start()
	e.deploy(noHurry)
	fix := e.proposed()
	sent, arrival := make(chan struct{}), make(chan struct{})
	arrive := sync.OnceFunc(func() { close(arrival) })
	defer arrive()
	first.proxy.onceBefore(point{change: 1}, func() bool {
		first.proxy.disconnect()
		close(sent)
		<-arrival
		return true
	})
	e.approve(first.address, fix, goodImage)
	e.await("the first leader's change", sent)
	e.start()
	want := outcome{phase: v1.PhaseResolved, image: goodImage, changes: 1}
	e.expect(fix, want)
	e.setImage(otherImage)
	arrive()
	e.eventually("answer to the delayed change", time.Minute, func() (bool, string) { return len(first.proxy.answers()) > 0, "" })
	if got := first.proxy.answers()[0]; got != http.StatusConflict {
		t.Errorf("the delayed change was answered with %d; want %d", got, http.StatusConflict)
	}
	want.image = otherImage
	e.expect(fix, want)
	select {
	case <-first.exited:
	default:
		t.Error("the first operator is still running without its lease")
	}
}

// TestInstalled uses the manifests and the image as they are shipped, and
// deletes the operator's Pod right after the approval.
func TestInstalled(t *testing.T) {
	operatorImage := os.Getenv("OPERATOR_IMAGE")
	if operatorImage == "" {
		t.Skip("set OPERATOR_IMAGE to an image that is loaded into the cluster")
	}
	t.Parallel()
	e := newEnv(t)
	e.apply("../deployment.yaml", "image: ai-operator:dev", "image: "+operatorImage)
	e.kubectl("rollout", "status", "deployment/ai-operator", "--timeout=120s")
	e.deploy(noHurry)
	fix := e.proposed()

	forward := exec.Command("kubectl", "--namespace", e.namespace, "port-forward", "deployment/ai-operator", ":8081")
	output, err := forward.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := forward.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = forward.Process.Kill()
		_ = forward.Wait()
	}()
	line, _ := bufio.NewReader(output).ReadString('\n')
	address := regexp.MustCompile(`127\.0\.0\.1:\d+`).FindString(line)
	if address == "" {
		t.Fatalf("no port was forwarded: %q", line)
	}
	e.approve(address, fix, goodImage)
	e.kubectl("delete", "pod", "--selector=app=ai-operator", "--force", "--grace-period=0")
	e.expect(fix, outcome{phase: v1.PhaseResolved, image: goodImage})
	if got := e.deployment().Generation; got != 2 {
		t.Errorf("the Deployment was changed %d times; want once", got-1)
	}
}

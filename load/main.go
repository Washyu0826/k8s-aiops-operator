// Command load breaks many Deployments at the same moment and measures how the
// operator copes: how long it takes to notice, what it costs, and what it asks of
// the API server. The nodes and containers are simulated, the control plane and
// the operator (as in deployment.yaml) are real. load/cluster/setup.sh creates
// the cluster; load/README.md explains the scenarios.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"time"
)

// result is one run. Times are in seconds.
type result struct {
	Operator string `json:"operator"`
	Scenario string `json:"scenario"`
	Size     int    `json:"size"`
	Round    int    `json:"round"`
	Error    string `json:"error,omitempty"`

	// Noticed is from a failure to its suggestion. In the image scenario the
	// failures are older than the operator, so it is from the operator's start.
	Noticed spread `json:"noticed"`
	Missed  int    `json:"missed"` // failures without a suggestion at the deadline
	Storm   usage  `json:"storm"`  // until the last failure was noticed
	Steady  usage  `json:"steady"` // the minute after that

	// Repaired is from the approval of everything at once to each result.
	Repaired *spread        `json:"repaired,omitempty"`
	Results  map[string]int `json:"results,omitempty"`
	Repair   *usage         `json:"repair,omitempty"`

	// Explained is from a failure to the model's answer, in the model scenario.
	Explained *spread `json:"explained,omitempty"`

	IdleMemoryMiB float64 `json:"idleMemoryMiB"` // before anything fails; not in the image scenario
	PeakMemoryMiB float64 `json:"peakMemoryMiB"`
	Restarts      int     `json:"restarts"`
	StoppedFor    string  `json:"stoppedFor,omitempty"` // why the operator last restarted
	PodKiB        float64 `json:"podKiB"`               // size of one Pod as JSON
	Log           string  `json:"log,omitempty"`        // end of the operator's log if something went wrong
}

type spread struct {
	P50 float64 `json:"p50"`
	P95 float64 `json:"p95"`
	Max float64 `json:"max"`
}

func spreadOf(values []float64) spread {
	if len(values) == 0 {
		return spread{}
	}
	slices.Sort(values)
	at := func(q float64) float64 { return round(values[int(q*float64(len(values)-1)+0.5)]) }
	return spread{P50: at(0.5), P95: at(0.95), Max: at(1)}
}

func round(v float64) float64 {
	v, _ = strconv.ParseFloat(strconv.FormatFloat(v, 'f', 3, 64), 64)
	return v
}

func main() {
	operators := flag.String("operators", "ai-operator:dev", "Comma-separated operator images to compare, loaded into the cluster, each optionally with its manifest: image=path")
	scenarios := flag.String("scenarios", "crash,image", "Comma-separated scenarios: crash, image, model")
	sizes := flag.String("sizes", "100,500,1000", "Comma-separated numbers of Deployments that fail")
	rounds := flag.Int("rounds", 1, "How often to repeat everything")
	deadline := flag.Duration("deadline", 10*time.Minute, "How long the operator may take for all failures")
	out := flag.String("out", "load.jsonl", "File to append one JSON line per run to")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, strings.Split(*operators, ","), strings.Split(*scenarios, ","), strings.Split(*sizes, ","), *rounds, *deadline, *out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, operators, scenarios, sizes []string, rounds int, deadline time.Duration, out string) error {
	file, err := os.OpenFile(out, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer file.Close()
	lab, err := newLab(ctx)
	if err != nil {
		return err
	}
	var results []result
	// Operators alternate, so that a machine that gets slower hits both.
	for n := 1; n <= rounds; n++ {
		for _, scenario := range scenarios {
			for _, text := range sizes {
				size, err := strconv.Atoi(text)
				if err != nil {
					return err
				}
				for _, operator := range operators {
					image, manifest, ok := strings.Cut(operator, "=")
					if !ok {
						manifest = "deployment.yaml"
					}
					r := result{Operator: image, Scenario: scenario, Size: size, Round: n}
					if err := lab.measure(ctx, &r, manifest, deadline); err != nil {
						r.Error = err.Error()
					}
					results = append(results, r)
					line, err := json.Marshal(r)
					if err != nil {
						return err
					}
					fmt.Println(string(line))
					if _, err := fmt.Fprintln(file, string(line)); err != nil {
						return err
					}
					if ctx.Err() != nil {
						return ctx.Err()
					}
				}
			}
		}
	}
	fmt.Println(table(results))
	return nil
}

// table is the summary for people.
func table(results []result) string {
	var b strings.Builder
	b.WriteString("\n| Operator | Scenario | Failures | Noticed p50 / p95 / max (s) | Missed | Repaired p50 / p95 / max (s) | Results | " +
		"Operator CPU (s) | Idle / peak memory (MiB) | Requests per failure | API server CPU (s) | Event lists (ms each) | Steady CPU (cores) | Steady requests/s | Restarts |\n")
	b.WriteString(strings.Repeat("|---", 15) + "|\n")
	for _, r := range results {
		repaired, outcome := "", ""
		if r.Repaired != nil {
			repaired = fmt.Sprintf("%.1f / %.1f / %.1f", r.Repaired.P50, r.Repaired.P95, r.Repaired.Max)
		}
		if r.Results != nil {
			outcome = strings.Trim(fmt.Sprint(r.Results), "map[]")
		}
		if r.Explained != nil {
			outcome += fmt.Sprintf(" explained %.1f / %.1f / %.1f", r.Explained.P50, r.Explained.P95, r.Explained.Max)
		}
		if r.Error != "" {
			outcome += " " + r.Error
		}
		fmt.Fprintf(&b, "| %s | %s | %d | %.1f / %.1f / %.1f | %d | %s | %s | %.1f | %.0f / %.0f | %.1f | %.1f | %.1f | %.3f | %.1f | %d %s |\n",
			r.Operator, r.Scenario, r.Size, r.Noticed.P50, r.Noticed.P95, r.Noticed.Max, r.Missed, repaired, outcome,
			r.Storm.OperatorCPU, r.IdleMemoryMiB, r.PeakMemoryMiB, r.Storm.Requests/float64(r.Size), r.Storm.APIServerCPU, r.Storm.EventListMillis,
			r.Steady.OperatorCPU/max(r.Steady.Seconds, 1), r.Steady.Requests/max(r.Steady.Seconds, 1), r.Restarts, r.StoppedFor)
	}
	return b.String()
}

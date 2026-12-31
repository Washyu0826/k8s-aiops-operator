package metrics

import (
	"encoding/json"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	v1 "ai-operator/api/v1"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/yaml"
)

var (
	selectorPattern = regexp.MustCompile(`\b(ai_operator_[a-z_]+)(?:\{([^}]*)\})?`)
	matcherPattern  = regexp.MustCompile(`(\w+)(=~|!~|!=|=)"((?:[^"\\]|\\.)*)"`)
)

// Prometheus evaluates a misspelled metric or label value to "no data", so a
// broken alert looks exactly like a healthy system. Every ai_operator_ selector
// in the alerts and the dashboard must match a series the operator exports.
func TestAlertsAndDashboardUseExportedSeries(t *testing.T) {
	series := exportedSeries(t)
	expressions := append(alertExpressions(t), dashboardExpressions(t)...)
	checked := 0
	for _, expression := range expressions {
		for _, selector := range selectorPattern.FindAllStringSubmatch(expression, -1) {
			checked++
			if !matchesAny(t, series, selector[1], selector[2]) {
				t.Errorf("no exported series matches %s\nin %s", selector[0], expression)
			}
		}
	}
	if checked < 10 {
		t.Fatalf("only %d selectors found; the parsing is broken", checked)
	}
	for _, typo := range [][2]string{{"ai_operator_remediation_total", ""}, {"ai_operator_remediations_total", `outcome="rolledback"`}} {
		if matchesAny(t, series, typo[0], typo[1]) {
			t.Errorf("the check accepts %v", typo)
		}
	}
}

func TestEveryAlertHasARunbookSection(t *testing.T) {
	doc, err := os.ReadFile("../../docs/monitoring.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range alertRules(t) {
		if !strings.Contains(string(doc), "\n### "+rule.Alert+"\n") {
			t.Errorf("docs/monitoring.md has no section for %s", rule.Alert)
		}
		if want := "docs/monitoring.md#" + strings.ToLower(rule.Alert); rule.Annotations["runbook"] != want {
			t.Errorf("%s links to %q, want %q", rule.Alert, rule.Annotations["runbook"], want)
		}
	}
}

type alertRule struct {
	Alert       string            `json:"alert"`
	Expr        string            `json:"expr"`
	Annotations map[string]string `json:"annotations"`
}

func alertRules(t *testing.T) []alertRule {
	t.Helper()
	raw, err := os.ReadFile("../../monitoring/alerts.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Spec struct {
			Groups []struct {
				Rules []alertRule `json:"rules"`
			} `json:"groups"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	var out []alertRule
	for _, group := range manifest.Spec.Groups {
		out = append(out, group.Rules...)
	}
	return out
}

func alertExpressions(t *testing.T) []string {
	var out []string
	for _, rule := range alertRules(t) {
		out = append(out, rule.Expr)
	}
	return out
}

func dashboardExpressions(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile("../../monitoring/dashboard.json")
	if err != nil {
		t.Fatal(err)
	}
	var dashboard struct {
		Panels []struct {
			Targets []struct {
				Expr string `json:"expr"`
			} `json:"targets"`
		} `json:"panels"`
	}
	if err := json.Unmarshal(raw, &dashboard); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, panel := range dashboard.Panels {
		for _, target := range panel.Targets {
			out = append(out, target.Expr)
		}
	}
	return out
}

// exportedSeries lists the labels of every series by metric name, spelling out
// histogram suffixes and buckets the way a scrape does.
func exportedSeries(t *testing.T) map[string][]map[string]string {
	t.Helper()
	InitModel("provider", "model")
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	var objects []v1.FixSuggestion
	for _, phase := range phases[1:] {
		for _, action := range actions {
			fix := v1.FixSuggestion{Spec: v1.FixSuggestionSpec{Action: action}, Status: v1.FixSuggestionStatus{
				Phase: phase, DiagnosedAt: ago(0), ExecutedAt: ago(0), Approval: &v1.ApprovalInfo{At: ago(0)},
			}}
			fix.Name, fix.Namespace = strings.ToLower(phase+"-"+strings.ReplaceAll(action, "_", "-")), "default"
			objects = append(objects, fix)
		}
	}
	elected := make(chan struct{})
	close(elected)
	state := prometheus.NewRegistry()
	state.MustRegister(&StateCollector{
		Reader:    fake.NewClientBuilder().WithScheme(scheme).WithLists(&v1.FixSuggestionList{Items: objects}).Build(),
		Namespace: "default", Elected: elected,
	})
	families, err := prometheus.Gatherers{ctrlmetrics.Registry, state}.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]map[string]string{}
	for _, family := range families {
		name := family.GetName()
		for _, metric := range family.Metric {
			labels := map[string]string{}
			for _, label := range metric.Label {
				labels[label.GetName()] = label.GetValue()
			}
			if family.GetType() != dto.MetricType_HISTOGRAM {
				out[name] = append(out[name], labels)
				continue
			}
			out[name+"_count"] = append(out[name+"_count"], labels)
			out[name+"_sum"] = append(out[name+"_sum"], labels)
			for _, bucket := range metric.Histogram.Bucket {
				withBound := map[string]string{"le": strconv.FormatFloat(bucket.GetUpperBound(), 'g', -1, 64)}
				for k, v := range labels {
					withBound[k] = v
				}
				out[name+"_bucket"] = append(out[name+"_bucket"], withBound)
			}
		}
	}
	return out
}

func matchesAny(t *testing.T, series map[string][]map[string]string, name, matchers string) bool {
	t.Helper()
candidates:
	for _, labels := range series[name] {
		for _, m := range matcherPattern.FindAllStringSubmatch(matchers, -1) {
			if strings.HasPrefix(m[3], "$") {
				continue // a dashboard variable
			}
			value, ok := labels[m[1]]
			var match bool
			if strings.HasSuffix(m[2], "~") {
				match = regexp.MustCompile("^(?:" + strings.ReplaceAll(m[3], `\\`, `\`) + ")$").MatchString(value)
			} else {
				match = value == m[3]
			}
			if !ok || match == strings.HasPrefix(m[2], "!") {
				continue candidates
			}
		}
		return true
	}
	return false
}

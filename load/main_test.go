package main

import (
	"strings"
	"testing"
	"time"
)

func TestSpreadOf(t *testing.T) {
	var values []float64
	for i := 100; i > 0; i-- {
		values = append(values, float64(i))
	}
	if got, want := spreadOf(values), (spread{P50: 51, P95: 95, Max: 100}); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if got := spreadOf([]float64{3}); got != (spread{3, 3, 3}) {
		t.Errorf("one value: %+v", got)
	}
	if got := spreadOf(nil); got != (spread{}) {
		t.Errorf("no values: %+v", got)
	}
}

const operatorMetrics = `
# TYPE process_cpu_seconds_total counter
process_cpu_seconds_total %CPU
# TYPE rest_client_requests_total counter
rest_client_requests_total{code="200",method="GET"} %GET
rest_client_requests_total{code="201",method="POST"} 5
# TYPE controller_runtime_reconcile_time_seconds histogram
controller_runtime_reconcile_time_seconds_bucket{controller="pod-detection",le="+Inf"} %N
controller_runtime_reconcile_time_seconds_sum{controller="pod-detection"} %SUM
controller_runtime_reconcile_time_seconds_count{controller="pod-detection"} %N
`

const serverMetrics = `
# TYPE process_cpu_seconds_total counter
process_cpu_seconds_total 30
# TYPE apiserver_request_duration_seconds histogram
apiserver_request_duration_seconds_bucket{resource="events",verb="LIST",scope="namespace",le="+Inf"} %N
apiserver_request_duration_seconds_sum{resource="events",verb="LIST",scope="namespace"} %SUM
apiserver_request_duration_seconds_count{resource="events",verb="LIST",scope="namespace"} %N
apiserver_request_duration_seconds_bucket{resource="events",verb="POST",scope="resource",le="+Inf"} 1000
apiserver_request_duration_seconds_sum{resource="events",verb="POST",scope="resource"} 1000
apiserver_request_duration_seconds_count{resource="events",verb="POST",scope="resource"} 1000
`

func take(t *testing.T, at time.Time, operator, server []string) snapshot {
	t.Helper()
	s := snapshot{at: at}
	var err error
	if s.operator, err = parse([]byte(strings.NewReplacer(operator...).Replace(operatorMetrics))); err != nil {
		t.Fatal(err)
	}
	if s.apis, err = parse([]byte(strings.NewReplacer(server...).Replace(serverMetrics))); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestUsageBetweenSnapshots(t *testing.T) {
	start := time.Now()
	before := take(t, start, []string{"%CPU", "2", "%GET", "10", "%N", "4", "%SUM", "1"}, []string{"%N", "100", "%SUM", "1"})
	after := take(t, start.Add(time.Minute), []string{"%CPU", "3.5", "%GET", "40", "%N", "8", "%SUM", "2"}, []string{"%N", "120", "%SUM", "2"})
	u := after.since(before)
	if u.Seconds != 60 || u.OperatorCPU != 1.5 || u.Requests != 30 || u.EventLists != 20 || u.EventListMillis != 50 {
		t.Errorf("got %+v", u)
	}
	if u.Reconciles["pod-detection"] != 4 || u.ReconcileMillis["pod-detection"] != 250 {
		t.Errorf("reconciles: %v, %v", u.Reconciles, u.ReconcileMillis)
	}
	// The operator was restarted: its counters start from zero.
	restarted := take(t, start.Add(time.Minute), []string{"%CPU", "1", "%GET", "3", "%N", "1", "%SUM", "0.5"}, []string{"%N", "100", "%SUM", "1"})
	if u := restarted.since(before); u.OperatorCPU != 1 || u.Requests != 8 || u.EventListMillis != 0 {
		t.Errorf("after a restart: %+v", u)
	}
}

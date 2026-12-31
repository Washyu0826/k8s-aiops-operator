package memory

import (
	"strings"
	"testing"

	v1 "ai-operator/api/v1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func plan(t *testing.T, limit, request, approved string, replicas int32) Plan {
	t.Helper()
	p, err := NewPlan(v1.MemoryResources{Limit: limit, Request: request}, approved, replicas)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSuggestedIsOnePointFiveRoundedUp(t *testing.T) {
	for in, want := range map[string]string{"32Mi": "48Mi", "100Mi": "150Mi", "33Mi": "50Mi", "1Gi": "1536Mi"} {
		if got := Suggested(resource.MustParse(in)); got.String() != want {
			t.Errorf("Suggested(%s) = %s, want %s", in, got.String(), want)
		}
	}
}

func TestRequestScalesWithLimit(t *testing.T) {
	p := plan(t, "64Mi", "32Mi", "96Mi", 1)
	if p.NewRequest.String() != "48Mi" {
		t.Fatalf("request = %s, want 48Mi", p.NewRequest.String())
	}
	if p := plan(t, "64Mi", "", "96Mi", 1); !p.NewRequest.IsZero() {
		t.Fatalf("an unset request must stay unset, got %s", p.NewRequest.String())
	}
}

func TestFactorBounds(t *testing.T) {
	for approved, ok := range map[string]bool{"39Mi": false, "40Mi": true, "48Mi": true, "64Mi": true, "65Mi": false, "16Mi": false} {
		err := plan(t, "32Mi", "", approved, 1).Validate(nil, nil)
		if (err == nil) != ok {
			t.Errorf("%s: err=%v, want ok=%v", approved, err, ok)
		}
	}
}

func TestLimitRangeMaximum(t *testing.T) {
	lr := corev1.LimitRange{ObjectMeta: metav1.ObjectMeta{Name: "caps"}, Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{
		Type: corev1.LimitTypeContainer, Max: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("48Mi")},
	}}}}
	if err := plan(t, "32Mi", "", "48Mi", 1).Validate([]corev1.LimitRange{lr}, nil); err != nil {
		t.Fatalf("at the maximum: %v", err)
	}
	if err := plan(t, "32Mi", "", "56Mi", 1).Validate([]corev1.LimitRange{lr}, nil); err == nil || !strings.Contains(err.Error(), "caps") {
		t.Fatalf("over the maximum: %v", err)
	}
}

func TestQuotaCountsEveryReplica(t *testing.T) {
	quota := func(used string) corev1.ResourceQuota {
		q := corev1.ResourceQuota{
			ObjectMeta: metav1.ObjectMeta{Name: "team"},
			Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourceLimitsMemory: resource.MustParse("200Mi")}},
		}
		if used != "" {
			q.Status.Used = corev1.ResourceList{corev1.ResourceLimitsMemory: resource.MustParse(used)}
		}
		return q
	}
	// 3 replicas x (48Mi - 32Mi) = 48Mi more.
	if err := plan(t, "32Mi", "", "48Mi", 3).Validate(nil, []corev1.ResourceQuota{quota("152Mi")}); err != nil {
		t.Fatalf("fits exactly: %v", err)
	}
	if err := plan(t, "32Mi", "", "48Mi", 3).Validate(nil, []corev1.ResourceQuota{quota("160Mi")}); err == nil {
		t.Fatal("expected the quota to reject the change")
	}
	if err := plan(t, "32Mi", "", "48Mi", 3).Validate(nil, []corev1.ResourceQuota{quota("")}); err == nil {
		t.Fatal("unknown quota usage must fail closed")
	}
}

func TestRequestQuota(t *testing.T) {
	q := corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "team"},
		Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourceRequestsMemory: resource.MustParse("100Mi")}},
		Status:     corev1.ResourceQuotaStatus{Used: corev1.ResourceList{corev1.ResourceRequestsMemory: resource.MustParse("90Mi")}},
	}
	// request 16Mi -> 24Mi on 2 replicas = 16Mi more than the 10Mi left.
	if err := plan(t, "32Mi", "16Mi", "48Mi", 2).Validate(nil, []corev1.ResourceQuota{q}); err == nil {
		t.Fatal("expected the request quota to reject the change")
	}
}

func TestUnusableInputs(t *testing.T) {
	for _, tc := range []struct{ limit, approved string }{{"", "48Mi"}, {"32Mi", "lots"}, {"0", "48Mi"}} {
		if _, err := NewPlan(v1.MemoryResources{Limit: tc.limit}, tc.approved, 1); err == nil {
			t.Errorf("limit=%q approved=%q: expected an error", tc.limit, tc.approved)
		}
	}
}

// The page offers these values as buttons, so none may be refused.
func TestOfferedLimitsAreAccepted(t *testing.T) {
	for _, limit := range []string{"1", "3", "1000", "900Ki", "1Mi", "3Mi", "100M", "512Mi", "1500Mi", "3G"} {
		old := resource.MustParse(limit)
		low, high := Bounds(old)
		for _, value := range []resource.Quantity{low, high} {
			plan, err := NewPlan(v1.MemoryResources{Limit: limit}, value.String(), 1)
			if err != nil {
				t.Fatal(err)
			}
			if err := plan.Validate(nil, nil); err != nil {
				t.Errorf("limit %s: offered %s: %v", limit, value.String(), err)
			}
		}
	}
}

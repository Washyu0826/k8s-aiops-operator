// Package memory holds the policy for a human-approved container memory
// increase. Both the approval API and the executor apply it, so a value that
// passed review is re-checked against current quotas immediately before use.
package memory

import (
	"fmt"
	"math/big"

	v1 "ai-operator/api/v1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// An approved limit must be 1.25x to 2x the limit observed at diagnosis:
// enough to matter, small enough that a wrong diagnosis stays cheap.
const (
	minNumerator, minDenominator = 5, 4
	maxNumerator, maxDenominator = 2, 1
)

const mebibyte = 1 << 20

// Suggested is the value the review form pre-fills: 1.5x, rounded up to Mi.
func Suggested(oldLimit resource.Quantity) resource.Quantity {
	return *resource.NewQuantity(roundUp(oldLimit.Value()*3/2), resource.BinarySI)
}

// Bounds returns the smallest and the largest limit that Validate accepts for
// oldLimit. The smallest is rounded up to Mi when that still fits.
func Bounds(oldLimit resource.Quantity) (low, high resource.Quantity) {
	high = oldLimit.DeepCopy()
	high.Add(oldLimit)
	v := (oldLimit.Value()*minNumerator + minDenominator - 1) / minDenominator
	if up := roundUp(v); up <= high.Value() {
		v = up
	}
	return *resource.NewQuantity(v, resource.BinarySI), high
}

func roundUp(v int64) int64 { return (v + mebibyte - 1) / mebibyte * mebibyte }

// ScaledRequest keeps the request:limit ratio. A zero old request stays zero.
func ScaledRequest(oldLimit, oldRequest, newLimit resource.Quantity) resource.Quantity {
	if oldRequest.IsZero() || oldLimit.IsZero() {
		return resource.Quantity{}
	}
	v := new(big.Int).Mul(big.NewInt(oldRequest.Value()), big.NewInt(newLimit.Value()))
	v.Quo(v, big.NewInt(oldLimit.Value()))
	return *resource.NewQuantity(v.Int64(), resource.BinarySI)
}

// Plan is a proposed change for every replica of one container.
type Plan struct {
	OldLimit, OldRequest resource.Quantity
	NewLimit, NewRequest resource.Quantity
	Replicas             int32
}

// NewPlan parses the diagnosed baseline and the approved limit.
func NewPlan(baseline v1.MemoryResources, approvedLimit string, replicas int32) (Plan, error) {
	oldLimit, err := resource.ParseQuantity(baseline.Limit)
	if err != nil || oldLimit.Sign() <= 0 {
		return Plan{}, fmt.Errorf("the diagnosed memory limit %q is not usable", baseline.Limit)
	}
	var oldRequest resource.Quantity
	if baseline.Request != "" {
		if oldRequest, err = resource.ParseQuantity(baseline.Request); err != nil {
			return Plan{}, fmt.Errorf("the diagnosed memory request %q is not usable", baseline.Request)
		}
	}
	newLimit, err := resource.ParseQuantity(approvedLimit)
	if err != nil {
		return Plan{}, fmt.Errorf("%q is not a memory quantity", approvedLimit)
	}
	return Plan{
		OldLimit: oldLimit, OldRequest: oldRequest,
		NewLimit: newLimit, NewRequest: ScaledRequest(oldLimit, oldRequest, newLimit),
		Replicas: replicas,
	}, nil
}

// Validate checks the factor bounds, every Container LimitRange maximum, and
// whether the namespace quotas can absorb the change on all replicas. A quota
// whose usage has not been reported yet fails closed.
func (p Plan) Validate(limitRanges []corev1.LimitRange, quotas []corev1.ResourceQuota) error {
	if !atLeast(p.NewLimit, p.OldLimit, minNumerator, minDenominator) || !atMost(p.NewLimit, p.OldLimit, maxNumerator, maxDenominator) {
		return fmt.Errorf("the new limit %s must be between 1.25x and 2x the current limit %s", p.NewLimit.String(), p.OldLimit.String())
	}
	for _, lr := range limitRanges {
		for _, item := range lr.Spec.Limits {
			if item.Type != corev1.LimitTypeContainer {
				continue
			}
			if max, ok := item.Max[corev1.ResourceMemory]; ok && p.NewLimit.Cmp(max) > 0 {
				return fmt.Errorf("the new limit %s exceeds the LimitRange %s maximum %s", p.NewLimit.String(), lr.Name, max.String())
			}
		}
	}
	limitDelta := delta(p.OldLimit, p.NewLimit, p.Replicas)
	requestDelta := delta(p.OldRequest, p.NewRequest, p.Replicas)
	for _, quota := range quotas {
		for name, increase := range map[corev1.ResourceName]resource.Quantity{
			corev1.ResourceLimitsMemory:   limitDelta,
			corev1.ResourceRequestsMemory: requestDelta,
			corev1.ResourceMemory:         requestDelta,
		} {
			hard, ok := quota.Spec.Hard[name]
			if !ok || increase.Sign() <= 0 {
				continue
			}
			used, ok := quota.Status.Used[name]
			if !ok {
				return fmt.Errorf("ResourceQuota %s has not reported %s usage yet", quota.Name, name)
			}
			total := used.DeepCopy()
			total.Add(increase)
			if total.Cmp(hard) > 0 {
				return fmt.Errorf("ResourceQuota %s would exceed %s: %s used + %s more > %s", quota.Name, name, used.String(), increase.String(), hard.String())
			}
		}
	}
	return nil
}

func delta(oldValue, newValue resource.Quantity, replicas int32) resource.Quantity {
	v := new(big.Int).Sub(big.NewInt(newValue.Value()), big.NewInt(oldValue.Value()))
	v.Mul(v, big.NewInt(int64(replicas)))
	return *resource.NewQuantity(v.Int64(), resource.BinarySI)
}

// atLeast reports value >= base*num/den without floating point.
func atLeast(value, base resource.Quantity, num, den int64) bool {
	return scaled(value, den).Cmp(scaled(base, num)) >= 0
}

func atMost(value, base resource.Quantity, num, den int64) bool {
	return scaled(value, den).Cmp(scaled(base, num)) <= 0
}

func scaled(q resource.Quantity, factor int64) *big.Int {
	return new(big.Int).Mul(big.NewInt(q.Value()), big.NewInt(factor))
}

package transcode

import (
	"math"
	"os"
	"strconv"
	"strings"
	"testing"
)

// hpaDesired is the HPA's arithmetic for a KEDA external AverageValue metric:
// the metric value is divided by the Pod count before the ratio is compared to
// the target (targetQueryValue 1 here), and a ratio inside the tolerance leaves
// the replica count alone. The calculation belongs in a test: no jellyscale
// process reads KEDA or drives the HPA.
func hpaDesired(value float64, current, minimum, maximum int32, tolerance float64) int32 {
	ratio := value / float64(current)
	desired := current
	if math.Abs(ratio-1) > tolerance {
		desired = int32(math.Ceil(float64(current) * ratio))
	}
	return min(max(desired, minimum), maximum)
}

func hpaConfig(t *testing.T) (int32, int32) {
	t.Helper()
	raw, err := os.ReadFile("../../deploy/kustomize/components/autoscaling/scaledobject.yaml")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		for _, key := range []string{"minReplicaCount", "maxReplicaCount", "targetQueryValue"} {
			if value, ok := strings.CutPrefix(strings.TrimSpace(line), key+":"); ok {
				found[key] = strings.Trim(strings.TrimSpace(value), `"`)
			}
		}
	}
	if found["targetQueryValue"] != "1" {
		t.Fatalf("targetQueryValue is %q, these cases assume 1", found["targetQueryValue"])
	}
	minimum, err := strconv.ParseInt(found["minReplicaCount"], 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	maximum, err := strconv.ParseInt(found["maxReplicaCount"], 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	return int32(minimum), int32(maximum)
}

// The matrix of query values and replica states. With maxReplicaCount 3 the
// component is a 2-to-3 switch on any demand, not a graduated scale-out; the
// values above 3 are what the query itself can return.
func TestHPAArithmeticOfTheScalingQuery(t *testing.T) {
	minimum, maximum := hpaConfig(t)
	if minimum != 2 || maximum != 3 {
		t.Fatalf("HPA bounds are %d to %d, want 2 to 3", minimum, maximum)
	}
	const tolerance = 0.1
	cases := []struct {
		value   float64
		current int32
		want    int32
	}{
		{2, 2, 2}, // ratio 1: no change
		{2, 3, 2}, // ratio 0.667: decisive scale-down
		{3, 2, 3}, // ratio 1.5: decisive scale-up
		{3, 3, 3},
		{4, 2, 3}, // the query can ask for 4 or 10; the HPA cannot
		{4, 3, 3},
		{10, 2, 3},
		{10, 3, 3},
		{2.1, 2, 2},  // ratio 1.05: inside the 0.1 tolerance, so no change
		{2.19, 2, 2}, // ratio 1.095: still inside
		{2.21, 2, 3}, // ratio 1.105: outside, so scale up
		{2.8, 3, 3},  // ratio 0.933: inside, so no change
		{2.7, 3, 3},  // ratio 0.9: still inside
		{3.2, 3, 3},  // ratio 1.067: inside, so no change
	}
	for _, test := range cases {
		if got := hpaDesired(test.value, test.current, minimum, maximum, tolerance); got != test.want {
			t.Errorf("query value %v at %d replicas wants %d, got %d", test.value, test.current, test.want, got)
		}
	}
	// Every positive demand term makes the query answer at least 3, and every
	// value above the maximum still asks for exactly the third replica.
	for _, value := range []float64{3, 4, 5, 7, 10, 100} {
		for _, current := range []int32{2, 3} {
			if got := hpaDesired(value, current, minimum, maximum, tolerance); got != 3 {
				t.Errorf("demand %v at %d replicas wants 3, got %d", value, current, got)
			}
		}
	}
}

package media

import "testing"

// A peak is measured only if it could be stored as one: a figure that is not
// there, or that contradicts itself, is never taken for a light film's.
func TestAPeakIsMeasuredOnlyWhenItHoldsTogether(t *testing.T) {
	for _, each := range []struct {
		name     string
		peak     Peak
		measured bool
	}{
		{"nothing measured", Peak{}, false},
		{"a heavy film", Peak{Bps: 8_000_000, VideoBps: 7_000_000, InitBytes: 4_000, Exact: true}, true},
		{"a film with no picture rate", Peak{Bps: 1, VideoBps: 0}, true},
		{"a picture that is all of it", Peak{Bps: 5, VideoBps: 5}, true},
		{"init bytes with no rate", Peak{InitBytes: 4_000}, false},
		{"a picture heavier than the whole", Peak{Bps: 5, VideoBps: 6}, false},
		{"a negative picture rate", Peak{Bps: 5, VideoBps: -1}, false},
		{"negative init bytes", Peak{Bps: 5, VideoBps: 5, InitBytes: -1}, false},
		{"a negative rate", Peak{Bps: -5, VideoBps: -6}, false},
	} {
		t.Run(each.name, func(t *testing.T) {
			if got := each.peak.Measured(); got != each.measured {
				t.Errorf("%+v is measured: %v; want %v", each.peak, got, each.measured)
			}
		})
	}
}

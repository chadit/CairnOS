package api_test

import (
	"math"
	"testing"

	"github.com/chadit/CairnOS/internal/api"
)

func TestSaturateInt32PinsOutOfRangeCounts(t *testing.T) {
	t.Parallel()

	// Inputs are int64 so the cases past the int32 range compile on a 32-bit
	// platform, where they cannot be an int and are skipped instead.
	tests := []struct {
		name string
		in   int64
		want int32
	}{
		{name: "zero", in: 0, want: 0},
		{name: "small positive", in: 7, want: 7},
		{name: "small negative", in: -7, want: -7},
		{name: "max int32", in: math.MaxInt32, want: math.MaxInt32},
		{name: "min int32", in: math.MinInt32, want: math.MinInt32},
		{name: "one past max int32", in: math.MaxInt32 + 1, want: math.MaxInt32},
		{name: "one below min int32", in: math.MinInt32 - 1, want: math.MinInt32},
		{name: "max int64", in: math.MaxInt64, want: math.MaxInt32},
		{name: "min int64", in: math.MinInt64, want: math.MinInt32},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			count := int(tt.in)
			if int64(count) != tt.in {
				t.Skipf("%d does not fit in an int on this platform", tt.in)
			}

			if got := api.SaturateInt32(count); got != tt.want {
				t.Errorf("SaturateInt32(%d) = %d, want %d", tt.in, got, tt.want)
			}
		})
	}
}

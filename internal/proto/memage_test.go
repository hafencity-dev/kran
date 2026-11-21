package proto

import (
	"testing"
	"time"
)

func TestMemAgeBucketsAndCurve(t *testing.T) {
	for age, b := range map[time.Duration]int{0: 0, 14 * time.Second: 0, 15 * time.Second: 1, time.Minute: 3,
		119 * time.Second: 3, 2 * time.Minute: 4, 63 * time.Minute: 8, 64 * time.Minute: 9, 10 * time.Hour: 9} {
		if got := MemAgeBucket(age); got != b {
			t.Errorf("bucket of %s = %d, want %d", age, got, b)
		}
	}
	c := []int64{8, 8, 3}
	if MemCurveAt(c, 0) != 8 || MemCurveAt(c, 20*time.Second) != 8 || MemCurveAt(c, 40*time.Second) != 3 || MemCurveAt(c, time.Hour) != 3 {
		t.Error("curve entries by age")
	}
	if MemCurveAt(nil, time.Hour) != 0 {
		t.Error("an empty curve says 0")
	}
}

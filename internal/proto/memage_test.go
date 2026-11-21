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
	for age, want := range map[time.Duration]int64{0: 8, 20 * time.Second: 8, 40 * time.Second: 3} {
		if v, ok := MemCurveAt(c, age); !ok || v != want {
			t.Errorf("curve at %s = %d %v, want %d", age, v, ok, want)
		}
	}
	// Past its last entry the curve says nothing: no carrying forward.
	if _, ok := MemCurveAt(c, time.Minute); ok {
		t.Error("a curve of three entries spoke for an age of a minute")
	}
	if _, ok := MemCurveAt(nil, 0); ok {
		t.Error("an empty curve spoke")
	}
}

package execenv

import (
	"reflect"
	"testing"
	"time"
)

// The job's memory by age (proto.Usage.MemByAge): the most per age bucket,
// one entry per bucket reached; a bucket the readings skipped (a stall)
// gets the figure of the one before it, never nothing.
func TestMemByAgeKeepsTheMostPerBucket(t *testing.T) {
	var c []int64
	for _, r := range []struct {
		age  time.Duration
		live int64
	}{
		{0, 100}, {5 * time.Second, 300}, {14 * time.Second, 200}, // bucket 0: 300
		{20 * time.Second, 50}, // bucket 1
		{3 * time.Minute, 700}, // bucket 4; 2 and 3 skipped
		{3 * time.Minute, 400}, // less: kept 700
		{90 * time.Minute, 10}, // the last bucket, open-ended
	} {
		c = addMemByAge(c, r.age, r.live)
	}
	want := []int64{300, 50, 50, 50, 700, 700, 700, 700, 700, 10}
	if !reflect.DeepEqual(c, want) {
		t.Fatalf("%v, want %v", c, want)
	}
}

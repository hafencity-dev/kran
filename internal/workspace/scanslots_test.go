package workspace

import "testing"

func TestScannerRunsTheScansAtOnceItIsGiven(t *testing.T) {
	for _, c := range []struct{ arg, want int }{{0, ScanSlots}, {-1, ScanSlots}, {5, 5}, {1, 1}} {
		s, err := NewScanner(t.TempDir(), c.arg)
		if err != nil {
			t.Fatal(err)
		}
		if got := s.(*scanner).queue.slots; got != c.want {
			t.Errorf("NewScanner(%d): %d scans at once, want %d", c.arg, got, c.want)
		}
	}
	s, err := NewScanner(t.TempDir())
	if err != nil || s.(*scanner).queue.slots != ScanSlots {
		t.Fatalf("the default: slots=%d want=%d err=%v", s.(*scanner).queue.slots, ScanSlots, err)
	}
}

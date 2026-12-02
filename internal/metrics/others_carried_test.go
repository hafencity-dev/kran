package metrics

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// incidentA is macbook-temp in the night to 2026-12-02 in the figures the
// wait reason gave: nine resting test database servers whose peaks an older
// kran recorded (docker stats', page cache in them) come to 19.2 GiB while
// they hold 2.4 GiB. In MiB: the carried peak and what each holds.
var incidentA = []struct {
	id         string
	peak, held int64
}{
	{"pg-dev", 3891, 512}, {"pg-dev-16", 3584, 460}, {"pg-gate1", 3072, 358},
	{"pg-gate1-16", 2662, 307}, {"pg-gate2", 2253, 256}, {"pg-gate2-16", 1638, 205},
	{"pg-x", 1331, 154}, {"pg-y", 717, 102}, {"pg-z", 512, 102},
}

// carriedState writes an older kran's file (no measure mark) with these peaks.
func carriedState(t *testing.T, dir string) {
	t.Helper()
	var ctrs []string
	for _, c := range incidentA {
		ctrs = append(ctrs, fmt.Sprintf(`%q:{"started":%q,"created_by":"0hjobgone","peak":%d}`, c.id, startedA, c.peak<<20))
	}
	b := []byte(`{"version":1,"containers":{` + strings.Join(ctrs, ",") + `}}`)
	if err := os.WriteFile(filepath.Join(dir, othersStateFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func incidentAFeed(t *testing.T, dir string) (*heldFeed, []dockerStat) {
	t.Helper()
	limits := map[string]int64{}
	var stats []dockerStat
	f := newHeldFeed(t, Options{StateDir: dir}, limits)
	for _, c := range incidentA {
		limits[c.id] = 4 << 30
		stats = append(stats, dockerStat{id: c.id, name: c.id, mem: c.held<<20 + 50<<20})
		f.held[c.id] = c.held << 20
	}
	return f, stats
}

// A peak an older kran recorded is carried over as before (others_booked,
// and the wakes others_lent keeps: the mem-held review's B2), but it is not
// truth for the room kept for a wake on a short host: there only what this
// build measured the container hold counts (others_lent_measured, SPEC
// §6.3). Incident A's nine servers: 19.2 GiB of carried peaks, 2.4 GiB held,
// at rest after the window: others_lent keeps the two largest carried parts
// (8.7 GiB given back), others_lent_measured keeps nothing above what they
// were read to hold (14.6 GiB given back: they count 4.65 GiB, their rest
// bookings).
func TestACarriedPeakIsReMeasuredForAWake(t *testing.T) {
	dir := t.TempDir()
	carriedState(t, dir)
	f, stats := incidentAFeed(t, dir)
	f.read(0, stats...)
	for end := f.now.Add(DefaultOthersWindow + 2*othersBucket); f.now.Before(end); {
		f.read(dockerStatsEvery, stats...)
	}
	const mib = 1 << 20
	if f.d.othersBooked != 19660*mib || f.d.othersUsed != 2456*mib {
		t.Fatalf("booked %d MiB, held %d MiB; want 19660, 2456", f.d.othersBooked/mib, f.d.othersUsed/mib)
	}
	if f.d.othersLent != 8909*mib || f.d.othersLentMeasured != 14900*mib {
		t.Fatalf("given back %d MiB, measured %d MiB; want 8909, 14900", f.d.othersLent/mib, f.d.othersLentMeasured/mib)
	}
	for _, c := range f.d.othersList {
		if !c.Carried || c.Measured <= 0 || c.Measured >= c.Counted {
			t.Fatalf("%+v", c)
		}
	}
	// A wake measured by this build is kept again: pg-dev wakes to 3.0 GiB
	// held, and after it rests anew its measured part is kept.
	f.held["pg-dev"] = 3 << 30
	f.read(dockerStatsEvery, stats...)
	f.held["pg-dev"] = 512 << 20
	for end := f.now.Add(DefaultOthersWindow + 2*othersBucket); f.now.Before(end); {
		f.read(dockerStatsEvery, stats...)
	}
	if want := int64(14900-(3072-768)) * mib; f.d.othersLentMeasured != want || f.d.othersLent != 8909*mib {
		t.Fatalf("after a measured wake: measured %d MiB, given back %d MiB; want %d, 8909", f.d.othersLentMeasured/mib, f.d.othersLent/mib, want/mib)
	}
}

// The mark and the measured peak survive a restart: the file keeps them
// beside the old fields (version 1, so an older kran still reads its
// peaks), and the restarted daemon gives back as before it.
func TestTheMeasuredPeakSurvivesARestart(t *testing.T) {
	dir := t.TempDir()
	carriedState(t, dir)
	f, stats := incidentAFeed(t, dir)
	f.read(0, stats...)
	// pg-dev wakes to 3.0 GiB held once, then rests again.
	f.held["pg-dev"] = 3 << 30
	f.read(dockerStatsEvery, stats...)
	f.held["pg-dev"] = 512 << 20
	for end := f.now.Add(DefaultOthersWindow + 2*othersBucket); f.now.Before(end); {
		f.read(dockerStatsEvery, stats...)
	}
	if want := int64(14900-(3072-768)) << 20; f.d.othersLentMeasured != want {
		t.Fatalf("before the restart: measured %d MiB, want %d", f.d.othersLentMeasured>>20, want>>20)
	}
	f.now = f.now.Add(othersStateEvery)
	f.read(dockerStatsEvery, stats...)
	b, err := os.ReadFile(filepath.Join(dir, othersStateFile))
	if err != nil || !strings.Contains(string(b), `"version":1`) || !strings.Contains(string(b), `"carried":true`) || !strings.Contains(string(b), `"held_peak":3221225472`) {
		t.Fatalf("file: %s %v", b, err)
	}
	g, _ := incidentAFeed(t, dir)
	g.now = f.now
	g.read(dockerStatsEvery, stats...)
	if g.d.othersBooked != f.d.othersBooked || g.d.othersLentMeasured != f.d.othersLentMeasured || g.d.othersLent != f.d.othersLent {
		t.Fatalf("after a restart: booked %d, lent %d, measured %d; before %d, %d, %d", g.d.othersBooked, g.d.othersLent, g.d.othersLentMeasured,
			f.d.othersBooked, f.d.othersLent, f.d.othersLentMeasured)
	}
}

// The rollout path is 289 → 79133c2 → this build: 79133c2 took over 289's
// page-cache peaks and saved them again under its own measure mark, without
// held_peak. Those peaks are carried all the same (review F2): incident A's
// servers, read for a window, give back 14900 MiB where only what was
// measured is kept, the figure TestIncidentAReplayed admits both jobs on.
func TestAPeakSavedWithoutItsHeldPeakIsCarried(t *testing.T) {
	dir := t.TempDir()
	var ctrs []string
	for _, c := range incidentA {
		ctrs = append(ctrs, fmt.Sprintf(`%q:{"started":%q,"created_by":"0hjobgone","peak":%d,"used":%d,"split":true,"since":"2026-12-01T08:00:00Z","last":"2026-12-01T08:59:55Z"}`,
			c.id, startedA, c.peak<<20, c.held<<20))
	}
	b := []byte(`{"version":1,"measure":"held","containers":{` + strings.Join(ctrs, ",") + `}}`)
	if err := os.WriteFile(filepath.Join(dir, othersStateFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
	f, stats := incidentAFeed(t, dir)
	f.read(0, stats...)
	for end := f.now.Add(DefaultOthersWindow + 2*othersBucket); f.now.Before(end); {
		f.read(dockerStatsEvery, stats...)
	}
	const mib = 1 << 20
	if f.d.othersBooked != 19660*mib || f.d.othersUsed != 2456*mib || f.d.othersLent != 8909*mib || f.d.othersLentMeasured != 14900*mib {
		t.Fatalf("booked %d, held %d, lent %d, measured %d MiB; want 19660, 2456, 8909, 14900",
			f.d.othersBooked/mib, f.d.othersUsed/mib, f.d.othersLent/mib, f.d.othersLentMeasured/mib)
	}
	for _, c := range f.d.othersList {
		if !c.Carried {
			t.Fatalf("not carried: %+v", c)
		}
	}
}

package execenv

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The engine's own health-check execs are never a use, and an exec someone
// ran still is (engine probe A6, 2026-12-02): the actions are the ones a
// real engine wrote, verbatim; before, a CMD check of one word ("true ",
// with the engine's trailing space) and a CMD-SHELL check in a container
// with its own Shell counted as a use at every interval.
func TestHealthCheckExecsAsARealEngineNamesThem(t *testing.T) {
	f, err := os.Open(filepath.Join("testdata", "health-exec-events.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	rows := 0
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		col := strings.Split(line, "\t")
		if len(col) != 4 {
			t.Fatalf("row %q", line)
		}
		var test, shell []string
		if err := json.Unmarshal([]byte(col[0]), &test); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(col[1]), &shell); err != nil {
			t.Fatal(err)
		}
		rows++
		t.Run(col[2]+" in "+col[0]+col[1], func(t *testing.T) {
			e := newLeftEnv(t)
			id := "hc00000000000001"
			e.eng.add(&fakeCtr{id: id, name: "hc", labels: map[string]string{createdByLabel: "j-hc"}, running: true, health: test, shell: shell})
			at := e.clock.Add(-time.Hour)
			dk, _ := e.m.docker()
			// Read when it happened; its command is learned beside the
			// reader (leftlearn.go), which settles the pending exec.
			e.m.noteEvent(engineEvent("container", col[2], id, at, map[string]string{createdByLabel: "j-hc"}), at)
			e.m.learnHealth(context.Background(), dk.api, id)
			used := e.m.touchedAt(id).Equal(at)
			if !e.m.pendingAfter(id, time.Time{}).IsZero() {
				t.Fatal("still pending after its command was learned")
			}
			if want := col[3] == "use"; used != want {
				t.Fatalf("%q with check %v, shell %v: counted as a use %v, want %v (rebuilt %q)", col[2], test, shell, used, want, healthExecWords(test, shell))
			}
		})
	}
	if rows < 5 {
		t.Fatalf("%d rows", rows)
	}
}

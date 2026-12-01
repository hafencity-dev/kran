package workspace

import (
	"context"
	"testing"
	"time"
)

// The check before a job is submitted gives up after 60 s in all, however
// busy git is, and then counts the path as synced; a scan of the same tree
// would go on.
func TestThePathCheckBeforeSubmittingIsBoundAtAMinute(t *testing.T) {
	root := newRepo(t)
	writeFile(t, root, ".gitignore", "bin/\n")
	writeFile(t, root, "bin/tool", "x")
	if Synced(context.Background(), root, "bin/tool", nil) {
		t.Fatal("an ignored file counts as synced")
	}
	s := newScripted(t, `read x`)
	s.busy = 1 // git works: only the bound in all ends it
	made := checkRunner
	defer func() { checkRunner = made }()
	checkRunner = func() *listRunner {
		r := made()
		r.now, r.ticks, r.activity, r.command = s.l.now, s.l.ticks, s.l.activity, s.l.command
		return r
	}
	var synced bool
	done := make(chan error, 1)
	go func() {
		synced = Synced(context.Background(), root, "bin/tool", nil)
		done <- nil
	}()
	s.result = done
	s.look(0)
	s.look(59 * time.Second)
	s.look(time.Second)
	s.end()
	if !synced {
		t.Fatal("a check that was given up counts as synced")
	}
}

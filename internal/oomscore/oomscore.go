// Package oomscore puts a native job that runs on borrowed memory first in
// the kernel's kill order (SPEC §6.3, §6.8). It is the one place kran
// writes an oom_score_adj, and only for a process it has just started.
package oomscore

// Borrower is the score of a job that runs on memory other jobs lent:
// above every other process, so the kernel ends it before any job it
// borrowed from. Lender is the score of a job that may lend memory: after
// every other kran job, still before the owner's own processes (0).
const (
	Borrower = 1000
	Lender   = 100
)

// For is the score kran sets on a native job just after its start, and
// whether it sets one: a borrower's or a lender's; any other keeps the
// score it inherits.
func For(borrower, lender bool) (int, bool) {
	switch {
	case borrower:
		return Borrower, true
	case lender:
		return Lender, true
	}
	return 0, false
}

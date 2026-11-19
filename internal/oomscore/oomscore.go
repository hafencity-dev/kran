// Package oomscore puts a native job that runs on borrowed memory first in
// the kernel's kill order (SPEC §6.3, §6.8). It is the one place kran
// writes an oom_score_adj, and only for a process it has just started.
package oomscore

// Borrower is the score of a job that runs on memory other jobs lent:
// above every other process, so the kernel ends it before any job it
// borrowed from. Kran is the score of kran's other jobs where memory is
// lent. Lender is the score of a job that may lend memory: it gave room
// away, so it is the last of kran's jobs to pay for it, still before the
// owner's own processes (0).
const (
	Borrower = 1000
	Kran     = 500
	Lender   = 100
)

// For is the score kran sets on a native job just after its start, and
// whether it sets one: a borrower's, a lender's, and, on a machine that
// lends memory (lending), every other kran job's, so that a lender comes
// after them; elsewhere such a job keeps the score it inherits.
func For(borrower, lender, lending bool) (int, bool) {
	switch {
	case borrower:
		return Borrower, true
	case lender:
		return Lender, true
	case lending:
		return Kran, true
	}
	return 0, false
}

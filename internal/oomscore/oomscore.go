// Package oomscore puts a native job that runs on borrowed memory first in
// the kernel's kill order (SPEC §6.3, §6.8). It is the one place kran
// writes an oom_score_adj, and only for a process it has just started.
package oomscore

// Borrower is the score of a job that runs on memory other jobs lent:
// above every other process, so the kernel ends it before any job it
// borrowed from.
const Borrower = 1000

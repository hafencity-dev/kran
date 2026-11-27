package scheduler

import (
	"fmt"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A small job that can only run on its origin (--local, or origin-only by
// the CLI's reading of it) may start under the origin's owner reserve
// (SPEC §6.3, "Small origin-only jobs under the reserve"). The reserve is
// headroom for the people and agents working on the machine; a job of
// theirs that kran may not send elsewhere is exactly what they would
// otherwise run in their own shell, without kran and without any reserve.
// Kept waiting, it only adds waiting: on 2026-11-27 small --local jobs
// (0.6 and 0.8 GiB) waited on gx10 with 27 to 31 GiB available under its
// 40 GiB reserve; a lokalaise agent's `kran run --local -- go test
// ./internal/<pkg>/` is the case. Such a job starts when the host keeps
// at least half its reserve available after it (and after what placed jobs
// have not used yet). The bounds (proto.SmallHereMem, SmallHereCPUs) are
// small on purpose, and so is the cap such a job runs under
// (proto.SmallHereCap): a few of them cannot take the reserve's other half
// together.

// smallHere reports whether a job of this ask on node v may start under
// the reserve: an origin-only job on its origin, small by both bounds,
// sent by a kran run that runs it in a scope of its own.
func smallHere(j *sjob, v *nodeView, ak ask) bool {
	return v.self && j.originOnly() && j.req.UnderReserveOK &&
		ak.mem > 0 && ak.mem <= proto.SmallHereMem && ak.cpu <= proto.SmallHereCPUs
}

// underReserve is the view the job is judged against under the reserve:
// v with the host's CPUs whole (the reserve's CPUs and the load beside
// kran's jobs are the same shell's CPUs the job would get without kran;
// the overcommit bound of fits still applies to kran's own bookings) and,
// with mem, half the owner's memory reserve given back to the host's
// ledger and live memory. The VM's pool, the ask limit and the holds are
// unchanged.
func (v *nodeView) underReserve(mem bool) *nodeView {
	w := *v
	st := v.e.st
	w.host.capCPU += st.Reserve.CPUs
	w.host.cpuPenalty = 0
	if mem {
		give := st.Reserve.Mem / 2
		w.host.capMem += give
		if w.host.liveMem < unlimited {
			w.host.liveMem += give
		}
		if w.host.liveAsk < unlimited {
			w.host.liveAsk += give
		}
	}
	return &w
}

// fitUnderReserve decides, for a small origin-only job that does not fit
// the ordinary way (and not only because room is held for another job:
// whether it may go ahead of that one is mayPass's question), whether it
// fits under the reserve: on its CPUs alone (mem false), or on its memory
// too (mem true; it then runs under a cap of its own outside kran.slice).
// fits and fitsNoHold are the candidate's answers.
func (v *nodeView) fitUnderReserve(rt rtView, cpu float64, need int64, ak ask) (fits, fitsNoHold, mem bool) {
	for _, m := range []bool{false, true} {
		w := v.underReserve(m)
		if w.fits(rt, cpu, need, ak, false) {
			return true, true, m
		}
		if w.fits(rt, cpu, need, ak, true) {
			return false, true, m
		}
	}
	return false, false, false
}

// underReserveNote is the status line's part for a job placed under the
// reserve: what the host keeps available after it.
func (v *nodeView) underReserveNote(j *sjob, need int64, mem bool) string {
	what := "origin-only"
	if j.req.Prefer == proto.PreferLocal {
		what = "--local"
	}
	note := "runs here under the reserve: small " + what + " job"
	switch {
	case !mem:
		note += " (on the reserve's CPUs)"
	case v.host.liveMem < unlimited:
		left := v.host.liveFree() + v.host.liveReserve - need
		note += fmt.Sprintf(" (leaves %s available, above half the %s reserve)", fmtBytes(max(0, left)), fmtBytes(v.host.liveReserve))
	}
	return note
}

package execenv

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"sync"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A Docker disk near its floor (SPEC §6.2): what the node does on its own,
// and what it says about what holds the disk.
//
// When the disk's free space comes within the margin of kran's floor (the
// floor plus runtime.container.cache_trim_margin), the node runs its trim
// pass once, from the reaper, without a job being refused first: the cache
// trim and the idle workspaces now (the passes that would have waited for
// their period), and as a step of its own Docker's build cache that nothing
// used for a day (buildCacheKeep; never an image, a volume or a container).
// That is one engine-wide prune of BuildKit's unused records, so it runs
// only on an engine kran owns: the lima or colima VM whose disk the node
// reads (vmHostDisk), or where runtime.container.build_cache_trim = "on"
// says so; on a host's own Docker, Docker Desktop, OrbStack and any engine
// kran did not set up it is off, since that cache is also other people's.
// BuildKit does not remove a record an active build holds, so a build that
// runs is not touched. The pass runs once per
// episode (the disk back above the line ends it), at most once an hour
// across episodes, and again after a day while the disk stays near the
// floor, as the next day's unused cache may have become old enough. It says
// what it freed in the runtime's status (proto.BuildCacheTrim) and the log.
// runtime.container.build_cache_trim = "off" switches the step off, "on"
// switches it on where the engine is not kran's own.
//
// While the disk is within the margin the node also reads what holds it, at
// most every diskHoldersEvery, and the scheduler names the largest three in
// the reason a job waits for disk.

const (
	// buildCacheKeep: build cache used within this stays.
	buildCacheKeep = 24 * time.Hour
	// buildPruneMax bounds the prune call.
	buildPruneMax = 10 * time.Minute
	// floorPassMin spaces the passes of separate episodes; floorPassAgain is
	// how long an episode waits for its next pass.
	floorPassMin   = time.Hour
	floorPassAgain = 24 * time.Hour
	// diskHoldersEvery spaces the reads of what holds the disk (Docker adds
	// up every volume to answer); diskHoldersMax bounds one read; a read
	// older than diskHoldersTTL is not shown.
	diskHoldersEvery = 10 * time.Minute
	diskHoldersMax   = 90 * time.Second
	diskHoldersTTL   = 2 * time.Hour
)

// diskTrimState is the node's own pass for a Docker disk near its floor.
type diskTrimState struct {
	mu        sync.Mutex
	open      bool      // an episode: the disk is within the margin of the floor
	at        time.Time // the last pass
	bc        *proto.BuildCacheTrim
	pruning   bool // a build cache pass runs
	holders   []proto.DiskHolder
	holdersAt time.Time
	reading   bool // a read of the holders runs
	ownVM     bool // the engine is a lima or colima VM kran reads (ownsEngine)
}

// floorFor is kran's floor on a Docker disk of total bytes.
func (m *manager) floorFor(total int64) int64 {
	if m.opts.DiskFloor > 0 {
		return m.opts.DiskFloor
	}
	return diskFloor(total)
}

// floorLine is the free space below which the node's own pass runs: the
// floor plus the trim margin (runtime.container.cache_trim_margin, default
// max(5 GiB, 5% of the disk)).
func (m *manager) floorLine(total int64) int64 {
	return m.floorFor(total) + m.trimMargin(total)
}

// buildPrune is Docker's answer to a build cache prune.
type buildPrune struct {
	CachesDeleted  []string `json:"CachesDeleted"`
	SpaceReclaimed int64    `json:"SpaceReclaimed"`
}

// post sends an empty POST to path and decodes the answer into v. It has no
// time limit of its own (a prune of many gigabytes takes longer than a
// query): ctx bounds it.
func (d *dockerAPI) post(ctx context.Context, path string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://docker"+path, nil)
	if err != nil {
		return err
	}
	hc := &http.Client{Transport: d.hc.Transport}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("docker api %s: %w", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var e struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(b, &e) == nil && e.Message != "" {
			return &dockerError{status: resp.StatusCode, msg: e.Message}
		}
		return &dockerError{status: resp.StatusCode, msg: string(b)}
	}
	if v == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

// pruneBuildCache removes Docker's build cache records that nothing used for
// unused: `docker builder prune --all --filter until=<unused>` as an API call
// (which answers in bytes). Only BuildKit's records: no image, no volume, no
// container. A record an active build holds stays (BuildKit does not remove
// one in use).
//
// until counts last use, not creation: read on one engine version (a Mac
// node's VM, 2026-12-02, a hand-run `docker builder prune -f --filter
// until=24h`): it removed records whose last use showed "44 hours ago" and
// "3 days ago" and left today's. Other versions are not read.
//
// all is kept on purpose: without it BuildKit prunes only the records no
// image build retains, and the layer cache of the images jobs build with
// docker, the bulk of what such a node holds, stays for good. With it, the
// unused records go, which costs a later build its cache and nothing else.
func (d *dockerAPI) pruneBuildCache(ctx context.Context, unused time.Duration) (buildPrune, error) {
	filters, _ := json.Marshal(map[string][]string{"until": {fmt.Sprintf("%dh", int(unused.Hours()))}})
	q := url.Values{"all": {"1"}, "filters": {string(filters)}}
	var out buildPrune
	err := d.post(ctx, "/build/prune?"+q.Encode(), &out)
	return out, err
}

// systemDF is the part of /system/df the holders are read from.
type systemDF struct {
	LayersSize int64 `json:"LayersSize"`
	Images     []struct {
		Size int64 `json:"Size"`
	} `json:"Images"`
	Volumes []struct {
		Name      string                `json:"Name"`
		UsageData *struct{ Size int64 } `json:"UsageData"`
	} `json:"Volumes"`
	BuildCache []struct {
		Size int64 `json:"Size"`
	} `json:"BuildCache"`
}

// diskHolders names the largest holders of the Docker disk from what Docker
// reports: each volume by its name (kran's own, kran-cache and kran-slots
// among them, and whatever jobs created), the images together, the build
// cache together. At most proto.DiskHoldersMax, largest first; names and
// sizes only.
func diskHolders(df systemDF) []proto.DiskHolder {
	var hs []proto.DiskHolder
	for _, v := range df.Volumes {
		if v.UsageData != nil && v.UsageData.Size > 0 {
			hs = append(hs, proto.DiskHolder{Name: v.Name, Bytes: v.UsageData.Size})
		}
	}
	imgs := df.LayersSize
	if imgs <= 0 {
		for _, im := range df.Images {
			imgs += im.Size
		}
	}
	if imgs > 0 {
		hs = append(hs, proto.DiskHolder{Name: "Docker images", Bytes: imgs, Items: len(df.Images)})
	}
	var bc int64
	for _, b := range df.BuildCache {
		bc += b.Size
	}
	if bc > 0 {
		hs = append(hs, proto.DiskHolder{Name: "Docker build cache", Bytes: bc, Items: len(df.BuildCache)})
	}
	sort.SliceStable(hs, func(i, j int) bool {
		if hs[i].Bytes != hs[j].Bytes {
			return hs[i].Bytes > hs[j].Bytes
		}
		return hs[i].Name < hs[j].Name
	})
	if len(hs) > proto.DiskHoldersMax {
		hs = hs[:proto.DiskHoldersMax]
	}
	return hs
}

// trimOnFloor is the reaper's step for a Docker disk near its floor. It
// reads the disk as the cache trim and the slot check last measured it.
func (m *manager) trimOnFloor(ctx context.Context) {
	dk, _ := m.docker()
	if dk == nil || dk.api == nil {
		return
	}
	m.ct.mu.Lock()
	free, total, at := m.ct.diskFree, m.ct.diskTotal, m.ct.diskAt
	m.ct.mu.Unlock()
	now := m.now()
	if total <= 0 || now.Sub(at) > 2*cacheTrimEvery {
		return // unknown or stale: as for the floor itself, no judgement on it
	}
	m.dt.mu.Lock()
	if free >= m.floorLine(total) {
		m.dt.open, m.dt.holders = false, nil // the episode is over
		m.dt.mu.Unlock()
		return
	}
	gap := floorPassMin
	if m.dt.open {
		gap = floorPassAgain
	}
	m.dt.open = true
	pass := m.dt.at.IsZero() || now.Sub(m.dt.at) >= gap
	if pass {
		m.dt.at = now
	}
	m.dt.mu.Unlock()
	if pass {
		also := ""
		if m.buildCacheOffWhy() == "" {
			also = ", and Docker's build cache that nothing used for a day"
		}
		m.logf("disk: the Docker disk on %s has %s free, within %s of kran's floor of %s: its trim pass runs now (caches and idle workspaces without waiting for their period%s)",
			m.opts.NodeName, fmtGiB(free), fmtGiB(m.trimMargin(total)), fmtGiB(m.floorFor(total)), also)
		// The next reaper pass trims the caches and checks the idle
		// workspaces at once instead of at their next period.
		m.ct.mu.Lock()
		m.ct.last, m.ct.slotCheck = time.Time{}, time.Time{}
		m.ct.mu.Unlock()
		m.startBuildCacheTrim(ctx, dk, free)
	}
	m.startHoldersRead(ctx, dk, false)
}

// ownsEngine reports whether the engine is kran's own: the node reads the
// disk of the lima or colima VM that serves it (vmHostDisk: an instance
// found by the engine's socket, never by a name), once in this daemon's life
// (the socket does not change under it).
func (m *manager) ownsEngine() bool {
	m.dt.mu.Lock()
	own := m.dt.ownVM
	m.dt.mu.Unlock()
	if own {
		return true
	}
	if m.vmHostDisk() == nil {
		return false
	}
	m.dt.mu.Lock()
	m.dt.ownVM = true
	m.dt.mu.Unlock()
	return true
}

// buildCacheOffWhy says why the build cache step does not run here ("" when
// it does): switched off, or an engine that is not kran's own with no
// "on" (SPEC §6.2).
func (m *manager) buildCacheOffWhy() string {
	switch {
	case m.opts.BuildCacheOff:
		return `runtime.container.build_cache_trim is "off"`
	case m.opts.BuildCacheOn || m.ownsEngine():
		return ""
	}
	return `this Docker engine is not kran's own (a host's Docker, Docker Desktop, OrbStack), so its build cache is also other people's; runtime.container.build_cache_trim = "on" switches the step on`
}

// startBuildCacheTrim runs the build cache step in the background (a prune
// of many gigabytes outlasts a reaper pass).
func (m *manager) startBuildCacheTrim(ctx context.Context, dk *dockerEnv, freeBefore int64) {
	if why := m.buildCacheOffWhy(); why != "" {
		m.dt.mu.Lock()
		first := m.dt.bc == nil || !m.dt.bc.Off
		m.dt.bc = &proto.BuildCacheTrim{At: m.now().UTC(), Off: true, Shared: m.opts.BuildCacheOff == false}
		m.dt.mu.Unlock()
		if first {
			m.logf("disk: Docker's build cache on %s is not trimmed: %s", m.opts.NodeName, why)
		}
		return
	}
	m.dt.mu.Lock()
	if m.dt.pruning {
		m.dt.mu.Unlock()
		return
	}
	m.dt.pruning = true
	m.dt.mu.Unlock()
	go func() {
		defer func() {
			m.dt.mu.Lock()
			m.dt.pruning = false
			m.dt.mu.Unlock()
		}()
		m.trimBuildCache(ctx, dk, freeBefore)
		// What holds the disk, as it stands after.
		m.startHoldersRead(ctx, dk, true)
	}()
}

// trimBuildCache removes the build cache nothing used for buildCacheKeep and
// records what that did.
func (m *manager) trimBuildCache(ctx context.Context, dk *dockerEnv, freeBefore int64) {
	pctx, cancel := context.WithTimeout(ctx, buildPruneMax)
	defer cancel()
	res, err := dk.api.pruneBuildCache(pctx, buildCacheKeep)
	st := &proto.BuildCacheTrim{At: m.now().UTC(), Entries: len(res.CachesDeleted), Freed: res.SpaceReclaimed, FreeBefore: freeBefore}
	if err != nil {
		st.Error = err.Error()
		if len(st.Error) > 200 {
			st.Error = st.Error[:200]
		}
	}
	if m.useVolume() {
		if free, total, derr := m.volumeDiskSpace(pctx, dk); derr == nil {
			m.setDockerDisk(free, total)
			st.FreeAfter = free
		}
	}
	m.dt.mu.Lock()
	m.dt.bc = st
	m.dt.mu.Unlock()
	if err != nil {
		m.logf("disk: Docker's build cache on %s could not be trimmed: %v", m.opts.NodeName, err)
		return
	}
	m.logf("disk: Docker's build cache on %s: removed %d %s that nothing used for a day, %s freed", m.opts.NodeName, st.Entries, plural(st.Entries, "entry", "entries"), fmtGiB(st.Freed))
}

// startHoldersRead reads what holds the Docker disk in the background, at
// most every diskHoldersEvery unless force.
func (m *manager) startHoldersRead(ctx context.Context, dk *dockerEnv, force bool) {
	now := m.now()
	m.dt.mu.Lock()
	if m.dt.reading || (!force && !m.dt.holdersAt.IsZero() && now.Sub(m.dt.holdersAt) < diskHoldersEvery) {
		m.dt.mu.Unlock()
		return
	}
	m.dt.reading = true
	m.dt.mu.Unlock()
	go func() {
		rctx, cancel := context.WithTimeout(ctx, diskHoldersMax)
		defer cancel()
		var df systemDF
		err := dk.api.get(rctx, "/system/df", &df)
		m.dt.mu.Lock()
		defer m.dt.mu.Unlock()
		m.dt.reading = false
		m.dt.holdersAt = m.now() // also a failed read waits its turn
		if err == nil && m.dt.open {
			m.dt.holders = diskHolders(df)
		}
	}()
}

// buildCacheTrimStatus is the last build cache pass for the runtime's
// status (nil: no pass ran since the daemon started).
func (m *manager) buildCacheTrimStatus() *proto.BuildCacheTrim {
	m.dt.mu.Lock()
	defer m.dt.mu.Unlock()
	if m.dt.bc == nil {
		return nil
	}
	c := *m.dt.bc
	return &c
}

// diskHoldersStatus is what holds the Docker disk, as last read, while it
// is within the margin of the floor and the read is fresh.
func (m *manager) diskHoldersStatus() []proto.DiskHolder {
	m.dt.mu.Lock()
	defer m.dt.mu.Unlock()
	if !m.dt.open || len(m.dt.holders) == 0 || m.now().Sub(m.dt.holdersAt) > diskHoldersTTL {
		return nil
	}
	return append([]proto.DiskHolder(nil), m.dt.holders...)
}

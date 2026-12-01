package dockercli

// HeldMemory is what of a container's memory the kernel cannot take back,
// from the Engine API's memory_stats (usage and the memory.stat figures):
// usage less all of the page cache on the file LRUs, i.e. anonymous
// memory, shmem/tmpfs and kernel memory (SPEC §6.3). cgroup v2 names the
// LRUs active_file and inactive_file, v1 total_active_file and
// total_inactive_file. false: the engine reports neither, so nothing can
// be told apart.
func HeldMemory(usage int64, stats map[string]int64) (int64, bool) {
	act, okA := stats["active_file"]
	inact, okI := stats["inactive_file"]
	if !okA && !okI {
		act, okA = stats["total_active_file"]
		inact, okI = stats["total_inactive_file"]
	}
	if !okA && !okI {
		return 0, false
	}
	return max(0, usage-act-inact), true
}

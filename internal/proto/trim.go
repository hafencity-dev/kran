package proto

// TrimRequest is the body of POST /api/v1/trim and of the
// peer request PeerNodeTrim (SPEC §6.2): run the machine's trim pass now.
type TrimRequest struct {
	// Node is the machine to trim (a name from kran status); "" is the one
	// the request is made on. Only the local API reads it.
	Node string `json:"node,omitempty"`
	// DryRun: say what would go, remove nothing.
	DryRun bool `json:"dry_run,omitempty"`
}

// TrimResult is what a trim pass removed (or, for a dry run, would remove),
// in its order: idle workspaces, then the output spools and the dirs of
// finished jobs over the job spool budget, then blobs over their cap. kran
// never removes a volume, an image or a running job's dir.
type TrimResult struct {
	Node   string `json:"node"`
	DryRun bool   `json:"dry_run,omitempty"`
	// Slots idle workspaces (their bytes only where the disk was read
	// before and after; a dry run does not size them).
	Slots      int   `json:"slots,omitempty"`
	SlotsFreed int64 `json:"slots_freed,omitempty"`
	// JobOuts finished jobs lost their output spool (their spec and status
	// stay); JobDirs finished jobs lost their whole dir.
	JobOuts       int   `json:"job_outs,omitempty"`
	JobOutsFreed  int64 `json:"job_outs_freed,omitempty"`
	JobDirs       int   `json:"job_dirs,omitempty"`
	JobDirsFreed  int64 `json:"job_dirs_freed,omitempty"`
	Blobs         int   `json:"blobs,omitempty"`
	BlobsFreed    int64 `json:"blobs_freed,omitempty"`
	JobSpoolBound int64 `json:"job_spool_budget,omitempty"` // bytes; 0: no bound
	BlobCap       int64 `json:"blob_cap,omitempty"`
	// SpoolBefore and SpoolAfter: the bytes of finished job dirs.
	SpoolBefore int64 `json:"spool_before,omitempty"`
	SpoolAfter  int64 `json:"spool_after,omitempty"`
	// Notes: what could not be done and why (a runtime that is not up).
	Notes []string `json:"notes,omitempty"`
}

// Freed is the bytes the pass freed (a dry run: the bytes it would free,
// workspaces not counted).
func (r TrimResult) Freed() int64 {
	return r.SlotsFreed + r.JobOutsFreed + r.JobDirsFreed + r.BlobsFreed
}

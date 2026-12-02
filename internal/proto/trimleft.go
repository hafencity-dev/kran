package proto

// TrimLeftRequest is the body of POST /api/v1/trim/left-containers and of
// the peer request PeerNodeTrimLeft (SPEC §6.8, "containers jobs leave
// behind"): remove the containers jobs created through kran's proxy that
// they left behind. Nothing else: no workspace, job dir, volume or image.
type TrimLeftRequest struct {
	// Node is the machine (a name from kran status); "" is the one the
	// request is made on. Only the local API reads it.
	Node string `json:"node,omitempty"`
	// OlderThanS: only containers whose creator ended longer ago than this
	// many seconds; 0 is LeftAfter.
	OlderThanS int64 `json:"older_than_s,omitempty"`
	// DryRun: say what would go, remove nothing.
	DryRun bool `json:"dry_run,omitempty"`
}

// TrimLeftResult says, for every container a job created whose creator
// ended longer ago than the bound, whether it was removed (a dry run: would
// be) and, where not, why.
type TrimLeftResult struct {
	Node       string        `json:"node"`
	DryRun     bool          `json:"dry_run,omitempty"`
	OlderThanS int64         `json:"older_than_s"`
	Containers []TrimLeftCtr `json:"containers,omitempty"`
	// Notes: what could not be done or known, and why.
	Notes []string `json:"notes,omitempty"`
	// Incomplete: the node could not read what the running jobs'
	// containers use, so it removed nothing (Notes says why).
	Incomplete bool `json:"incomplete,omitempty"`
}

// TrimLeftCtr is one container of a TrimLeftResult.
type TrimLeftCtr struct {
	LeftContainer
	Removed bool `json:"removed,omitempty"`
	// Refused: the engine could not stop or remove it; Why says what it
	// said and Manual the way by hand.
	Refused bool   `json:"refused,omitempty"`
	Why     string `json:"why,omitempty"`
	Manual  string `json:"manual,omitempty"`
}

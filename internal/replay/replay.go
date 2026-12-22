// Package replay reads a recorded job history (a node's kran.db) for the
// replay tests: they put the jobs a mesh really ran, in the order it ran
// them, through the real estimator and scheduler, so that a change to
// either is judged by what it does to a real week and not by a guess
// (SPEC §12). Nothing but tests uses it.
package replay

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"

	_ "modernc.org/sqlite" // the driver

	"github.com/hafencity-dev/kran/internal/proto"
)

// Env names the database the replay tests read; unset, they are skipped.
const Env = "KRAN_REPLAY_DB"

// Load returns the finished jobs of the database at path, in the order they
// were queued. It opens the file read-only: a running daemon's database is
// fine.
func Load(ctx context.Context, path string) ([]proto.Job, error) {
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Opaque: path, RawQuery: "mode=ro&_pragma=busy_timeout(10000)"}).String())
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT data FROM jobs WHERE active = 0`)
	if err != nil {
		return nil, fmt.Errorf("read jobs of %s: %w", path, err)
	}
	defer rows.Close()
	var out []proto.Job
	var raw sql.RawBytes
	for rows.Next() {
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var j proto.Job
		if err := json.Unmarshal(raw, &j); err != nil {
			return nil, fmt.Errorf("job %d of %s: %w", len(out)+1, path, err)
		}
		out = append(out, j)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].QueuedAt.Before(out[b].QueuedAt) })
	return out, nil
}

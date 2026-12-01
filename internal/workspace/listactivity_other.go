//go:build !linux

package workspace

// procActivity: this system gives no cheap reading of another process's
// work; a listing's progress is its output alone (listIdle).
func procActivity(int) (uint64, bool) { return 0, false }

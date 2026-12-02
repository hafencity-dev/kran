package config

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
)

// keysOfOldestWayBack is every config.toml key kran 0.1.12-270 (7ceb99c)
// knows, as configKeys read them from its Config: the oldest version a
// rollout sheet names as a node's way back (macbook-main, 2026-12-02).
// Frozen: an older daemon refuses a key that is not here
// (DisallowUnknownFields), so a key added later must never be written by
// kran itself unless its owner set it. When a sheet names an older way back,
// this list goes back to that version's keys.
var keysOfOldestWayBack = []string{
	"name",
	"accept.enabled", "accept.reserve_cpus", "accept.reserve_mem", "accept.lend",
	"accept.cpu_asks", "accept.mem_asks", "accept.real_use_booking",
	"accept.disk_reserve", "accept.io_pressure_max", "accept.io_pressure_window",
	"accept.max_jobs", "accept.slots_per_repo", "accept.measured_booking",
	"accept.nice", "accept.start_drained", "accept.pinned_only", "accept.refuse",
	"accept.take", "accept.env_allow", "accept.pause_from",
	"accept.hold.cpus", "accept.hold.mem", "accept.hold.for",
	"accept.hold.lend_to_restartable", "accept.hold.lend_max_run",
	"accept.hold.lend_after_quiet",
	"submit.prefer", "submit.rerun_evicted",
	"ui.listen",
	"runtime.job_spool_budget", "runtime.blob_cap",
	"runtime.native.enabled",
	"runtime.container.enabled", "runtime.container.cache_budget",
	"runtime.container.fresh_home_for", "runtime.container.fsync",
	"runtime.container.vm_return", "runtime.container.host_trim_off_until",
}

// configKeys lists the dotted TOML keys of t's fields, tables flattened.
func configKeys(t reflect.Type, prefix string, out *[]string) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("toml"), ",")
		if name == "" || name == "-" {
			continue
		}
		ft := f.Type
		for ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if ft.Kind() == reflect.Struct && ft.String() != "time.Time" {
			configKeys(ft, prefix+name+".", out)
			continue
		}
		*out = append(*out, prefix+name)
	}
}

// flatKeys lists the dotted keys of a decoded TOML document.
func flatKeys(m map[string]any, prefix string, out *[]string) {
	for k, v := range m {
		if sub, ok := v.(map[string]any); ok {
			flatKeys(sub, prefix+k+".", out)
			continue
		}
		*out = append(*out, prefix+k)
	}
}

// A config kran writes back (Update, Save of what Load read) holds no key
// added since the oldest way-back version (keysOfOldestWayBack, 270) that
// its owner did not set: an older kran refuses an unknown key (an older
// daemon does not start), so a key kran wrote by itself would pin the
// machine to this version. The keys added since are derived from Config
// against the frozen list, so the next new key is caught too.
func TestAKranWriteAddsNoKeyAnOlderKranRefuses(t *testing.T) {
	var now []string
	configKeys(reflect.TypeOf(Config{}), "", &now)
	for _, k := range keysOfOldestWayBack {
		if !slices.Contains(now, k) {
			t.Errorf("the way-back version's key %s is gone from Config: a config an older kran wrote no longer loads", k)
		}
	}
	var added []string
	for _, k := range now {
		if !slices.Contains(keysOfOldestWayBack, k) {
			added = append(added, k)
		}
	}
	if len(added) == 0 {
		t.Fatal("no key added since the way-back version found: the walk over Config reads nothing")
	}
	for _, was := range []string{
		"",
		"name = \"box\"\n[accept]\nreserve_cpus = 2\ncpu_asks = 3.0\n[runtime.container]\nfsync = \"off\"\n",
	} {
		for _, how := range []string{"Update", "Save"} {
			p := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(p, []byte(was), 0o600); err != nil {
				t.Fatal(err)
			}
			var err error
			if how == "Update" {
				err = Update(p, func(*Config) error { return nil })
			} else {
				var c *Config
				if c, err = Load(p); err == nil {
					err = Save(p, c)
				}
			}
			if err != nil {
				t.Fatalf("%s of %q: %v", how, was, err)
			}
			b, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			doc := map[string]any{}
			if err := toml.Unmarshal(b, &doc); err != nil {
				t.Fatalf("%s wrote no TOML: %v\n%s", how, err, b)
			}
			var written []string
			flatKeys(doc, "", &written)
			sort.Strings(written)
			for _, k := range added {
				if slices.Contains(written, k) {
					t.Errorf("%s of a config that does not set %s writes it (an older kran refuses it):\n%s", how, k, b)
				}
			}
		}
	}
}

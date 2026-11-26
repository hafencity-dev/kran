package daemon

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

// accept.real_use_booking (SPEC §6.3, the owner's decision of 2026-11-26:
// on by default, on every node): memory is booked by real use and lent
// whatever accept.lend says of memory; accept.lend still decides the CPUs.
// false gives memory back to accept.lend's word, as before.
func TestRealUseBookingFromTheConfigFile(t *testing.T) {
	for _, tc := range []struct {
		body string
		want []string
	}{
		{"", []string{proto.LendCPUs, proto.LendMem}},
		{"real_use_booking = true\n", []string{proto.LendCPUs, proto.LendMem}},
		{"lend = [\"cpus\"]\n", []string{proto.LendCPUs, proto.LendMem}},
		{"lend = []\n", []string{proto.LendMem}},
		{"lend = [\"cpus\", \"mem\"]\n", []string{proto.LendCPUs, proto.LendMem}},
		{"real_use_booking = false\n", []string{proto.LendCPUs}},
		{"real_use_booking = false\nlend = [\"cpus\", \"mem\"]\n", []string{proto.LendCPUs, proto.LendMem}},
		{"real_use_booking = false\nlend = []\n", []string{}},
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("name = \"box\"\n[accept]\n"+tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := loadNodeConfig(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := c.Accept.lends(); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%q: lends %q, want %q", tc.body, got, tc.want)
		}
	}
	if got := defaultNodeConfig().Accept.lends(); !reflect.DeepEqual(got, []string{proto.LendCPUs, proto.LendMem}) {
		t.Errorf("the defaults (a broken config file) lend %q, want CPUs and memory", got)
	}
}

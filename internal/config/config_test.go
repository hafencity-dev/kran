package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLoadMissingGivesDefaults(t *testing.T) {
	c, err := Load(filepath.Join(t.TempDir(), "nope.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if !c.Accept.Enabled || c.Accept.ReserveCPUs != 2 || c.ReserveMemBytes() != 8<<30 || c.UI.Listen != "127.0.0.1:7270" {
		t.Fatalf("unexpected defaults: %+v", c)
	}
}

func TestLoadPartialKeepsDefaults(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(p, []byte("name = \"gx10\"\n[accept]\nreserve_cpus = 4\nenabled = true\n"), 0o600)
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Name != "gx10" || c.Accept.ReserveCPUs != 4 || c.Accept.Nice != 10 || c.Accept.ReserveMem != "8GiB" {
		t.Fatalf("%+v", c)
	}
}

func TestLoadErrorsAreHelpful(t *testing.T) {
	cases := map[string]string{
		"name = \"Bad Name\"\n":                                  "try \"bad-name\"",
		"[submit]\nprefer = \"sometimes\"":                       "auto, local or remote",
		"[accept]\nreserve_mem = \"lots\"":                       "invalid size",
		"nme = \"x\"\n":                                          "unknown field",
		"name = = 1":                                             "config.toml:1",
		"[accept]\nrefuse = [\"has space\"]":                     "accept.refuse: \"has space\" is not a term",
		"[accept]\ntake = [\"owner:\"]":                          "accept.take: \"owner:\" is not a term",
		"[accept]\npause_from = [\"Not A Name\"]":                "accept.pause_from: \"Not A Name\" is not a machine name",
		"[accept.hold]\ncpus = 4\n":                              "accept.hold.for is empty",
		"[accept]\ncpu_cap = \"none\"":                           "accept.cpu_cap = \"none\": use \"share\"",
		"[accept.hold]\nfor = [\"class=ci\"]\n":                  "accept.hold holds nothing",
		"[accept.hold]\ncpus = 4\nmem = \"lots\"\nfor = [\"x\"]": "accept.hold.mem",
		"[accept.hold]\ncpus = 4\nfor = [\"x\"]\nlend_to_restartable = true\nclass_at_once = 3":  "accept.hold.class_at_once = 3: use 1",
		"[accept.hold]\ncpus = 4\nfor = [\"x\"]\nlend_to_restartable = true\nclass_at_once = -1": "accept.hold.class_at_once = -1: use 1",
		"[accept.hold]\ncpus = 4\nfor = [\"x\"]\nlend_to_restartable = true\nclass_at_once = 0":  "accept.hold.class_at_once = 0: use 1",
		"[accept.hold]\ncpus = 4\nfor = [\"x\"]\nclass_at_once = 1":                              "accept.hold.class_at_once = 1 does nothing while the hold lends nothing",
	}
	for body, want := range cases {
		p := filepath.Join(t.TempDir(), "config.toml")
		os.WriteFile(p, []byte(body), 0o600)
		_, err := Load(p)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want mention of %q", body, err, want)
		}
	}
}

func TestSaveRoundTripAndMode(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "config.toml")
	c := Defaults()
	c.Name = "devmac"
	c.Accept.ReserveMem = "4GiB"
	if err := Save(p, &c); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(p)
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
	got, err := Load(p)
	if err != nil || got.Name != "devmac" || got.Accept.ReserveMem != "4GiB" {
		t.Fatalf("%+v %v", got, err)
	}
	c.Name = "BAD NAME"
	if err := Save(p, &c); err == nil {
		t.Fatal("expected validation error")
	}
	after, _ := Load(p)
	if after.Name != "devmac" {
		t.Fatal("invalid save must not touch the file")
	}
}

func TestAtomicWriteLeavesNoTemp(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "f")
	for i := 0; i < 20; i++ {
		if err := WriteFileAtomic(p, []byte(fmt.Sprint(i)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Fatalf("leftover files: %v", ents)
	}
}

func TestUpdatePeersConcurrent(t *testing.T) {
	p := filepath.Join(t.TempDir(), "peers.toml")
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := UpdatePeers(p, func(ps *Peers) error {
				ps.Upsert(Peer{Name: fmt.Sprintf("n%d", i), ID: fmt.Sprintf("id%d", i), Addresses: []string{"h:22"}, Direction: "both", LinkedAt: time.Now()})
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	ps, err := LoadPeers(p)
	if err != nil || len(ps.Peer) != 16 {
		t.Fatalf("lost updates: %d %v", len(ps.Peer), err)
	}
}

func TestPeersUpsertRemoveValidate(t *testing.T) {
	var ps Peers
	ps.Upsert(Peer{Name: "a", ID: "1", Addresses: []string{"a:22"}, Direction: "both"})
	ps.Upsert(Peer{Name: "a2", ID: "1", Addresses: []string{"b:22"}, Direction: "both"}) // same ID replaces
	if len(ps.Peer) != 1 || ps.Peer[0].Name != "a2" {
		t.Fatalf("%+v", ps)
	}
	if !ps.Remove("a2") || ps.Remove("a2") {
		t.Fatal("remove semantics")
	}
	// User and addresses end up as ssh destinations: never an option.
	for _, p := range []Peer{
		{Name: "a", Addresses: []string{"a:22"}, Direction: "both", User: "-oProxyCommand=sh -c x"},
		{Name: "a", Addresses: []string{"a:22"}, Direction: "both", User: "me\nx"},
		{Name: "a", Addresses: []string{"-oProxyCommand=x:22"}, Direction: "both"},
	} {
		if p.Validate() == nil {
			t.Errorf("accepted %+v", p)
		}
	}
	if err := (&Peer{Name: "a", Addresses: []string{"a:22"}, Direction: "both", User: "first.last"}).Validate(); err != nil {
		t.Fatal(err)
	}
	bad := Peer{Name: "X", Direction: "sideways"}
	err := bad.Validate()
	if err == nil || !strings.Contains(err.Error(), "no addresses") || !strings.Contains(err.Error(), "direction") {
		t.Fatalf("%v", err)
	}
}

func TestNodeID(t *testing.T) {
	t.Setenv("KRAN_CONFIG_DIR", t.TempDir())
	if NodeID() != "" {
		t.Fatal("no id before setup")
	}
	id, created, err := EnsureNodeID()
	if err != nil || !created || len(id) != 32 {
		t.Fatal(id, created, err)
	}
	id2, created2, _ := EnsureNodeID()
	if id2 != id || created2 {
		t.Fatal("id must be stable")
	}
}

func TestSize(t *testing.T) {
	for in, want := range map[string]int64{"8GiB": 8 << 30, "512M": 512 << 20, "6g": 6 << 30, "1.5GiB": 3 << 29, "1024": 1024} {
		got, err := ParseSize(in)
		if err != nil || got != want {
			t.Errorf("%s: %d %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "x", "5 parsecs", "-1G"} {
		if _, err := ParseSize(bad); err == nil {
			t.Errorf("%q should fail", bad)
		}
	}
	if FormatSize(8<<30) != "8GiB" || FormatSize(3<<29) != "1.5GiB" || FormatSize(100) != "100B" {
		t.Error(FormatSize(8<<30), FormatSize(3<<29))
	}
}

func TestEnsureKey(t *testing.T) {
	t.Setenv("KRAN_CONFIG_DIR", t.TempDir())
	pub, created, err := EnsureKey("gx10")
	if err != nil || !created || !strings.HasPrefix(pub, "ssh-ed25519 ") || !strings.HasSuffix(pub, " kran@gx10") {
		t.Fatal(pub, created, err)
	}
	pub2, created2, err := EnsureKey("gx10")
	if err != nil || created2 || pub2 != pub {
		t.Fatal("second call must be a no-op", created2, err)
	}
	if st, _ := os.Stat(filepath.Join(os.Getenv("KRAN_CONFIG_DIR"), "id_ed25519")); st.Mode().Perm() != 0o600 {
		t.Fatalf("private key mode %v", st.Mode())
	}
	s, err := Signer()
	if err != nil || s.PublicKey() == nil {
		t.Fatal(err)
	}
}

func TestSetNameKeepsOtherKeys(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(p, []byte("[accept]\nreserve_cpus = 4\n"), 0o600)
	if err := SetName(p, "gx10"); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil || c.Name != "gx10" || c.Accept.ReserveCPUs != 4 {
		t.Fatalf("%+v %v", c, err)
	}
	if err := SetName(p, "Bad Name"); err == nil {
		t.Fatal("must reject")
	}
	p2 := filepath.Join(t.TempDir(), "new", "config.toml")
	if err := SetName(p2, "devmac"); err != nil {
		t.Fatal(err)
	}
}

// TestAcceptRuleKeysLoad: accept.pinned_only, refuse and take (SPEC §6.11).
func TestAcceptRuleKeysLoad(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(p, []byte("[accept]\npinned_only = true\nrefuse = [\"class=ci\", \"owner:ci\"]\ntake = [\"small\"]\nstart_drained = true\n"), 0o600)
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	a := c.Accept
	if !a.PinnedOnly || !a.StartDrained || len(a.Refuse) != 2 || a.Refuse[0] != "class=ci" || len(a.Take) != 1 {
		t.Fatalf("%+v", a)
	}
}

// TestHeldRoomKeysLoad: [accept.hold] (SPEC §6.12).
func TestHeldRoomKeysLoad(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(p, []byte("[accept.hold]\ncpus = 12\nmem = \"10GiB\"\nfor = [\"class=ci\", \"owner:ci\"]\n"), 0o600)
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	h := c.Accept.Hold
	if !h.Set() || h.CPUs != 12 || h.MemBytes() != 10<<30 || len(h.For) != 2 {
		t.Fatalf("%+v", h)
	}
}

// TestHoldClassAtOnceLoads: accept.hold.class_at_once = 1 travels in the
// hold's lending rule; unset or 2, the rule keeps room for one more side of
// the class (SPEC §6.12).
func TestHoldClassAtOnceLoads(t *testing.T) {
	for body, keeps := range map[string]bool{"": true, "class_at_once = 2\n": true, "class_at_once = 1\n": false} {
		p := filepath.Join(t.TempDir(), "config.toml")
		os.WriteFile(p, []byte("[accept.hold]\ncpus = 12\nfor = [\"class=ci\"]\nlend_to_restartable = true\n"+body), 0o600)
		c, err := Load(p)
		if err != nil {
			t.Fatal(err)
		}
		if l := c.Accept.Hold.Lend(); l == nil || l.KeepsSide() != keeps {
			t.Fatalf("%q: %+v, want keeps a side %v", body, l, keeps)
		}
	}
	// 2 is the default: harmless without lending, so it loads there too.
	p := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(p, []byte("[accept.hold]\ncpus = 12\nfor = [\"class=ci\"]\nclass_at_once = 2\n"), 0o600)
	if _, err := Load(p); err != nil {
		t.Fatalf("class_at_once = 2 without lending: %v", err)
	}
}

// accept.lend takes "cpus" and "mem" and nothing else; the ask bounds are
// 1 or more, 0 for the defaults.
func TestAcceptLend(t *testing.T) {
	for _, tc := range []struct {
		lend []string
		ok   bool
	}{{nil, true}, {[]string{}, true}, {[]string{"cpus"}, true}, {[]string{"cpus", "mem"}, true}, {[]string{"disk"}, false}} {
		c := Defaults()
		if tc.lend != nil {
			l := tc.lend
			c.Accept.Lend = &l
		}
		if err := c.Validate(); (err == nil) != tc.ok {
			t.Errorf("lend = %q: %v", tc.lend, err)
		}
	}
	for _, tc := range []struct {
		cpu, mem float64
		ok       bool
	}{{0, 0, true}, {1, 1, true}, {2, 1.5, true}, {0.5, 0, false}, {0, 0.9, false}} {
		c := Defaults()
		c.Accept.CPUAsks, c.Accept.MemAsks = tc.cpu, tc.mem
		if err := c.Validate(); (err == nil) != tc.ok {
			t.Errorf("cpu_asks %g, mem_asks %g: %v", tc.cpu, tc.mem, err)
		}
	}
	// Read from a file: [] is nothing, absent is the default.
	dir := t.TempDir()
	for body, want := range map[string]string{"": "<nil>", "lend = []\n": "[]", "lend = [\"cpus\", \"mem\"]\n": "[cpus mem]"} {
		p := filepath.Join(dir, "config.toml")
		if err := os.WriteFile(p, []byte("[accept]\n"+body), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := Load(p)
		if err != nil {
			t.Fatal(err)
		}
		got := "<nil>"
		if c.Accept.Lend != nil {
			got = fmt.Sprint(*c.Accept.Lend)
		}
		if got != want {
			t.Errorf("%q: lend %s, want %s", body, got, want)
		}
	}
}

// runtime.container.fresh_home_for takes accept terms (SPEC §6.8).
func TestFreshHomeForTerms(t *testing.T) {
	c := Defaults()
	c.Runtime.Container.FreshHomeFor = []string{"class=ci", "owner:agent"}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	c.Runtime.Container.FreshHomeFor = []string{"=x"}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "runtime.container.fresh_home_for") {
		t.Fatalf("a bad term: %v", err)
	}
}

// runtime.container.fsync is "on" (default) or "off" (SPEC §6.8).
func TestContainerFsyncSetting(t *testing.T) {
	for _, v := range []string{"", "on", "off"} {
		c := Defaults()
		c.Runtime.Container.Fsync = v
		if err := c.Validate(); err != nil {
			t.Errorf("fsync = %q: %v", v, err)
		}
	}
	c := Defaults()
	c.Runtime.Container.Fsync = "false"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "runtime.container.fsync") {
		t.Fatalf("a bad value: %v", err)
	}
	if Defaults().Runtime.Container.Fsync == "off" {
		t.Fatal("fsync must default to on")
	}
}

// runtime.container.vm_return is "on" (default) or "off" (SPEC §6.3).
func TestContainerVMReturnSetting(t *testing.T) {
	for _, v := range []string{"", "on", "off"} {
		c := Defaults()
		c.Runtime.Container.VMReturn = v
		if err := c.Validate(); err != nil {
			t.Errorf("vm_return = %q: %v", v, err)
		}
	}
	c := Defaults()
	c.Runtime.Container.VMReturn = "auto"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "runtime.container.vm_return") {
		t.Fatalf("a bad value: %v", err)
	}
	if Defaults().Runtime.Container.VMReturn == "off" {
		t.Fatal("vm_return must default to on")
	}
}

func TestAcceptEnvAllowIsValidated(t *testing.T) {
	c := Defaults()
	c.Accept.EnvAllow = []string{"GOFLAGS", "MYAPP_*"}
	if err := c.Validate(); err != nil {
		t.Fatalf("valid accept.env_allow: %v", err)
	}
	c.Accept.EnvAllow = []string{"GOFLAGS", "BAD-NAME"}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), `accept.env_allow: "BAD-NAME"`) {
		t.Fatalf("invalid accept.env_allow: %v", err)
	}
}

// accept.io_pressure_max defaults to 50 % over 60 s, 0 turns it off, and
// values outside 0..100 or a bad window are refused (SPEC §6.3).
func TestIOPressureGateConfig(t *testing.T) {
	c := Defaults()
	if c.Accept.IOPressureMax != 50 || c.IOPressureWindowDuration() != 60*time.Second {
		t.Fatalf("defaults: %d, %s", c.Accept.IOPressureMax, c.IOPressureWindowDuration())
	}
	p := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(p, []byte("[accept]\nio_pressure_max = 0\nio_pressure_window = \"2m\"\n"), 0o600)
	got, err := Load(p)
	if err != nil || got.Accept.IOPressureMax != 0 || got.IOPressureWindowDuration() != 2*time.Minute {
		t.Fatalf("explicit: %+v %v", got.Accept, err)
	}
	for _, bad := range []string{"io_pressure_max = 101", "io_pressure_max = -1", "io_pressure_window = \"soon\""} {
		os.WriteFile(p, []byte("[accept]\n"+bad+"\n"), 0o600)
		if _, err := Load(p); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

// accept.cpu_lend_after and cpu_lend_window default to 45 s and 90 s; a
// value is a duration within its bounds (10 s to 10 min, 30 s to 30 min) or
// refused, saying the bounds (SPEC §6.3).
func TestCPULendConfig(t *testing.T) {
	c := Defaults()
	if a, w := c.CPULendDurations(); a != 45*time.Second || w != 90*time.Second {
		t.Fatalf("defaults: %s, %s", a, w)
	}
	p := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(p, []byte("[accept]\ncpu_lend_after = \"2m\"\ncpu_lend_window = \"5m\"\n"), 0o600)
	got, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if a, w := got.CPULendDurations(); a != 2*time.Minute || w != 5*time.Minute {
		t.Fatalf("explicit: %s, %s", a, w)
	}
	for _, bad := range []string{`cpu_lend_after = "5s"`, `cpu_lend_after = "11m"`, `cpu_lend_after = "soon"`,
		`cpu_lend_window = "10s"`, `cpu_lend_window = "31m"`} {
		os.WriteFile(p, []byte("[accept]\n"+bad+"\n"), 0o600)
		if _, err := Load(p); err == nil || !strings.Contains(err.Error(), "use a duration from") {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

// runtime.container.host_trim_off_until is an RFC 3339 time or empty.
func TestHostTrimOffUntilSetting(t *testing.T) {
	for _, v := range []string{"", "2026-11-27T15:15:00Z"} {
		c := Defaults()
		c.Runtime.Container.HostTrimOffUntil = v
		if err := c.Validate(); err != nil {
			t.Errorf("host_trim_off_until = %q: %v", v, err)
		}
	}
	c := Defaults()
	c.Runtime.Container.HostTrimOffUntil = "15:15"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "host_trim_off_until") {
		t.Fatalf("a bad value: %v", err)
	}
}

// runtime.job_spool_budget and runtime.blob_cap are sizes; the budget may
// be 0 (no bound), the cap may not.
func TestHostBoundSettings(t *testing.T) {
	for _, v := range []string{"", "0", "5GiB", "512M"} {
		c := Defaults()
		c.Runtime.JobSpoolBudget = v
		if err := c.Validate(); err != nil {
			t.Errorf("job_spool_budget = %q: %v", v, err)
		}
	}
	for _, v := range []string{"", "8GiB"} {
		c := Defaults()
		c.Runtime.BlobCap = v
		if err := c.Validate(); err != nil {
			t.Errorf("blob_cap = %q: %v", v, err)
		}
	}
	c := Defaults()
	c.Runtime.JobSpoolBudget = "lots"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "job_spool_budget") {
		t.Fatalf("a bad budget: %v", err)
	}
	c = Defaults()
	c.Runtime.BlobCap = "0"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "blob_cap") {
		t.Fatalf("a zero cap: %v", err)
	}
}

// accept.cpu_cap: absent is the CPU pool (""), "pool" and "ask" load as
// written (SPEC §6.8).
func TestCPUCapLoads(t *testing.T) {
	for body, want := range map[string]string{"": "", "cpu_cap = \"pool\"\n": CPUCapPool, "cpu_cap = \"ask\"\n": CPUCapAsk, "cpu_cap = \"share\"\n": CPUCapShare} {
		p := filepath.Join(t.TempDir(), "config.toml")
		os.WriteFile(p, []byte("[accept]\n"+body), 0o600)
		c, err := Load(p)
		if err != nil || c.Accept.CPUCap != want {
			t.Errorf("%q: cpu_cap %q (%v), want %q", body, c.Accept.CPUCap, err, want)
		}
	}
}

func TestCPUPoolLoads(t *testing.T) {
	for body, want := range map[string]string{
		"cpu_pool = 16\n":  "",
		"cpu_pool = 0\n":   "",
		"cpu_pool = -1\n":  "accept.cpu_pool = -1",
		"cpu_pool = 0.5\n": "at least 1 CPU",
	} {
		p := filepath.Join(t.TempDir(), "config.toml")
		os.WriteFile(p, []byte("[accept]\n"+body), 0o600)
		_, err := Load(p)
		if (want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), want)) {
			t.Errorf("%q: %v, want %q", body, err, want)
		}
	}
}

// runtime.container.cache_trim_margin loads as a size and a bad one is
// named (SPEC §6.2).
func TestCacheTrimMarginSetting(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(p, []byte("[runtime.container]\ncache_trim_margin = \"10GiB\"\n"), 0o600)
	c, err := Load(p)
	if err != nil || c.Runtime.Container.CacheTrimMargin != "10GiB" {
		t.Fatalf("%v %q", err, c.Runtime.Container.CacheTrimMargin)
	}
	d := Defaults()
	d.Runtime.Container.CacheTrimMargin = "lots"
	if err := d.Validate(); err == nil || !strings.Contains(err.Error(), "cache_trim_margin") {
		t.Fatalf("a bad margin: %v", err)
	}
}

// runtime.container.build_cache_trim is "on" (default) or "off" (SPEC §6.2).
func TestBuildCacheTrimSetting(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(p, []byte("[runtime.container]\nbuild_cache_trim = \"off\"\n"), 0o600)
	c, err := Load(p)
	if err != nil || c.Runtime.Container.BuildCacheTrim != "off" {
		t.Fatalf("%v %q", err, c.Runtime.Container.BuildCacheTrim)
	}
	if d := Defaults(); d.Runtime.Container.BuildCacheTrim != "" || d.Validate() != nil {
		t.Fatalf("the default is unset (on): %q %v", d.Runtime.Container.BuildCacheTrim, d.Validate())
	}
	d := Defaults()
	d.Runtime.Container.BuildCacheTrim = "sometimes"
	if err := d.Validate(); err == nil || !strings.Contains(err.Error(), "build_cache_trim") {
		t.Fatalf("a bad value: %v", err)
	}
}

// runtime.container.others_window loads as a duration between 1m and 1h
// and others_wakes as 0 to 16; unset leaves both to the daemon.
func TestOthersSettings(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(p, []byte("[runtime.container]\nothers_window = \"5m\"\nothers_wakes = 0\n"), 0o600)
	c, err := Load(p)
	if err != nil || c.Runtime.Container.OthersWindow != "5m" || c.Runtime.Container.OthersWakes == nil || *c.Runtime.Container.OthersWakes != 0 {
		t.Fatalf("%v %+v", err, c.Runtime.Container)
	}
	if d := Defaults(); d.Runtime.Container.OthersWindow != "" || d.Runtime.Container.OthersWakes != nil {
		t.Fatalf("defaults: %+v", d.Runtime.Container)
	}
	for _, bad := range []string{"30s", "2h", "soon"} {
		d := Defaults()
		d.Runtime.Container.OthersWindow = bad
		if err := d.Validate(); err == nil || !strings.Contains(err.Error(), "others_window") {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	for _, bad := range []int{-1, 17} {
		d := Defaults()
		d.Runtime.Container.OthersWakes = &bad
		if err := d.Validate(); err == nil || !strings.Contains(err.Error(), "others_wakes") {
			t.Fatalf("%d: %v", bad, err)
		}
	}
}

func TestHoldLendYieldGrace(t *testing.T) {
	h := HoldConfig{LendToRestartable: true}
	if g := h.Lend().YieldGrace; g != 60 {
		t.Fatalf("default grace %v, want 60 s", g)
	}
	h.LendYieldGrace = "90s"
	if g := h.Lend().YieldGrace; g != 90 {
		t.Fatalf("grace %v, want 90 s", g)
	}
	p := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(p, []byte("[accept]\n[accept.hold]\ncpus = 4\nmem = \"8GiB\"\nfor = [\"class=ci\"]\nlend_to_restartable = true\nlend_yield_grace = \"0s\"\n"), 0o600)
	if _, err := Load(p); err == nil || !strings.Contains(err.Error(), "lend_yield_grace") {
		t.Fatalf("a zero grace: %v, want it refused", err)
	}
}

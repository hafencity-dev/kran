package execenv

import (
	"context"
	"regexp"
	"strings"
	"testing"
)

// The node names the browser its runner image has, by the version the
// Dockerfile pins, so an origin sends a browser job only where that browser
// is. An image without one names none.
func TestContainerRuntimeNamesItsChromium(t *testing.T) {
	want := regexp.MustCompile(`ARG CHROMIUM_VERSION=([0-9.]+)-`).FindStringSubmatch(runnerDockerfile)
	if want == nil {
		t.Fatal("the runner Dockerfile pins no CHROMIUM_VERSION")
	}
	dk := &dockerEnv{ver: dockerVersion{APIVersion: "1.45"}}
	for _, tc := range []struct{ dockerfile, version string }{
		{"", want[1]}, // the real one
		{"FROM scratch\n", ""},
		{"FROM scratch\nARG CHROMIUM_VERSION=\n", ""},
	} {
		te := newTestEnv(t, func(o *Options, tun *tunables) {
			o.Container = "on"
			tun.runnerDockerfile = tc.dockerfile
		})
		rt, ok := te.m.containerRuntime(context.Background(), dk, "")
		got, named := rt.Toolchains["chromium"]
		if !ok || got != tc.version || named != (tc.version != "") || rt.Toolchains["mise"] != "auto" {
			t.Errorf("Dockerfile %.40q: toolchains %v, want chromium %q", tc.dockerfile, rt.Toolchains, tc.version)
		}
	}
}

// A browser on PATH would switch on tests of any repository that skip
// without one, and a desktop package would bring xdg-open: the image has
// neither. Only $KRAN_CHROMIUM names the browser, and the build proves that
// it loads a page.
func TestRunnerChromiumStaysOutOfThePath(t *testing.T) {
	const bin = "/usr/local/lib/kran/chromium/chromium"
	if !strings.Contains(runnerDockerfile, "\nENV KRAN_CHROMIUM="+bin+"\n") {
		t.Errorf("the image does not name %s as KRAN_CHROMIUM", bin)
	}
	for _, dir := range strings.Split(ctrPathFor("/home/x", false), ":") {
		if strings.HasPrefix(bin, strings.TrimSuffix(dir, "/")+"/") && !strings.Contains(strings.TrimPrefix(bin, dir+"/"), "/") {
			t.Errorf("%s is on the job's PATH (%s)", bin, dir)
		}
	}
	var code []string
	for _, line := range strings.Split(runnerDockerfile, "\n") {
		if !strings.HasPrefix(line, "#") {
			code = append(code, line)
		}
	}
	installs := strings.Join(code, "\n")
	for _, pkg := range []string{"xdg-utils", "x11-utils", "libgtk-3", "chromium-sandbox"} {
		if strings.Contains(installs, pkg) {
			t.Errorf("the image installs %s", pkg)
		}
	}
	if regexp.MustCompile(`(?m)^\s+(chromium|google-chrome\S*)\s`).MatchString(installs) || strings.Contains(installs, "/usr/bin/chromium") {
		t.Error("the image puts a browser on PATH")
	}
	if !strings.Contains(installs, "--dump-dom") || !strings.Contains(installs, "grep 'not found'") {
		t.Error("the build does not prove that the browser starts")
	}
}

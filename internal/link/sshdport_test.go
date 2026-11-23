package link

import (
	"os"
	"path/filepath"
	"testing"
)

// The port sshd listens on is the effective one: an Include of drop-ins
// (Ubuntu and Debian ship `Include /etc/ssh/sshd_config.d/*.conf` at the
// top of sshd_config) is read where it stands, in sorted order, and the
// first Port wins; nothing after the first Match counts.
func TestSSHDPortFollowsIncludes(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(dir, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	main := filepath.Join(dir, "sshd_config")
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  int
	}{
		{"none", map[string]string{"sshd_config": "PasswordAuthentication no\n"}, 22},
		{"main", map[string]string{"sshd_config": "Port 2200\n"}, 2200},
		{"drop-in", map[string]string{"sshd_config": "Include sshd_config.d/*.conf\nPasswordAuthentication no\n", "sshd_config.d/20-port.conf": "Port 2222\n"}, 2222},
		{"drop-in-before-main", map[string]string{"sshd_config": "Include " + filepath.Join(dir, "sshd_config.d") + "/*.conf\nPort 2200\n", "sshd_config.d/20-port.conf": "port\t2222\n"}, 2222},
		{"sorted", map[string]string{"sshd_config": "Include sshd_config.d/*.conf\n", "sshd_config.d/50-b.conf": "Port 2250\n", "sshd_config.d/10-a.conf": "Port 2210\n"}, 2210},
		{"after-match", map[string]string{"sshd_config": "Match User x\n  Port 2299\n"}, 22},
		{"include-loop", map[string]string{"sshd_config": "Include sshd_config\nPort 2201\n"}, 2201},
	} {
		t.Run(tc.name, func(t *testing.T) {
			os.RemoveAll(filepath.Join(dir, "sshd_config.d"))
			for rel, body := range tc.files {
				write(rel, body)
			}
			if got := sshdPortFrom(main); got != tc.want {
				t.Fatalf("port %d, want %d", got, tc.want)
			}
		})
	}
}

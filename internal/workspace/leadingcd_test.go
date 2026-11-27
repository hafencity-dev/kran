package workspace

import "testing"

func TestLeadingCd(t *testing.T) {
	for text, want := range map[string]string{
		"cd /w/lok/product/backend && go test ./...": "/w/lok/product/backend",
		"  cd /w/lok; make lint":                     "/w/lok",
		"cd /w/lok\ngo test ./...":                   "/w/lok",
		"cd /w/lok":                                  "/w/lok",
		"cd product/web && pnpm test":                "product/web",
		"cd /w/lok || exit 1; go test":               "",
		"cd /w/lok | cat":                            "",
		"cd '/w/lok' && go test":                     "",
		"cd \"$HOME/lok\" && go test":                "",
		"cd ~/lok && go test":                        "",
		"cdx /w && go test":                          "",
		"cd && go test":                              "",
		"true && cd /w/lok && go test":               "",
	} {
		dir, start, end, ok := LeadingCd(text)
		if dir != want || ok != (want != "") || (ok && text[start:end] != dir) {
			t.Errorf("%q: %q %d:%d %v, want %q", text, dir, start, end, ok, want)
		}
	}
}

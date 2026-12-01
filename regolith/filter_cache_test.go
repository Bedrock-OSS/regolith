package regolith

import "testing"

func TestInputMatcher(t *testing.T) {
	matcher := newInputMatcher([]string{
		"BP/manifest.json", "data/gametests", "RP/**/*.json", "BP/*.txt"})
	cases := map[string]bool{
		"BP/manifest.json":             true,
		"BP/manifest.json.bak":         false,
		"data/gametests/src/main.ts":   true,
		"data/gametests2/src/main.ts":  false,
		"data/gametests":               true,
		"RP/a.json":                    true,
		"RP/textures/blocks/a.json":    true,
		"RP/textures/blocks/a.png":     false,
		"RP/textures/blocks/a.json.md": false,
		"BP/RP/a.json":                 false,
		"BP/a.txt":                     true,
		"BP/sub/a.txt":                 false,
		"BP/a+b.txt":                   true,
	}
	for path, expected := range cases {
		if matcher.matches(path) != expected {
			t.Errorf("matches(%q) = %v, expected %v", path, !expected, expected)
		}
	}
	everything := newInputMatcher(nil)
	if !everything.matches("anything/at/all") {
		t.Error("nil inputs should match every path")
	}
	nothing := newInputMatcher([]string{})
	if nothing.matches("BP/a.txt") {
		t.Error("empty inputs should match nothing")
	}
}

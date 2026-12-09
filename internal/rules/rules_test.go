package rules

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testRules = `
rules:
  - name: keep-internal
    match: '^registry\.internal\.example\.com/'
    replace: '$0'
  - name: quay-mirror
    match: '^quay\.io/(.+)$'
    replace: 'mirror.example.com/quay/$1'
  - name: dockerhub-mirror
    match: '^docker\.io/(?P<repo>.+)$'
    replace: 'mirror.example.com/dockerhub/${repo}'
`

func TestRewrite(t *testing.T) {
	rs, err := Parse([]byte(testRules))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		in, want, rule string
		changed        bool
	}{
		{"nginx", "mirror.example.com/dockerhub/library/nginx", "dockerhub-mirror", true},
		{"nginx:1.27", "mirror.example.com/dockerhub/library/nginx:1.27", "dockerhub-mirror", true},
		{"docker.io/bitnami/redis:7", "mirror.example.com/dockerhub/bitnami/redis:7", "dockerhub-mirror", true},
		{"quay.io/foo/bar@sha256:" + strings.Repeat("a", 64), "mirror.example.com/quay/foo/bar@sha256:" + strings.Repeat("a", 64), "quay-mirror", true},
		{"quay.io/foo/bar:v1@sha256:" + strings.Repeat("b", 64), "mirror.example.com/quay/foo/bar:v1@sha256:" + strings.Repeat("b", 64), "quay-mirror", true},
		{"registry.internal.example.com/quay.io/x:1", "registry.internal.example.com/quay.io/x:1", "keep-internal", false},
		{"localhost:5000/app:dev", "localhost:5000/app:dev", "", false},
		{"Not A Valid Image", "Not A Valid Image", "", false},
	}
	for _, tt := range tests {
		got, err := rs.Rewrite(tt.in)
		if err != nil {
			t.Errorf("Rewrite(%q) error: %v", tt.in, err)
			continue
		}
		if got.Image != tt.want || got.Rule != tt.rule || got.Changed != tt.changed {
			t.Errorf("Rewrite(%q) = %+v, want image=%q rule=%q changed=%v", tt.in, got, tt.want, tt.rule, tt.changed)
		}
	}
}

func TestRewriteIdempotent(t *testing.T) {
	rs, err := Parse([]byte(testRules))
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range []string{"nginx", "quay.io/a/b:1", "docker.io/x/y"} {
		first, _ := rs.Rewrite(in)
		second, err := rs.Rewrite(first.Image)
		if err != nil || second.Changed {
			t.Errorf("rewriting %q twice changed it again: %q -> %q (err %v)", in, first.Image, second.Image, err)
		}
	}
}

func TestRewriteInvalidOutput(t *testing.T) {
	rs, err := Parse([]byte(`
rules:
  - name: broken
    match: '^docker\.io/.*$'
    replace: 'NOT VALID'
`))
	if err != nil {
		t.Fatal(err)
	}
	got, err := rs.Rewrite("nginx")
	if err == nil {
		t.Fatal("expected error for invalid output")
	}
	if got.Image != "nginx" || got.Changed {
		t.Errorf("expected original image on error, got %+v", got)
	}
}

func TestParseErrors(t *testing.T) {
	for name, doc := range map[string]string{
		"bad regex":     "rules:\n  - {name: a, match: '(', replace: x}\n",
		"missing name":  "rules:\n  - {match: a, replace: x}\n",
		"missing match": "rules:\n  - {name: a, replace: x}\n",
		"duplicate":     "rules:\n  - {name: a, match: a, replace: x}\n  - {name: a, match: b, replace: y}\n",
		"unknown key":   "rules:\n  - {name: a, match: a, replace: x, regex: y}\n",
	} {
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestStoreReloadKeepsLastGood(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rules.yaml")
	write := func(s string) {
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(testRules)
	s, err := NewStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s.Get().Len() != 3 {
		t.Fatalf("want 3 rules, got %d", s.Get().Len())
	}

	write("rules:\n  - {name: a, match: '(', replace: x}\n")
	if _, err := s.Reload(); err == nil {
		t.Fatal("expected reload error")
	}
	if s.Get().Len() != 3 {
		t.Fatal("bad reload replaced rules")
	}

	write("rules:\n  - {name: a, match: '^x', replace: y}\n")
	changed, err := s.Reload()
	if err != nil || !changed || s.Get().Len() != 1 {
		t.Fatalf("good reload: changed=%v err=%v len=%d", changed, err, s.Get().Len())
	}
}

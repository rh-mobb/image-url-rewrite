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
		got, err := rs.Rewrite(tt.in, "team-a")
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
		first, _ := rs.Rewrite(in, "team-a")
		second, err := rs.Rewrite(first.Image, "team-a")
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
	got, err := rs.Rewrite("nginx", "team-a")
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

func TestRewriteNamespace(t *testing.T) {
	rs, err := Parse([]byte(`
rules:
  - name: quay-internal
    match: '^quay\.io/(?:.+/)?([^/:@]+)([:@].*)?$'
    replace: 'image-registry.openshift-image-registry.svc:5000/${namespace}/$1$2'
  - name: unbraced
    match: '^docker\.io/library/(.+)$'
    replace: 'registry.example.com/$namespace/$1'
  - name: literal-dollar
    match: '^ghcr\.io/(.+)$'
    replace: 'registry.example.com/$$namespace/$1'
`))
	if err != nil {
		t.Fatal(err)
	}
	digest := "sha256:" + strings.Repeat("c", 64)
	tests := []struct{ in, ns, want string }{
		{"quay.io/org/app:v1", "team-a", "image-registry.openshift-image-registry.svc:5000/team-a/app:v1"},
		{"quay.io/org/sub/app", "team-b", "image-registry.openshift-image-registry.svc:5000/team-b/app"},
		{"quay.io/app@" + digest, "team-a", "image-registry.openshift-image-registry.svc:5000/team-a/app@" + digest},
		{"nginx:1.27", "team-c", "registry.example.com/team-c/nginx:1.27"},
	}
	for _, tt := range tests {
		got, err := rs.Rewrite(tt.in, tt.ns)
		if err != nil || got.Image != tt.want || !got.Changed {
			t.Errorf("Rewrite(%q, %q) = %+v, %v; want %q", tt.in, tt.ns, got, err, tt.want)
		}
	}

	// "$$namespace" is a literal "$namespace", which is not a valid reference.
	if _, err := rs.Rewrite("ghcr.io/a/b", "team-a"); err == nil {
		t.Error("expected invalid-reference error for literal $namespace")
	}
	// Rules using the namespace variable need a namespace.
	got, err := rs.Rewrite("quay.io/org/app", "")
	if err == nil || got.Changed {
		t.Errorf("expected error and no change with empty namespace, got %+v, %v", got, err)
	}
}

func TestTemplateValidation(t *testing.T) {
	bad := map[string]string{
		"reserved group":      `{name: a, match: '^(?P<namespace>.+)$', replace: 'x/${namespace}'}`,
		"group out of range":  `{name: a, match: '^(.+)$', replace: 'x/$2'}`,
		"unknown named group": `{name: a, match: '^(?P<repo>.+)$', replace: 'x/${rpo}'}`,
		"digit-text name":     `{name: a, match: '^(.+)$', replace: 'x/$1abc'}`,
	}
	for name, rule := range bad {
		if _, err := Parse([]byte("rules:\n  - " + rule + "\n")); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	good := []string{
		`{name: a, match: '^(.+)$', replace: 'x/${1}abc'}`,
		`{name: a, match: '^(?P<repo>.+)$', replace: 'x/${repo}/$repo'}`,
		`{name: a, match: '^(.+)$', replace: 'x/$$1/$1'}`,
		`{name: a, match: '^(.+)$', replace: 'x/${namespace}/$1'}`,
		`{name: a, match: '^(.+)$', replace: 'x/$ {/$1'}`,
	}
	for _, rule := range good {
		if _, err := Parse([]byte("rules:\n  - " + rule + "\n")); err != nil {
			t.Errorf("%s: unexpected error %v", rule, err)
		}
	}
}

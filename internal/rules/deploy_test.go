package rules

import (
	"os"
	"testing"

	"sigs.k8s.io/yaml"
)

// TestDeployConfigMapRules ensures the rules shipped in deploy/configmap.yaml
// load and do not rewrite their own output.
func TestDeployConfigMapRules(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/configmap.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := yaml.Unmarshal(raw, &cm); err != nil {
		t.Fatal(err)
	}
	rs, err := Parse([]byte(cm.Data["rules.yaml"]))
	if err != nil {
		t.Fatalf("deploy/configmap.yaml rules invalid: %v", err)
	}
	for _, img := range []string{"nginx", "nginx:1.27", "bitnami/redis:7", "quay.io/a/b:1", "registry.redhat.io/ubi9/ubi"} {
		first, err := rs.Rewrite(img, "team-a")
		if err != nil {
			t.Errorf("%s: %v", img, err)
			continue
		}
		if second, _ := rs.Rewrite(first.Image, "team-a"); second.Changed {
			t.Errorf("%s: not idempotent: %s -> %s", img, first.Image, second.Image)
		}
	}
}

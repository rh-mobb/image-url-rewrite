// Package rules loads regex-based image rewrite rules and applies them to
// container image references.
package rules

import (
	"errors"
	"fmt"
	"regexp"

	"github.com/distribution/reference"
	"sigs.k8s.io/yaml"
)

// Config is the on-disk YAML format stored in the ConfigMap.
//
//	rules:
//	  - name: dockerhub-mirror
//	    match: '^docker\.io/(.+)$'
//	    replace: 'mirror.example.com/dockerhub/$1'
type Config struct {
	Rules []RuleSpec `json:"rules"`
}

// RuleSpec is a single uncompiled rule.
type RuleSpec struct {
	// Name identifies the rule in logs.
	Name string `json:"name"`
	// Match is a Go RE2 regular expression evaluated against the
	// normalized image reference (e.g. "nginx" becomes
	// "docker.io/library/nginx").
	Match string `json:"match"`
	// Replace is the replacement template. $1, ${1} and ${name} expand to
	// capture groups, as in regexp.Regexp.ReplaceAllString.
	Replace string `json:"replace"`
}

// Rule is a compiled RuleSpec.
type Rule struct {
	Name    string
	re      *regexp.Regexp
	replace string
}

// RuleSet is an ordered list of compiled rules. The first matching rule wins.
// A RuleSet is immutable and safe for concurrent use.
type RuleSet struct {
	rules []Rule
}

// Parse decodes and compiles a YAML rules document.
func Parse(data []byte) (*RuleSet, error) {
	var cfg Config
	if err := yaml.UnmarshalStrict(data, &cfg); err != nil {
		return nil, fmt.Errorf("decoding rules: %w", err)
	}
	return Compile(cfg)
}

// Compile validates and compiles a Config.
func Compile(cfg Config) (*RuleSet, error) {
	rs := &RuleSet{rules: make([]Rule, 0, len(cfg.Rules))}
	seen := make(map[string]bool, len(cfg.Rules))
	var errs []error
	for i, spec := range cfg.Rules {
		name := spec.Name
		if name == "" {
			errs = append(errs, fmt.Errorf("rule %d: name is required", i))
			continue
		}
		if seen[name] {
			errs = append(errs, fmt.Errorf("rule %d: duplicate name %q", i, name))
			continue
		}
		seen[name] = true
		if spec.Match == "" {
			errs = append(errs, fmt.Errorf("rule %q: match is required", name))
			continue
		}
		re, err := regexp.Compile(spec.Match)
		if err != nil {
			errs = append(errs, fmt.Errorf("rule %q: invalid match: %w", name, err))
			continue
		}
		rs.rules = append(rs.rules, Rule{Name: name, re: re, replace: spec.Replace})
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return rs, nil
}

// Len returns the number of rules.
func (rs *RuleSet) Len() int { return len(rs.rules) }

// Result describes the outcome of Rewrite.
type Result struct {
	// Image is the rewritten image, or the original if nothing changed.
	Image string
	// Rule is the name of the matching rule, empty if none matched.
	Rule string
	// Changed reports whether Image differs from the input.
	Changed bool
}

// Rewrite applies the first matching rule to image. Matching is done against
// the normalized reference so rules can rely on an explicit registry host.
// If no rule matches, or the image cannot be parsed, the original image is
// returned unchanged. An error is returned only when a rule matches but
// produces an invalid image reference; the caller should keep the original.
func (rs *RuleSet) Rewrite(image string) (Result, error) {
	unchanged := Result{Image: image}
	if rs == nil {
		return unchanged, nil
	}
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		// Not a valid reference; leave it for the API server/kubelet to reject.
		return unchanged, nil
	}
	normalized := named.String()

	for _, r := range rs.rules {
		if !r.re.MatchString(normalized) {
			continue
		}
		out := r.re.ReplaceAllString(normalized, r.replace)
		if _, err := reference.ParseNormalizedNamed(out); err != nil {
			return unchanged, fmt.Errorf("rule %q rewrote %q to invalid reference %q: %w", r.Name, image, out, err)
		}
		if out == normalized {
			// Matching rule that is a no-op (e.g. an allowlist entry) still
			// stops evaluation, but the original spelling is preserved.
			return Result{Image: image, Rule: r.Name}, nil
		}
		return Result{Image: out, Rule: r.Name, Changed: true}, nil
	}
	return unchanged, nil
}

// Package rules loads regex-based image rewrite rules and applies them to
// container image references.
package rules

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/distribution/reference"
	"sigs.k8s.io/yaml"
)

// Config is the on-disk YAML format stored in the ConfigMap.
//
//	rules:
//	  - name: dockerhub-mirror
//	    match: '^docker\.io/(.+)$'
//	    replace: 'mirror.example.com/dockerhub/$1'
//	  - name: quay-to-internal-registry
//	    match: '^quay\.io/(?:.+/)?([^/:@]+)([:@].*)?$'
//	    replace: 'image-registry.openshift-image-registry.svc:5000/${namespace}/$1$2'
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
	// capture groups, as in regexp.Regexp.ReplaceAllString. $namespace and
	// ${namespace} expand to the namespace of the Pod being admitted. Use $$
	// for a literal dollar sign.
	Replace string `json:"replace"`
}

// NamespaceVar is the replacement variable that expands to the Pod's
// namespace. A match regex may not define a capture group with this name.
const NamespaceVar = "namespace"

// Rule is a compiled RuleSpec.
type Rule struct {
	Name    string
	re      *regexp.Regexp
	replace string
	// nsRefs are the positions of $namespace/${namespace} in replace.
	nsRefs []templateRef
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
		nsRefs, err := checkTemplate(re, spec.Replace)
		if err != nil {
			errs = append(errs, fmt.Errorf("rule %q: %w", name, err))
			continue
		}
		rs.rules = append(rs.rules, Rule{Name: name, re: re, replace: spec.Replace, nsRefs: nsRefs})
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
// returned unchanged. namespace is the Pod's namespace, substituted for
// $namespace/${namespace} in replacement templates. An error is returned only
// when a rule matches but cannot produce a valid image reference; the caller
// should keep the original.
func (rs *RuleSet) Rewrite(image, namespace string) (Result, error) {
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
		if len(r.nsRefs) > 0 && namespace == "" {
			return unchanged, fmt.Errorf("rule %q uses ${%s} but the namespace is unknown", r.Name, NamespaceVar)
		}
		out := r.re.ReplaceAllString(normalized, r.template(namespace))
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

// template returns the replacement template with namespace references
// replaced by the (escaped) namespace literal.
func (r *Rule) template(namespace string) string {
	if len(r.nsRefs) == 0 {
		return r.replace
	}
	lit := strings.ReplaceAll(namespace, "$", "$$")
	var b strings.Builder
	prev := 0
	for _, ref := range r.nsRefs {
		b.WriteString(r.replace[prev:ref.start])
		b.WriteString(lit)
		prev = ref.end
	}
	b.WriteString(r.replace[prev:])
	return b.String()
}

// templateRef is a $name or ${name} reference in a replacement template;
// start and end delimit it, including the "$" and braces.
type templateRef struct {
	start, end int
	name       string
}

// parseTemplate finds the references in tmpl using the same rules as
// regexp.Regexp.Expand: "$$" is a literal "$"; "${name}" needs a closing brace
// and a non-empty name; an unbraced name is the longest run of letters,
// digits and underscores. Anything else leaves the "$" as literal text.
func parseTemplate(tmpl string) []templateRef {
	var refs []templateRef
	for i := 0; i < len(tmpl); {
		j := strings.IndexByte(tmpl[i:], '$')
		if j < 0 {
			break
		}
		start := i + j
		rest := tmpl[start+1:]
		if strings.HasPrefix(rest, "$") {
			i = start + 2
			continue
		}
		braced := strings.HasPrefix(rest, "{")
		if braced {
			rest = rest[1:]
		}
		n := 0
		for n < len(rest) {
			c, size := utf8.DecodeRuneInString(rest[n:])
			if c != '_' && !unicode.IsLetter(c) && !unicode.IsDigit(c) {
				break
			}
			n += size
		}
		if n == 0 || (braced && (n >= len(rest) || rest[n] != '}')) {
			i = start + 1
			continue
		}
		end := start + 1 + n
		if braced {
			end += 2
		}
		refs = append(refs, templateRef{start: start, end: end, name: rest[:n]})
		i = end
	}
	return refs
}

// checkTemplate rejects references that regexp would silently expand to an
// empty string, and returns the namespace references.
func checkTemplate(re *regexp.Regexp, tmpl string) ([]templateRef, error) {
	groups := make(map[string]bool)
	for _, g := range re.SubexpNames() {
		if g != "" {
			groups[g] = true
		}
	}
	if groups[NamespaceVar] {
		return nil, fmt.Errorf("match must not define a capture group named %q (reserved for the Pod namespace)", NamespaceVar)
	}
	var nsRefs []templateRef
	for _, ref := range parseTemplate(tmpl) {
		if ref.name == NamespaceVar {
			nsRefs = append(nsRefs, ref)
			continue
		}
		if n, err := strconv.Atoi(ref.name); err == nil {
			if n > re.NumSubexp() {
				return nil, fmt.Errorf("replace references $%s but match has only %d capture group(s)", ref.name, re.NumSubexp())
			}
			continue
		}
		if !groups[ref.name] {
			return nil, fmt.Errorf("replace references unknown group %q (use ${N}text to put text right after a numbered group)", ref.name)
		}
	}
	return nsRefs, nil
}

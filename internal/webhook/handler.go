// Package webhook implements the mutating admission endpoint that rewrites
// Pod container images.
package webhook

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/rh-mobb/image-url-rewrite/internal/rules"
)

const maxBodyBytes = 6 << 20

// RuleSource provides the currently active rules.
type RuleSource interface {
	Get() *rules.RuleSet
}

// Exclusions lists namespaces the webhook must never mutate. It is a second
// line of defence behind the MutatingWebhookConfiguration namespaceSelector,
// which cannot express name prefixes such as "openshift-".
type Exclusions struct {
	Names    []string
	Prefixes []string
}

// Excluded reports whether ns must be skipped.
func (e Exclusions) Excluded(ns string) bool {
	for _, n := range e.Names {
		if ns == n {
			return true
		}
	}
	for _, p := range e.Prefixes {
		if strings.HasPrefix(ns, p) {
			return true
		}
	}
	return false
}

// Handler serves AdmissionReview requests.
type Handler struct {
	Rules      RuleSource
	Exclusions Exclusions
	Log        *slog.Logger
}

type patchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value string `json:"value"`
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		http.Error(w, "content type must be application/json", http.StatusUnsupportedMediaType)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		http.Error(w, "reading body", http.StatusBadRequest)
		return
	}
	if len(body) > maxBodyBytes {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}

	var review admissionv1.AdmissionReview
	if err := json.Unmarshal(body, &review); err != nil || review.Request == nil {
		http.Error(w, "invalid AdmissionReview", http.StatusBadRequest)
		return
	}

	resp := h.review(review.Request)
	resp.UID = review.Request.UID
	out := admissionv1.AdmissionReview{
		TypeMeta: review.TypeMeta,
		Response: resp,
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(out); err != nil {
		h.Log.Error("writing response", "err", err)
	}
}

// review never denies: this webhook only mutates. Problems are surfaced as
// admission warnings and logs so a bad rule cannot block workloads.
func (h *Handler) review(req *admissionv1.AdmissionRequest) *admissionv1.AdmissionResponse {
	allow := &admissionv1.AdmissionResponse{Allowed: true}
	log := h.Log.With("uid", req.UID, "namespace", req.Namespace, "name", req.Name, "op", req.Operation, "subresource", req.SubResource)

	if req.Kind.Group != "" || req.Kind.Kind != "Pod" {
		return allow
	}
	if h.Exclusions.Excluded(req.Namespace) {
		log.Debug("namespace excluded")
		return allow
	}

	var pod corev1.Pod
	if err := json.Unmarshal(req.Object.Raw, &pod); err != nil {
		log.Error("decoding pod", "err", err)
		allow.Warnings = []string{"image-url-rewrite: could not decode pod; images not rewritten"}
		return allow
	}

	var targets []target
	switch {
	case req.SubResource == "" && req.Operation == admissionv1.Create:
		targets = podTargets(&pod)
	case req.SubResource == "ephemeralcontainers" && req.Operation == admissionv1.Update:
		// Only ephemeral containers may change through this subresource,
		// and existing ones are immutable, so only touch newly added ones.
		var old corev1.Pod
		if len(req.OldObject.Raw) > 0 {
			if err := json.Unmarshal(req.OldObject.Raw, &old); err != nil {
				log.Error("decoding old pod", "err", err)
				allow.Warnings = []string{"image-url-rewrite: could not decode old pod; images not rewritten"}
				return allow
			}
		}
		targets = newEphemeralTargets(&pod, &old)
	default:
		return allow
	}

	rs := h.Rules.Get()
	var ops []patchOp
	for _, t := range targets {
		res, err := rs.Rewrite(t.image, req.Namespace)
		if err != nil {
			log.Error("rewrite produced invalid image; keeping original", "container", t.name, "err", err)
			allow.Warnings = append(allow.Warnings, fmt.Sprintf("image-url-rewrite: %v", err))
			continue
		}
		if !res.Changed {
			continue
		}
		log.Info("rewriting image", "container", t.name, "from", t.image, "to", res.Image, "rule", res.Rule)
		ops = append(ops, patchOp{Op: "replace", Path: t.path, Value: res.Image})
	}
	if len(ops) == 0 {
		return allow
	}
	patch, err := json.Marshal(ops)
	if err != nil {
		log.Error("encoding patch", "err", err)
		return allow
	}
	pt := admissionv1.PatchTypeJSONPatch
	allow.Patch = patch
	allow.PatchType = &pt
	return allow
}

type target struct {
	name  string
	image string
	path  string
}

func podTargets(pod *corev1.Pod) []target {
	var ts []target
	for i, c := range pod.Spec.InitContainers {
		ts = append(ts, target{c.Name, c.Image, fmt.Sprintf("/spec/initContainers/%d/image", i)})
	}
	for i, c := range pod.Spec.Containers {
		ts = append(ts, target{c.Name, c.Image, fmt.Sprintf("/spec/containers/%d/image", i)})
	}
	for i, c := range pod.Spec.EphemeralContainers {
		ts = append(ts, target{c.Name, c.Image, fmt.Sprintf("/spec/ephemeralContainers/%d/image", i)})
	}
	return ts
}

func newEphemeralTargets(pod, old *corev1.Pod) []target {
	existing := make(map[string]bool, len(old.Spec.EphemeralContainers))
	for _, c := range old.Spec.EphemeralContainers {
		existing[c.Name] = true
	}
	var ts []target
	for i, c := range pod.Spec.EphemeralContainers {
		if existing[c.Name] {
			continue
		}
		ts = append(ts, target{c.Name, c.Image, fmt.Sprintf("/spec/ephemeralContainers/%d/image", i)})
	}
	return ts
}

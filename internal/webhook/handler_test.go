package webhook

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/rh-mobb/image-url-rewrite/internal/rules"
)

type staticRules struct{ rs *rules.RuleSet }

func (s staticRules) Get() *rules.RuleSet { return s.rs }

func newHandler(t *testing.T) *Handler {
	t.Helper()
	rs, err := rules.Parse([]byte(`
rules:
  - name: dockerhub
    match: '^docker\.io/(.+)$'
    replace: 'mirror.example.com/dockerhub/$1'
`))
	if err != nil {
		t.Fatal(err)
	}
	return &Handler{
		Rules:      staticRules{rs},
		Exclusions: Exclusions{Names: []string{"image-url-rewrite"}, Prefixes: []string{"openshift-", "kube-"}},
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func raw(t *testing.T, pod *corev1.Pod) runtime.RawExtension {
	t.Helper()
	b, err := json.Marshal(pod)
	if err != nil {
		t.Fatal(err)
	}
	return runtime.RawExtension{Raw: b}
}

func send(t *testing.T, h *Handler, req *admissionv1.AdmissionRequest) *admissionv1.AdmissionResponse {
	t.Helper()
	req.UID = "test-uid"
	req.Kind = metav1.GroupVersionKind{Version: "v1", Kind: "Pod"}
	in := admissionv1.AdmissionReview{
		TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"},
		Request:  req,
	}
	body, _ := json.Marshal(in)
	r := httptest.NewRequest(http.MethodPost, "/mutate", bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var out admissionv1.AdmissionReview
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Response == nil || out.Response.UID != "test-uid" || !out.Response.Allowed {
		t.Fatalf("unexpected response: %+v", out.Response)
	}
	if out.APIVersion != "admission.k8s.io/v1" || out.Kind != "AdmissionReview" {
		t.Fatalf("unexpected TypeMeta: %+v", out.TypeMeta)
	}
	return out.Response
}

func patches(t *testing.T, resp *admissionv1.AdmissionResponse) map[string]string {
	t.Helper()
	got := map[string]string{}
	if resp.Patch == nil {
		return got
	}
	if resp.PatchType == nil || *resp.PatchType != admissionv1.PatchTypeJSONPatch {
		t.Fatalf("unexpected patch type %v", resp.PatchType)
	}
	var ops []patchOp
	if err := json.Unmarshal(resp.Patch, &ops); err != nil {
		t.Fatal(err)
	}
	for _, op := range ops {
		if op.Op != "replace" {
			t.Errorf("unexpected op %q", op.Op)
		}
		got[op.Path] = op.Value
	}
	return got
}

func TestCreateRewritesAllContainerKinds(t *testing.T) {
	pod := &corev1.Pod{Spec: corev1.PodSpec{
		InitContainers: []corev1.Container{{Name: "init", Image: "busybox"}},
		Containers: []corev1.Container{
			{Name: "app", Image: "quay.io/keep/me:1"},
			{Name: "sidecar", Image: "envoyproxy/envoy:v1"},
		},
		EphemeralContainers: []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "dbg", Image: "nicolaka/netshoot"}}},
	}}
	resp := send(t, newHandler(t), &admissionv1.AdmissionRequest{
		Namespace: "team-a", Operation: admissionv1.Create, Object: raw(t, pod),
	})
	want := map[string]string{
		"/spec/initContainers/0/image":      "mirror.example.com/dockerhub/library/busybox",
		"/spec/containers/1/image":          "mirror.example.com/dockerhub/envoyproxy/envoy:v1",
		"/spec/ephemeralContainers/0/image": "mirror.example.com/dockerhub/nicolaka/netshoot",
	}
	got := patches(t, resp)
	if len(got) != len(want) {
		t.Fatalf("got patches %v, want %v", got, want)
	}
	for p, v := range want {
		if got[p] != v {
			t.Errorf("%s = %q, want %q", p, got[p], v)
		}
	}
}

func TestEphemeralSubresourceOnlyNewContainers(t *testing.T) {
	old := &corev1.Pod{Spec: corev1.PodSpec{
		Containers:          []corev1.Container{{Name: "app", Image: "nginx"}},
		EphemeralContainers: []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "dbg1", Image: "busybox"}}},
	}}
	pod := old.DeepCopy()
	pod.Spec.EphemeralContainers = append(pod.Spec.EphemeralContainers,
		corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "dbg2", Image: "nicolaka/netshoot"}})

	resp := send(t, newHandler(t), &admissionv1.AdmissionRequest{
		Namespace: "team-a", Operation: admissionv1.Update, SubResource: "ephemeralcontainers",
		Object: raw(t, pod), OldObject: raw(t, old),
	})
	got := patches(t, resp)
	if len(got) != 1 || got["/spec/ephemeralContainers/1/image"] != "mirror.example.com/dockerhub/nicolaka/netshoot" {
		t.Fatalf("unexpected patches %v", got)
	}
}

func TestNoPatch(t *testing.T) {
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "nginx"}}}}
	cases := map[string]*admissionv1.AdmissionRequest{
		"own namespace":       {Namespace: "image-url-rewrite", Operation: admissionv1.Create, Object: raw(t, pod)},
		"openshift namespace": {Namespace: "openshift-monitoring", Operation: admissionv1.Create, Object: raw(t, pod)},
		"kube namespace":      {Namespace: "kube-system", Operation: admissionv1.Create, Object: raw(t, pod)},
		"plain update":        {Namespace: "team-a", Operation: admissionv1.Update, Object: raw(t, pod), OldObject: raw(t, pod)},
		"no match": {Namespace: "team-a", Operation: admissionv1.Create, Object: raw(t, &corev1.Pod{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app", Image: "quay.io/a/b"}},
		}})},
	}
	for name, req := range cases {
		if got := patches(t, send(t, newHandler(t), req)); len(got) != 0 {
			t.Errorf("%s: unexpected patches %v", name, got)
		}
	}
}

func TestBadRequests(t *testing.T) {
	h := newHandler(t)
	for name, r := range map[string]*http.Request{
		"get":          httptest.NewRequest(http.MethodGet, "/mutate", nil),
		"content type": httptest.NewRequest(http.MethodPost, "/mutate", bytes.NewReader([]byte("{}"))),
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code == http.StatusOK {
			t.Errorf("%s: expected error status", name)
		}
	}
	r := httptest.NewRequest(http.MethodPost, "/mutate", bytes.NewReader([]byte(`{"kind":"AdmissionReview"}`)))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest {
		t.Errorf("missing request: got %d", w.Code)
	}
}

func TestNamespaceVariableUsesRequestNamespace(t *testing.T) {
	rs, err := rules.Parse([]byte(`
rules:
  - name: quay-internal
    match: '^quay\.io/(?:.+/)?([^/:@]+)([:@].*)?$'
    replace: 'image-registry.openshift-image-registry.svc:5000/${namespace}/$1$2'
`))
	if err != nil {
		t.Fatal(err)
	}
	h := newHandler(t)
	h.Rules = staticRules{rs}
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "quay.io/org/app:v1"}}}}
	for _, ns := range []string{"team-a", "team-b"} {
		got := patches(t, send(t, h, &admissionv1.AdmissionRequest{Namespace: ns, Operation: admissionv1.Create, Object: raw(t, pod)}))
		want := "image-registry.openshift-image-registry.svc:5000/" + ns + "/app:v1"
		if got["/spec/containers/0/image"] != want {
			t.Errorf("%s: got %v, want %q", ns, got, want)
		}
	}
}

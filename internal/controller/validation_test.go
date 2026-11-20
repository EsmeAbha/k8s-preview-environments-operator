package controller

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	previewv1 "github.com/EsmeAbha/k8s-preview-environments-operator/api/v1alpha1"
)

// These tests send objects to the real API server with the generated CRD installed, so they
// check the OpenAPI and CEL rules exactly as a cluster would apply them. No operator runs.

func validationNamespace(t *testing.T) string {
	t.Helper()
	if testEnv == nil {
		t.Skip("envtest assets not available")
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "validation-"}}
	create(t, ns)
	// No operator runs here, so there are no finalizers and deletion is immediate. Clean up
	// so later tests' operators don't count these objects against their limit.
	t.Cleanup(func() {
		_ = admin.DeleteAllOf(context.Background(), &previewv1.PreviewEnvironment{}, client.InNamespace(ns.Name))
	})
	return ns.Name
}

func TestCRDDefaults(t *testing.T) {
	ns := validationNamespace(t)
	env := &previewv1.PreviewEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: "defaults", Namespace: ns},
		Spec: previewv1.PreviewEnvironmentSpec{
			Repo: "EsmeAbha/shop", PRNumber: 1, GitSHA: "aaaaaaa", Image: "ghcr.io/esmeabha/shop:v1",
			PROpen: true,
		},
	}
	// Send it without ttl, size and containerPort, the way a minimal kubectl manifest would.
	create(t, env)
	got := &previewv1.PreviewEnvironment{}
	if err := get(t, client.ObjectKeyFromObject(env), got); err != nil {
		t.Fatal(err)
	}
	s := got.Spec
	if s.TTL == nil || s.TTL.Duration != 48*time.Hour || s.Size != previewv1.SizeSmall || s.ContainerPort != 8080 || !s.PROpen {
		t.Errorf("defaults: ttl=%v size=%q port=%d prOpen=%v", s.TTL, s.Size, s.ContainerPort, s.PROpen)
	}
}

func TestCRDRejectsBadSpecs(t *testing.T) {
	ns := validationNamespace(t)
	digest := "@sha256:" + strings.Repeat("a", 64)
	cases := []struct {
		name   string
		change func(*previewv1.PreviewEnvironment)
		want   string // part of the API server's error message
	}{
		{"PR number 0", func(e *previewv1.PreviewEnvironment) { e.Spec.PRNumber = 0 }, "prNumber"},
		{"TTL too short", func(e *previewv1.PreviewEnvironment) { e.Spec.TTL = &metav1.Duration{Duration: 10 * time.Minute} }, "ttl must be between 1h and 168h"},
		{"TTL too long", func(e *previewv1.PreviewEnvironment) { e.Spec.TTL = &metav1.Duration{Duration: 200 * time.Hour} }, "ttl must be between 1h and 168h"},
		{"image without tag or digest", func(e *previewv1.PreviewEnvironment) { e.Spec.Image = "ghcr.io/esmeabha/shop" }, "image"},
		{"image :latest", func(e *previewv1.PreviewEnvironment) { e.Spec.Image = "ghcr.io/esmeabha/shop:latest" }, ":latest"},
		{"image bad digest", func(e *previewv1.PreviewEnvironment) { e.Spec.Image = "ghcr.io/esmeabha/shop@sha256:abc" }, "image"},
		{"SHA not hex", func(e *previewv1.PreviewEnvironment) { e.Spec.GitSHA = "not-a-sha" }, "gitSHA"},
		{"repo without owner", func(e *previewv1.PreviewEnvironment) { e.Spec.Repo = "shop" }, "repo"},
		{"unknown size", func(e *previewv1.PreviewEnvironment) { e.Spec.Size = "huge" }, "size"},
		{"name too long", func(e *previewv1.PreviewEnvironment) { e.Name = strings.Repeat("n", 64) }, "at most 63"},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := &previewv1.PreviewEnvironment{
				ObjectMeta: metav1.ObjectMeta{Name: "bad-" + string(rune('a'+i)), Namespace: ns},
				Spec: previewv1.PreviewEnvironmentSpec{
					Repo: "EsmeAbha/shop", PRNumber: 1, GitSHA: "aaaaaaa", Image: "ghcr.io/esmeabha/shop" + digest,
					PROpen: true, TTL: &metav1.Duration{Duration: 48 * time.Hour},
				},
			}
			c.change(env)
			err := admin.Create(context.Background(), env)
			if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want Invalid mentioning %q", err, c.want)
			}
		})
	}
}

func TestCRDKeepsRepoAndPRImmutable(t *testing.T) {
	ns := validationNamespace(t)
	env := newEnv(ns, "immutable", "EsmeAbha/shop", 1)
	create(t, env)
	for name, change := range map[string]func(){
		"repo":     func() { env.Spec.Repo = "EsmeAbha/other" },
		"prNumber": func() { env.Spec.PRNumber = 2 },
	} {
		fresh := &previewv1.PreviewEnvironment{}
		if err := get(t, client.ObjectKeyFromObject(env), fresh); err != nil {
			t.Fatal(err)
		}
		env = fresh
		change()
		err := admin.Update(context.Background(), env)
		if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), name+" is immutable") {
			t.Errorf("changing %s: err = %v, want Invalid", name, err)
		}
	}
}

func TestSampleIsValid(t *testing.T) {
	if testEnv == nil {
		t.Skip("envtest assets not available")
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "samples", "preview_v1alpha1_previewenvironment.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	env := &previewv1.PreviewEnvironment{}
	if err := yaml.UnmarshalStrict(raw, env); err != nil {
		t.Fatal(err)
	}
	_ = admin.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: env.Namespace}})
	if err := admin.Create(context.Background(), env); err != nil {
		t.Fatalf("config/samples is rejected by the CRD: %v", err)
	}
	_ = admin.Delete(context.Background(), env)
}

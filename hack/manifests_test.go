// Package hack holds checks on the generated and hand-written manifests in config/.
// They need no cluster and run with the unit tests: go test ./...
package hack

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	previewv1 "github.com/EsmeAbha/k8s-preview-environments-operator/api/v1alpha1"
)

// decodeAll strictly decodes every object in config/ (unknown fields are errors).
func decodeAll(t *testing.T) map[string][]runtime.Object {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, apiextensionsv1.AddToScheme, previewv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	decoder := serializer.NewCodecFactory(scheme, serializer.EnableStrict).UniversalDeserializer()

	out := map[string][]runtime.Object{}
	err := filepath.WalkDir(filepath.Join("..", "config"), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".yaml") || d.Name() == "kustomization.yaml" {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		r := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(raw)))
		for {
			doc, err := r.Read()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return err
			}
			if len(bytes.TrimSpace(doc)) == 0 {
				continue
			}
			obj, _, err := decoder.Decode(doc, nil, nil)
			if err != nil {
				t.Errorf("%s: %v", path, err)
				continue
			}
			out[filepath.ToSlash(path)] = append(out[filepath.ToSlash(path)], obj)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestManifestsDecode(t *testing.T) {
	objs := decodeAll(t)
	if len(objs) < 8 {
		t.Fatalf("found only %d manifest files under config/", len(objs))
	}
}

// TestClusterRoleHasNoWildcards guards least privilege on the generated ClusterRole. A "*"
// in apiGroups, resources or verbs grants things nobody reviewed, including resource types
// that will only exist in the future.
func TestClusterRoleHasNoWildcards(t *testing.T) {
	objs := decodeAll(t)["../config/rbac/role.yaml"]
	if len(objs) != 1 {
		t.Fatalf("want exactly one object in config/rbac/role.yaml, got %d", len(objs))
	}
	role, ok := objs[0].(*rbacv1.ClusterRole)
	if !ok {
		t.Fatalf("config/rbac/role.yaml is a %T, want ClusterRole", objs[0])
	}
	if len(role.Rules) == 0 {
		t.Fatal("ClusterRole has no rules")
	}
	for i, rule := range role.Rules {
		for field, values := range map[string][]string{
			"apiGroups": rule.APIGroups, "resources": rule.Resources, "verbs": rule.Verbs,
			"resourceNames": rule.ResourceNames, "nonResourceURLs": rule.NonResourceURLs,
		} {
			for _, v := range values {
				if strings.Contains(v, "*") {
					t.Errorf("rule %d: wildcard %q in %s", i, v, field)
				}
			}
		}
		// Verbs that let a holder grant themselves more than they have.
		for _, v := range rule.Verbs {
			if slices.Contains([]string{"escalate", "bind", "impersonate"}, v) {
				t.Errorf("rule %d: privilege-escalation verb %q", i, v)
			}
		}
		// The operator never needs to read Secrets. A rule that grants it would be a red flag.
		for _, r := range rule.Resources {
			if r == "secrets" || r == "pods/exec" || strings.HasPrefix(r, "roles") || strings.HasPrefix(r, "clusterroles") {
				t.Errorf("rule %d: unexpected access to %q", i, r)
			}
		}
	}
}

// TestManagerIsHardened checks the security settings on the operator's own Deployment.
func TestManagerIsHardened(t *testing.T) {
	var dep *appsv1.Deployment
	for _, obj := range decodeAll(t)["../config/manager/manager.yaml"] {
		if d, ok := obj.(*appsv1.Deployment); ok {
			dep = d
		}
	}
	if dep == nil {
		t.Fatal("no Deployment in config/manager/manager.yaml")
	}
	pod := dep.Spec.Template.Spec
	if pod.SecurityContext == nil || pod.SecurityContext.RunAsNonRoot == nil || !*pod.SecurityContext.RunAsNonRoot {
		t.Error("pod must set runAsNonRoot")
	}
	for _, c := range pod.Containers {
		sc := c.SecurityContext
		switch {
		case sc == nil:
			t.Fatalf("container %s has no securityContext", c.Name)
		case sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem:
			t.Errorf("container %s: root filesystem must be read-only", c.Name)
		case sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation:
			t.Errorf("container %s: allowPrivilegeEscalation must be false", c.Name)
		case sc.Capabilities == nil || !slices.Contains(sc.Capabilities.Drop, "ALL"):
			t.Errorf("container %s: must drop ALL capabilities", c.Name)
		}
		if c.Resources.Limits.Memory().IsZero() || c.Resources.Requests.Cpu().IsZero() {
			t.Errorf("container %s: needs a memory limit and a CPU request", c.Name)
		}
		if !slices.Contains(c.Args, "--leader-elect=true") {
			t.Errorf("container %s: leader election must be on (2 replicas)", c.Name)
		}
	}
}

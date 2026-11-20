package controller

import (
	"regexp"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	previewv1 "github.com/EsmeAbha/k8s-preview-environments-operator/api/v1alpha1"
)

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

func TestNamespaceName(t *testing.T) {
	cases := []struct {
		repo string
		pr   int32
		want string
	}{
		{"EsmeAbha/shop", 123, "pr-123-esmeabha-shop"},
		{"EsmeAbha/Shop.Web", 7, "pr-7-esmeabha-shop-web"},
		{"a_b/c--d", 1, "pr-1-a-b-c-d"},   // runs of other characters become one '-'
		{"org/repo-", 2, "pr-2-org-repo"}, // no trailing '-'
	}
	for _, c := range cases {
		if got := NamespaceName(c.repo, c.pr); got != c.want {
			t.Errorf("NamespaceName(%q, %d) = %q, want %q", c.repo, c.pr, got, c.want)
		}
	}
}

func TestNamespaceNameIsAlwaysAValidDNSLabel(t *testing.T) {
	long := "some-organisation-with-a-long-name/" + strings.Repeat("very-long-repository-name-", 4)
	for _, repo := range []string{"EsmeAbha/shop", long, "x/" + strings.Repeat("y", 98)} {
		for _, pr := range []int32{1, 99999, 2147483647} {
			name := NamespaceName(repo, pr)
			if len(name) > 63 || !dnsLabel.MatchString(name) {
				t.Errorf("NamespaceName(%q, %d) = %q (%d chars): not a valid DNS label", repo, pr, name, len(name))
			}
		}
	}
}

func TestLongNamesWithTheSamePrefixStillDiffer(t *testing.T) {
	base := "org/" + strings.Repeat("a", 70)
	a, b := NamespaceName(base+"-one", 1), NamespaceName(base+"-two", 1)
	if a == b {
		t.Fatalf("two different long repos got the same namespace %q", a)
	}
	if NamespaceName(base+"-one", 1) != a {
		t.Fatal("NamespaceName is not deterministic")
	}
}

func TestOwnerLabelsAndOwnedBy(t *testing.T) {
	env := &previewv1.PreviewEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: "shop-pr-123", Namespace: "previews"},
		Spec:       previewv1.PreviewEnvironmentSpec{PRNumber: 123},
	}
	l := OwnerLabels(env)
	want := map[string]string{
		LabelManagedBy:      ManagedByValue,
		LabelOwnerName:      "shop-pr-123",
		LabelOwnerNamespace: "previews",
		LabelPR:             "123",
	}
	for k, v := range want {
		if l[k] != v {
			t.Errorf("label %s = %q, want %q", k, l[k], v)
		}
	}

	ours := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Labels: l}}
	if !OwnedBy(ours, env) {
		t.Error("namespace with our labels should be OwnedBy env")
	}
	other := env.DeepCopy()
	other.Namespace = "team-b"
	if OwnedBy(ours, other) {
		t.Error("a PreviewEnvironment with the same name in another namespace must not own it")
	}
	if OwnedBy(&corev1.Namespace{}, env) {
		t.Error("an unlabelled namespace must not be OwnedBy anyone")
	}
}

func TestOwnerRequestMapsChildToOwner(t *testing.T) {
	env := &previewv1.PreviewEnvironment{ObjectMeta: metav1.ObjectMeta{Name: "shop-pr-123", Namespace: "previews"}}
	child := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Labels: OwnerLabels(env)}}
	reqs := OwnerRequest(child)
	if len(reqs) != 1 || reqs[0].Namespace != "previews" || reqs[0].Name != "shop-pr-123" {
		t.Fatalf("OwnerRequest = %v, want previews/shop-pr-123", reqs)
	}

	// Someone else's object with a look-alike label is ignored.
	foreign := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
		LabelOwnerName: "shop-pr-123", LabelOwnerNamespace: "previews",
	}}}
	if reqs := OwnerRequest(foreign); len(reqs) != 0 {
		t.Fatalf("object without managed-by label mapped to %v", reqs)
	}
}

func TestHostAndURL(t *testing.T) {
	cfg := Config{PreviewDomain: "preview.example.com"}
	if got := URL("pr-123-esmeabha-shop", cfg); got != "https://pr-123-esmeabha-shop.preview.example.com" {
		t.Errorf("URL = %q", got)
	}
}

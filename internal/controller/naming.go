package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	previewv1 "github.com/EsmeAbha/k8s-preview-environments-operator/api/v1alpha1"
)

// Labels and annotations the operator puts on everything it creates.
const (
	LabelManagedBy = "app.kubernetes.io/managed-by"
	ManagedByValue = "preview-env-operator"

	// The PreviewEnvironment lives in a different namespace from the objects it creates, so
	// owner references can't link them (see README). These two labels are the link instead:
	// watches use them to find which PreviewEnvironment to reconcile when a child changes.
	LabelOwnerName      = "preview.esmeabha.dev/owner-name"
	LabelOwnerNamespace = "preview.esmeabha.dev/owner-namespace"
	LabelPR             = "preview.esmeabha.dev/pr"

	// AnnotationGitSHA goes on the pod template, so a new SHA always rolls the Deployment,
	// even if CI reused the same image tag.
	AnnotationGitSHA = "preview.esmeabha.dev/git-sha"

	// Finalizer makes the API server wait for the operator to delete the namespace before
	// the PreviewEnvironment disappears.
	Finalizer = "preview.esmeabha.dev/cleanup"

	// FieldOwner is the server-side apply field manager name.
	FieldOwner = "preview-env-operator"

	// AppName is the name of the Deployment, Service and Ingress inside the preview namespace.
	AppName = "app"
)

const maxDNSLabel = 63

// NamespaceName returns the preview namespace for a repo and PR, for example
// "pr-123-esmeabha-shop" for EsmeAbha/shop #123.
//
// The name is also the first DNS label of the preview host, so it must be a valid DNS label:
// lowercase letters, digits and '-', at most 63 characters. Long names are cut and given a
// short hash of the full repo name, so two long repos with the same prefix still differ.
func NamespaceName(repo string, pr int32) string {
	prefix := fmt.Sprintf("pr-%d-", pr)
	slug := slugify(repo)
	name := prefix + slug
	if len(name) <= maxDNSLabel {
		return strings.TrimRight(name, "-")
	}
	sum := sha256.Sum256([]byte(repo))
	hash := hex.EncodeToString(sum[:])[:8]
	keep := maxDNSLabel - len(prefix) - 1 - len(hash)
	return prefix + strings.TrimRight(slug[:keep], "-") + "-" + hash
}

// slugify lowercases s and turns every run of other characters into a single '-'.
// "EsmeAbha/Shop.Web" becomes "esmeabha-shop-web".
func slugify(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
			continue
		}
		if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	return strings.TrimRight(b.String(), "-")
}

// Host returns the preview hostname, for example "pr-123-esmeabha-shop.preview.example.com".
func Host(namespace, domain string) string {
	return namespace + "." + domain
}

// OwnerLabels is the label set on every object the operator creates for env.
func OwnerLabels(env *previewv1.PreviewEnvironment) map[string]string {
	return map[string]string{
		LabelManagedBy:      ManagedByValue,
		LabelOwnerName:      env.Name,
		LabelOwnerNamespace: env.Namespace,
		LabelPR:             fmt.Sprintf("%d", env.Spec.PRNumber),
	}
}

// PodSelector selects the app's pods. It is a separate, small set because a Deployment's
// selector can't change after creation.
func PodSelector() map[string]string {
	return map[string]string{"app.kubernetes.io/name": AppName}
}

// OwnedBy reports whether obj carries env's owner labels. The operator never adopts,
// changes or deletes a namespace for which this is false.
func OwnedBy(obj client.Object, env *previewv1.PreviewEnvironment) bool {
	l := obj.GetLabels()
	return l[LabelManagedBy] == ManagedByValue &&
		l[LabelOwnerName] == env.Name &&
		l[LabelOwnerNamespace] == env.Namespace
}

// OwnerRequest maps a child object back to the PreviewEnvironment that created it, using the
// owner labels. Watches use it so that a change to any child (say, a deleted NetworkPolicy)
// queues a reconcile of its owner. Objects without the labels map to nothing.
func OwnerRequest(obj client.Object) []reconcile.Request {
	l := obj.GetLabels()
	name, ns := l[LabelOwnerName], l[LabelOwnerNamespace]
	if l[LabelManagedBy] != ManagedByValue || name == "" || ns == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}}}
}

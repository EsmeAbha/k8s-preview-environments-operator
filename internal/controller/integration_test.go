package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	previewv1 "github.com/EsmeAbha/k8s-preview-environments-operator/api/v1alpha1"
)

// Each test starts its own operator and uses its own repo name, so namespaces never clash.

func TestCreateProvisionsEverythingAndBecomesReady(t *testing.T) {
	ciNS := startOperator(t, operatorOpts{})
	env := newEnv(ciNS, "shop-pr-1", "EsmeAbha/create", 1)
	create(t, env)
	ns := NamespaceName(env.Spec.Repo, env.Spec.PRNumber) // pr-1-esmeabha-create

	got := waitPhase(t, env, previewv1.PhaseProvisioning)
	if !strings.Contains(strings.Join(got.Finalizers, ","), Finalizer) {
		t.Errorf("finalizer missing: %v", got.Finalizers)
	}
	st := got.Status
	if st.Namespace != ns || st.URL != "https://"+ns+".preview.example.com" {
		t.Errorf("status namespace/url = %s / %s", st.Namespace, st.URL)
	}
	if st.ObservedGeneration != got.Generation {
		t.Errorf("observedGeneration = %d, generation = %d", st.ObservedGeneration, got.Generation)
	}
	if !st.ExpiresAt.Time.Equal(st.DeployedAt.Add(48 * time.Hour)) {
		t.Errorf("expiresAt = %v, want deployedAt (%v) + 48h default TTL", st.ExpiresAt, st.DeployedAt)
	}
	if c := meta.FindStatusCondition(st.Conditions, previewv1.ConditionAdmitted); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("Admitted condition = %+v", c)
	}

	// The namespace and every child exist, labelled for this owner.
	n := &corev1.Namespace{}
	if err := get(t, types.NamespacedName{Name: ns}, n); err != nil {
		t.Fatal(err)
	}
	if !OwnedBy(n, env) || n.Labels["pod-security.kubernetes.io/enforce"] != "restricted" {
		t.Errorf("namespace labels = %v", n.Labels)
	}
	children := map[string]client.Object{
		QuotaName: &corev1.ResourceQuota{}, LimitRangeName: &corev1.LimitRange{},
		DenyAllPolicyName: &networkingv1.NetworkPolicy{}, AllowIngressPolicyName: &networkingv1.NetworkPolicy{},
		AllowEgressPolicyName: &networkingv1.NetworkPolicy{}, AppName: &appsv1.Deployment{},
	}
	for name, obj := range children {
		if err := get(t, types.NamespacedName{Namespace: ns, Name: name}, obj); err != nil {
			t.Errorf("%T %s: %v", obj, name, err)
		}
	}
	// The Service and Ingress come after the quota stand-in has run, so wait for them.
	ing := &networkingv1.Ingress{}
	eventually(t, timeout, "Service and Ingress", func() (bool, string) {
		if err := get(t, types.NamespacedName{Namespace: ns, Name: AppName}, &corev1.Service{}); err != nil {
			return false, err.Error()
		}
		err := get(t, types.NamespacedName{Namespace: ns, Name: AppName}, ing)
		return err == nil, fmt.Sprint(err)
	})
	if ing.Spec.Rules[0].Host != ns+".preview.example.com" {
		t.Errorf("ingress host = %s", ing.Spec.Rules[0].Host)
	}

	// envtest has no Deployment controller: play its part, then expect Ready.
	before := histogramCount(t)
	markDeploymentAvailable(t, ns)
	got = waitPhase(t, env, previewv1.PhaseReady)
	ready := meta.FindStatusCondition(got.Status.Conditions, previewv1.ConditionReady)
	if ready == nil || ready.Status != metav1.ConditionTrue || ready.ObservedGeneration != got.Generation {
		t.Errorf("Ready condition = %+v", ready)
	}
	if got.Status.ReadyAt == nil {
		t.Error("readyAt not set")
	}
	if histogramCount(t) != before+1 {
		t.Error("preview_provisioning_duration_seconds was not observed once")
	}
	eventually(t, timeout, "a Ready event", func() (bool, string) { return hasEvent(env, "Ready") })
	// And the events really reach the API server (this needs the events.k8s.io RBAC rule).
	eventually(t, timeout, "an Event object in the API", func() (bool, string) {
		list, err := adminSet.EventsV1().Events(env.Namespace).List(context.Background(), metav1.ListOptions{})
		if err != nil {
			return false, err.Error()
		}
		for _, e := range list.Items {
			if e.Regarding.Name == env.Name && e.ReportingController == "preview-env-operator" {
				return true, ""
			}
		}
		return false, fmt.Sprintf("%d events, none for %s", len(list.Items), env.Name)
	})

	// Leader election ran through the hand-written Role: the Lease exists and has a holder.
	lease := &coordinationv1.Lease{}
	if err := get(t, types.NamespacedName{Namespace: operatorNamespace, Name: leaseName}, lease); err != nil {
		t.Fatalf("leader election lease: %v", err)
	}
	if lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity == "" {
		t.Error("lease has no holder")
	}
}

func TestNewSHARollsTheDeployment(t *testing.T) {
	ciNS := startOperator(t, operatorOpts{})
	env := newEnv(ciNS, "shop-pr-2", "EsmeAbha/sha", 2)
	create(t, env)
	ns := NamespaceName(env.Spec.Repo, env.Spec.PRNumber)
	markDeploymentAvailable(t, ns)
	first := waitPhase(t, env, previewv1.PhaseReady)

	update(t, env, func() {
		env.Spec.GitSHA = "bbbbbbb"
		env.Spec.Image = "ghcr.io/esmeabha/shop:sha-bbbbbbb"
	})

	dep := &appsv1.Deployment{}
	eventually(t, timeout, "Deployment to get the new image", func() (bool, string) {
		if err := get(t, types.NamespacedName{Namespace: ns, Name: AppName}, dep); err != nil {
			return false, err.Error()
		}
		img := dep.Spec.Template.Spec.Containers[0].Image
		return img == "ghcr.io/esmeabha/shop:sha-bbbbbbb", img
	})
	if dep.Spec.Template.Annotations[AnnotationGitSHA] != "bbbbbbb" {
		t.Errorf("pod template annotation = %v", dep.Spec.Template.Annotations)
	}
	// The new pod template bumped the Deployment's generation, and nothing has reported it
	// rolled out yet, so the environment is back to Provisioning.
	got := waitPhase(t, env, previewv1.PhaseProvisioning)
	if got.Status.DeployedSHA != "bbbbbbb" || got.Status.ReadyAt != nil {
		t.Errorf("deployedSHA=%s readyAt=%v; want the new SHA and no readyAt yet", got.Status.DeployedSHA, got.Status.ReadyAt)
	}
	if got.Status.DeployedAt.Before(first.Status.DeployedAt) {
		t.Error("a new SHA must restart the TTL clock")
	}

	markDeploymentAvailable(t, ns)
	waitPhase(t, env, previewv1.PhaseReady)
}

func TestDriftIsCorrected(t *testing.T) {
	ciNS := startOperator(t, operatorOpts{})
	env := newEnv(ciNS, "shop-pr-3", "EsmeAbha/drift", 3)
	create(t, env)
	ns := NamespaceName(env.Spec.Repo, env.Spec.PRNumber)
	waitForAllChildren(t, ns)

	// 1. Someone deletes the default-deny NetworkPolicy. It comes back (a new object).
	key := types.NamespacedName{Namespace: ns, Name: DenyAllPolicyName}
	old := &networkingv1.NetworkPolicy{}
	if err := get(t, key, old); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	eventually(t, timeout, "default-deny to be recreated", func() (bool, string) {
		np := &networkingv1.NetworkPolicy{}
		if err := get(t, key, np); err != nil {
			return false, err.Error()
		}
		return np.UID != old.UID, "same UID"
	})

	// 2. Someone opens the ingress policy to every namespace. The operator owns that field
	// (server-side apply), so it is set back.
	allow := &networkingv1.NetworkPolicy{}
	if err := get(t, types.NamespacedName{Namespace: ns, Name: AllowIngressPolicyName}, allow); err != nil {
		t.Fatal(err)
	}
	update(t, allow, func() {
		allow.Spec.Ingress[0].From[0].NamespaceSelector = &metav1.LabelSelector{} // = all namespaces
	})
	eventually(t, timeout, "ingress policy to be restricted again", func() (bool, string) {
		if err := get(t, client.ObjectKeyFromObject(allow), allow); err != nil {
			return false, err.Error()
		}
		sel := allow.Spec.Ingress[0].From[0].NamespaceSelector.MatchLabels
		return sel["kubernetes.io/metadata.name"] == "ingress-nginx", fmt.Sprint(sel)
	})

	// 3. Someone removes the Pod Security label from the namespace. It comes back.
	n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
	update(t, n, func() { delete(n.Labels, "pod-security.kubernetes.io/enforce") })
	eventually(t, timeout, "pod-security label to come back", func() (bool, string) {
		if err := get(t, client.ObjectKeyFromObject(n), n); err != nil {
			return false, err.Error()
		}
		return n.Labels["pod-security.kubernetes.io/enforce"] == "restricted", fmt.Sprint(n.Labels)
	})

	// 4. Someone deletes the Deployment. It comes back.
	dep := &appsv1.Deployment{}
	if err := get(t, types.NamespacedName{Namespace: ns, Name: AppName}, dep); err != nil {
		t.Fatal(err)
	}
	oldUID := dep.UID
	if err := admin.Delete(context.Background(), dep); err != nil {
		t.Fatal(err)
	}
	eventually(t, timeout, "Deployment to be recreated", func() (bool, string) {
		d := &appsv1.Deployment{}
		if err := get(t, types.NamespacedName{Namespace: ns, Name: AppName}, d); err != nil {
			return false, err.Error()
		}
		return d.UID != oldUID, "same UID"
	})
}

// TestDriftNeedsTheWatch is a check on the check. It runs the operator without the
// NetworkPolicy watch and shows that a deleted policy is then NOT recreated. So
// TestDriftIsCorrected passes because of the watch, not because of a lucky requeue.
func TestDriftNeedsTheWatch(t *testing.T) {
	var withoutPolicies []client.Object
	for _, obj := range childTypes() {
		if _, isPolicy := obj.(*networkingv1.NetworkPolicy); !isPolicy {
			withoutPolicies = append(withoutPolicies, obj)
		}
	}
	ciNS := startOperator(t, operatorOpts{watched: withoutPolicies})
	env := newEnv(ciNS, "shop-pr-4", "EsmeAbha/nowatch", 4)
	create(t, env)
	ns := NamespaceName(env.Spec.Repo, env.Spec.PRNumber)
	waitForAllChildren(t, ns)
	time.Sleep(2 * time.Second) // let the quota stand-in's status write and its reconcile settle

	key := types.NamespacedName{Namespace: ns, Name: DenyAllPolicyName}
	np := &networkingv1.NetworkPolicy{}
	if err := get(t, key, np); err != nil {
		t.Fatal(err)
	}
	if err := admin.Delete(context.Background(), np); err != nil {
		t.Fatal(err)
	}
	time.Sleep(4 * time.Second)
	if err := get(t, key, &networkingv1.NetworkPolicy{}); !apierrors.IsNotFound(err) {
		t.Fatalf("policy came back without the watch (err=%v): the drift test would not prove anything", err)
	}
}

func TestTTLExpiryUsesRequeueAfter(t *testing.T) {
	clk := &offsetClock{}
	ciNS := startOperator(t, operatorOpts{clock: clk})
	env := newEnv(ciNS, "shop-pr-5", "EsmeAbha/ttl", 5)
	env.Spec.TTL = &metav1.Duration{Duration: time.Hour}
	create(t, env)
	ns := NamespaceName(env.Spec.Repo, env.Spec.PRNumber)
	got := waitPhase(t, env, previewv1.PhaseProvisioning)
	expiresAt := got.Status.ExpiresAt.Time

	// Move the operator's clock to 3 seconds before expiry, then poke one reconcile so it
	// computes RequeueAfter ~= 3s. After that the test changes nothing: only the requeue
	// timer can make the environment expire.
	clk.set(time.Until(expiresAt) - 3*time.Second)
	update(t, env, func() {
		if env.Annotations == nil {
			env.Annotations = map[string]string{}
		}
		env.Annotations["test/poke"] = "1"
	})
	poked := time.Now()
	time.Sleep(time.Second)
	if p := waitPhaseNow(t, env); p == previewv1.PhaseExpired {
		t.Fatal("expired too early")
	}
	got = waitPhase(t, env, previewv1.PhaseExpired)
	t.Logf("expired %.1fs after the poke (expected about 3s)", time.Since(poked).Seconds())

	if c := meta.FindStatusCondition(got.Status.Conditions, previewv1.ConditionReady); c == nil || c.Reason != "Expired" {
		t.Errorf("Ready condition = %+v, want reason Expired", c)
	}
	eventually(t, timeout, "namespace to be deleted", func() (bool, string) {
		err := get(t, types.NamespacedName{Name: ns}, &corev1.Namespace{})
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
	eventually(t, timeout, "an Expired event", func() (bool, string) { return hasEvent(env, "Expired") })

	// A new push brings it back, with a fresh TTL.
	update(t, env, func() {
		env.Spec.GitSHA = "ccccccc"
		env.Spec.Image = "ghcr.io/esmeabha/shop:sha-ccccccc"
	})
	got = waitPhase(t, env, previewv1.PhaseProvisioning)
	if !got.Status.ExpiresAt.After(expiresAt) {
		t.Errorf("expiresAt %v should be later than the old %v", got.Status.ExpiresAt, expiresAt)
	}
	if err := get(t, types.NamespacedName{Name: ns}, &corev1.Namespace{}); err != nil {
		t.Errorf("namespace not recreated: %v", err)
	}
}

func TestQuotaExceeded(t *testing.T) {
	ciNS := startOperator(t, operatorOpts{max: 1})
	a := newEnv(ciNS, "a-first", "EsmeAbha/quota-a", 6)
	create(t, a)
	waitPhase(t, a, previewv1.PhaseProvisioning)

	b := newEnv(ciNS, "b-second", "EsmeAbha/quota-b", 7)
	create(t, b)
	got := waitPhase(t, b, previewv1.PhasePending)
	c := meta.FindStatusCondition(got.Status.Conditions, previewv1.ConditionAdmitted)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != "QuotaExceeded" {
		t.Fatalf("Admitted condition = %+v, want False/QuotaExceeded", c)
	}
	if !strings.Contains(c.Message, "limit of 1") {
		t.Errorf("message should name the limit: %q", c.Message)
	}
	nsB := NamespaceName(b.Spec.Repo, b.Spec.PRNumber)
	if err := get(t, types.NamespacedName{Name: nsB}, &corev1.Namespace{}); !apierrors.IsNotFound(err) {
		t.Errorf("a Pending environment must not get a namespace (err=%v)", err)
	}
	eventually(t, timeout, "a Pending warning event", func() (bool, string) { return hasEvent(b, "Pending") })

	// Free the slot: the waiting environment starts.
	if err := admin.Delete(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	waitPhase(t, b, previewv1.PhaseProvisioning)
	if err := get(t, types.NamespacedName{Name: nsB}, &corev1.Namespace{}); err != nil {
		t.Errorf("namespace for b: %v", err)
	}
}

func TestPRClosedDeletesEverything(t *testing.T) {
	ciNS := startOperator(t, operatorOpts{})
	env := newEnv(ciNS, "shop-pr-8", "EsmeAbha/closed", 8)
	create(t, env)
	ns := NamespaceName(env.Spec.Repo, env.Spec.PRNumber)
	waitPhase(t, env, previewv1.PhaseProvisioning)

	update(t, env, func() { env.Spec.PROpen = false })
	eventually(t, timeout, "PreviewEnvironment to be gone", func() (bool, string) {
		err := get(t, client.ObjectKeyFromObject(env), &previewv1.PreviewEnvironment{})
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
	if err := get(t, types.NamespacedName{Name: ns}, &corev1.Namespace{}); !apierrors.IsNotFound(err) {
		t.Errorf("namespace should be gone before the finalizer is removed (err=%v)", err)
	}
	for _, reason := range []string{"PRClosed", "Deleting", "CleanedUp"} {
		eventually(t, timeout, "a "+reason+" event", func() (bool, string) { return hasEvent(env, reason) })
	}
}

func TestFinalizerWaitsForTheNamespace(t *testing.T) {
	ciNS := startOperator(t, operatorOpts{})
	env := newEnv(ciNS, "shop-pr-9", "EsmeAbha/finalizer", 9)
	create(t, env)
	ns := NamespaceName(env.Spec.Repo, env.Spec.PRNumber)
	waitPhase(t, env, previewv1.PhaseProvisioning)

	// Hold the namespace in Terminating, as a namespace with slow-to-delete contents would be.
	pauseNamespaceController.Store(true)
	if err := admin.Delete(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	got := waitPhase(t, env, previewv1.PhaseDeleting)
	if len(got.Finalizers) == 0 {
		t.Fatal("finalizer removed while the namespace still exists")
	}
	n := &corev1.Namespace{}
	if err := get(t, types.NamespacedName{Name: ns}, n); err != nil || n.DeletionTimestamp == nil {
		t.Fatalf("namespace should exist and be terminating (err=%v)", err)
	}
	time.Sleep(time.Second)
	if err := get(t, client.ObjectKeyFromObject(env), &previewv1.PreviewEnvironment{}); err != nil {
		t.Fatalf("PreviewEnvironment disappeared before its namespace: %v", err)
	}

	pauseNamespaceController.Store(false)
	eventually(t, timeout, "PreviewEnvironment to be gone once the namespace is", func() (bool, string) {
		err := get(t, client.ObjectKeyFromObject(env), &previewv1.PreviewEnvironment{})
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
}

func TestNamespaceThatIsNotOursIsNeverTouched(t *testing.T) {
	ciNS := startOperator(t, operatorOpts{})
	// A unique repo name: the foreign namespace is never deleted (no namespace controller
	// touches it), so a rerun with -count must not reuse it.
	env := newEnv(ciNS, "shop-pr-10", fmt.Sprintf("EsmeAbha/conflict-%d", time.Now().UnixNano()%1e6), 10)
	ns := NamespaceName(env.Spec.Repo, env.Spec.PRNumber)
	create(t, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Labels: map[string]string{"team": "someone-else"}}})
	create(t, env)

	got := waitPhase(t, env, previewv1.PhaseFailed)
	if c := meta.FindStatusCondition(got.Status.Conditions, previewv1.ConditionReady); c == nil || c.Reason != "NamespaceConflict" {
		t.Errorf("Ready condition = %+v, want NamespaceConflict", c)
	}
	if err := admin.Delete(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	eventually(t, timeout, "PreviewEnvironment to be gone", func() (bool, string) {
		err := get(t, client.ObjectKeyFromObject(env), &previewv1.PreviewEnvironment{})
		return apierrors.IsNotFound(err), fmt.Sprint(err)
	})
	n := &corev1.Namespace{}
	if err := get(t, types.NamespacedName{Name: ns}, n); err != nil || n.DeletionTimestamp != nil {
		t.Fatalf("someone else's namespace was deleted (err=%v)", err)
	}
	if n.Labels[LabelManagedBy] != "" {
		t.Errorf("someone else's namespace was labelled: %v", n.Labels)
	}
}

func TestOperatorRBACIsEnforced(t *testing.T) {
	if testEnv == nil {
		t.Skip("envtest assets not available")
	}
	c, err := client.New(operatorCfg, client.Options{Scheme: testScheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := c.List(ctx, &previewv1.PreviewEnvironmentList{}); err != nil {
		t.Errorf("operator should be able to list PreviewEnvironments: %v", err)
	}
	// If RBAC were not enforced, every other integration test would prove nothing about
	// the generated ClusterRole. Secrets are a good canary: the operator must never read them.
	if err := c.List(ctx, &corev1.SecretList{}); !apierrors.IsForbidden(err) {
		t.Errorf("listing Secrets as the operator: err=%v, want Forbidden", err)
	}
	if err := c.Delete(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "default"}}); !apierrors.IsForbidden(err) {
		t.Errorf("deleting a Deployment as the operator: err=%v, want Forbidden", err)
	}
}

// ---- helpers used only here ----

func waitForAllChildren(t *testing.T, ns string) {
	t.Helper()
	eventually(t, timeout, "all children", func() (bool, string) {
		for _, key := range []struct {
			name string
			obj  client.Object
		}{
			{DenyAllPolicyName, &networkingv1.NetworkPolicy{}}, {AllowIngressPolicyName, &networkingv1.NetworkPolicy{}},
			{AppName, &appsv1.Deployment{}}, {AppName, &corev1.Service{}}, {AppName, &networkingv1.Ingress{}},
		} {
			if err := get(t, types.NamespacedName{Namespace: ns, Name: key.name}, key.obj); err != nil {
				return false, fmt.Sprintf("%T %s: %v", key.obj, key.name, err)
			}
		}
		return true, ""
	})
}

func waitPhaseNow(t *testing.T, env *previewv1.PreviewEnvironment) previewv1.Phase {
	t.Helper()
	got := &previewv1.PreviewEnvironment{}
	if err := get(t, client.ObjectKeyFromObject(env), got); err != nil {
		t.Fatal(err)
	}
	return got.Status.Phase
}

func histogramCount(t *testing.T) uint64 {
	t.Helper()
	m := &dto.Metric{}
	if err := provisioningSeconds.Write(m); err != nil {
		t.Fatal(err)
	}
	return m.GetHistogram().GetSampleCount()
}

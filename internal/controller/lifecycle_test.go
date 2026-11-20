package controller

import (
	"fmt"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	previewv1 "github.com/EsmeAbha/k8s-preview-environments-operator/api/v1alpha1"
)

var t0 = time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)

func TestStartTTL(t *testing.T) {
	var st previewv1.PreviewEnvironmentStatus

	if !StartTTL(&st, "aaaaaaa", t0.Add(500*time.Millisecond)) {
		t.Fatal("first SHA should start the TTL")
	}
	if !st.DeployedAt.Time.Equal(t0) {
		t.Errorf("DeployedAt = %v, want %v (cut to whole seconds)", st.DeployedAt.Time, t0)
	}

	if StartTTL(&st, "aaaaaaa", t0.Add(time.Hour)) {
		t.Error("the same SHA must not restart the TTL")
	}

	ready := metav1.NewTime(t0.Add(time.Minute))
	st.ReadyAt = &ready
	if !StartTTL(&st, "bbbbbbb", t0.Add(2*time.Hour)) {
		t.Fatal("a new SHA should restart the TTL")
	}
	if !st.DeployedAt.Time.Equal(t0.Add(2*time.Hour)) || st.DeployedSHA != "bbbbbbb" {
		t.Errorf("after new SHA: DeployedAt=%v DeployedSHA=%s", st.DeployedAt, st.DeployedSHA)
	}
	if st.ReadyAt != nil {
		t.Error("a new SHA must clear ReadyAt: it hasn't been seen serving yet")
	}
}

func TestExpiryAndRequeue(t *testing.T) {
	exp := ExpiresAt(t0, 48*time.Hour)
	if !exp.Equal(t0.Add(48 * time.Hour)) {
		t.Fatalf("ExpiresAt = %v", exp)
	}
	cases := []struct {
		now     time.Time
		expired bool
		requeue time.Duration
	}{
		{t0, false, 48 * time.Hour},
		{exp.Add(-time.Second), false, time.Second},
		{exp, true, 0}, // expiry is inclusive: at the instant, it is expired
		{exp.Add(time.Hour), true, 0},
	}
	for _, c := range cases {
		if got := IsExpired(c.now, exp); got != c.expired {
			t.Errorf("IsExpired(%v) = %v, want %v", c.now, got, c.expired)
		}
		if got := RequeueAfter(c.now, exp); got != c.requeue {
			t.Errorf("RequeueAfter(%v) = %v, want %v", c.now, got, c.requeue)
		}
	}
}

func TestDefaults(t *testing.T) {
	env := &previewv1.PreviewEnvironment{}
	if ttlOf(env) != 48*time.Hour || portOf(env) != 8080 {
		t.Errorf("defaults: ttl=%v port=%d", ttlOf(env), portOf(env))
	}
}

// mkEnv makes an active environment created at t0+age.
func mkEnv(name string, age time.Duration) previewv1.PreviewEnvironment {
	return previewv1.PreviewEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "previews", CreationTimestamp: metav1.NewTime(t0.Add(age))},
		Spec:       previewv1.PreviewEnvironmentSpec{GitSHA: "aaaaaaa", PROpen: true},
	}
}

func admittedNames(all []previewv1.PreviewEnvironment, max int, now time.Time) []string {
	var out []string
	for i := range all {
		if Admitted(&all[i], all, max, now) {
			out = append(out, all[i].Name)
		}
	}
	return out
}

func TestAdmittedOldestFirst(t *testing.T) {
	all := []previewv1.PreviewEnvironment{mkEnv("c", 3*time.Minute), mkEnv("a", time.Minute), mkEnv("b", 2*time.Minute)}
	got := fmt.Sprint(admittedNames(all, 2, t0))
	if got != "[a b]" {
		t.Errorf("max=2 admitted %s, want [a b] (the two oldest)", got)
	}
	if got := fmt.Sprint(admittedNames(all, 0, t0)); got != "[c a b]" {
		t.Errorf("max=0 (no limit) admitted %s, want all", got)
	}
}

func TestAdmittedTieBreakIsDeterministic(t *testing.T) {
	// Same creation second: name decides, so every reconcile reaches the same answer.
	all := []previewv1.PreviewEnvironment{mkEnv("zeta", 0), mkEnv("alpha", 0)}
	if got := fmt.Sprint(admittedNames(all, 1, t0)); got != "[alpha]" {
		t.Errorf("admitted %s, want [alpha]", got)
	}
}

func TestEnvironmentsThatDontHoldASlot(t *testing.T) {
	now := t0.Add(time.Hour)

	deleting := mkEnv("deleting", 0)
	deleting.DeletionTimestamp = ptr.To(metav1.NewTime(now))

	closed := mkEnv("closed", time.Second)
	closed.Spec.PROpen = false

	expired := mkEnv("expired", 2*time.Second)
	expired.Status.DeployedSHA = "aaaaaaa"
	expired.Status.ExpiresAt = ptr.To(metav1.NewTime(now.Add(-time.Minute)))

	// Expired but a new SHA was pushed: it is coming back, so it competes again.
	revived := mkEnv("revived", 3*time.Second)
	revived.Spec.GitSHA = "bbbbbbb"
	revived.Status.DeployedSHA = "aaaaaaa"
	revived.Status.ExpiresAt = ptr.To(metav1.NewTime(now.Add(-time.Minute)))

	fresh := mkEnv("fresh", 4*time.Second)

	all := []previewv1.PreviewEnvironment{deleting, closed, expired, revived, fresh}
	if got := fmt.Sprint(admittedNames(all, 2, now)); got != "[revived fresh]" {
		t.Errorf("admitted %s, want [revived fresh]: deleting, closed and expired ones free their slot", got)
	}
}

func TestNewEnvironmentNeverDisplacesARunningOne(t *testing.T) {
	all := []previewv1.PreviewEnvironment{mkEnv("a", 0), mkEnv("b", time.Minute)}
	before := fmt.Sprint(admittedNames(all, 2, t0))
	all = append(all, mkEnv("c", 2*time.Minute))
	after := fmt.Sprint(admittedNames(all, 2, t0))
	if before != "[a b]" || after != "[a b]" {
		t.Errorf("before=%s after=%s; adding a newer environment must not change who runs", before, after)
	}
}

func deployment(gen, observed int64, replicas, updated, available, total int32) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Generation: gen},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To(replicas)},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: observed, Replicas: total,
			UpdatedReplicas: updated, AvailableReplicas: available,
		},
	}
}

func TestDeploymentRollout(t *testing.T) {
	stuck := deployment(2, 2, 1, 0, 0, 1)
	stuck.Status.Conditions = []appsv1.DeploymentCondition{{
		Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse,
		Reason: "ProgressDeadlineExceeded", Message: "ReplicaSet has timed out progressing.",
	}}
	cases := []struct {
		name          string
		dep           *appsv1.Deployment
		ready, failed bool
	}{
		{"not created yet", nil, false, false},
		{"new spec not observed", deployment(2, 1, 1, 1, 1, 1), false, false},
		{"not updated", deployment(2, 2, 1, 0, 0, 1), false, false},
		{"old replica still running", deployment(2, 2, 1, 1, 1, 2), false, false},
		{"updated but not available", deployment(2, 2, 1, 1, 0, 1), false, false},
		{"rolled out", deployment(2, 2, 1, 1, 1, 1), true, false},
		{"progress deadline exceeded", stuck, false, true},
	}
	for _, c := range cases {
		got := DeploymentRollout(c.dep)
		if got.Ready != c.ready || got.Failed != c.failed {
			t.Errorf("%s: got %+v, want ready=%v failed=%v", c.name, got, c.ready, c.failed)
		}
		if got.Message == "" {
			t.Errorf("%s: empty message; status conditions need a human-readable reason", c.name)
		}
	}
}

func TestPresets(t *testing.T) {
	small, large := PresetFor(previewv1.SizeSmall), PresetFor(previewv1.SizeLarge)
	limitsCPU := func(p Preset) resource.Quantity { return p.Quota[corev1.ResourceLimitsCPU] }
	empty := PresetFor("")
	if empty.Quota.Pods().Value() != small.Quota.Pods().Value() {
		t.Error("empty size should mean small")
	}
	if l := limitsCPU(small); l.Cmp(limitsCPU(large)) >= 0 {
		t.Error("large should allow more CPU than small")
	}
	for _, size := range []previewv1.Size{previewv1.SizeSmall, previewv1.SizeMedium, previewv1.SizeLarge} {
		p := PresetFor(size)
		if lb := p.Quota[corev1.ResourceServicesLoadBalancers]; !lb.IsZero() {
			t.Errorf("%s: LoadBalancers must be 0, got %s", size, lb.String())
		}
		// One container at its limit must fit inside the namespace quota.
		if p.Container.Limits.Cpu().Cmp(limitsCPU(p)) > 0 {
			t.Errorf("%s: container CPU limit is above the namespace quota", size)
		}
	}
}

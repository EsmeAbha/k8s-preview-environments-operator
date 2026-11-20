package controller

import (
	"fmt"
	"sort"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	previewv1 "github.com/EsmeAbha/k8s-preview-environments-operator/api/v1alpha1"
)

// This file holds the decisions the reconciler makes, as pure functions with no API calls,
// so each one can be unit-tested on its own.

// Defaults for fields the API server normally fills in. They matter when the operator is
// handed an object that skipped defaulting (unit tests, or an older CRD).
const (
	DefaultTTL           = 48 * time.Hour
	DefaultContainerPort = int32(8080)
)

func ttlOf(env *previewv1.PreviewEnvironment) time.Duration {
	if env.Spec.TTL == nil || env.Spec.TTL.Duration <= 0 {
		return DefaultTTL
	}
	return env.Spec.TTL.Duration
}

func portOf(env *previewv1.PreviewEnvironment) int32 {
	if env.Spec.ContainerPort == 0 {
		return DefaultContainerPort
	}
	return env.Spec.ContainerPort
}

// StartTTL restarts the TTL clock when the spec has a SHA the operator hasn't seen yet.
// It returns true when it did. The time is cut to whole seconds because that is all
// metav1.Time keeps when it is saved; this way the in-memory and stored values agree.
func StartTTL(status *previewv1.PreviewEnvironmentStatus, sha string, now time.Time) bool {
	if status.DeployedSHA == sha && status.DeployedAt != nil {
		return false
	}
	t := metav1.NewTime(now.Truncate(time.Second))
	status.DeployedSHA = sha
	status.DeployedAt = &t
	status.ReadyAt = nil // the new SHA hasn't been seen serving yet
	return true
}

// ExpiresAt is when an environment deployed at deployedAt should be removed.
func ExpiresAt(deployedAt time.Time, ttl time.Duration) time.Time {
	return deployedAt.Add(ttl)
}

// IsExpired is true from the expiry instant onwards.
func IsExpired(now, expiresAt time.Time) bool {
	return !now.Before(expiresAt)
}

// RequeueAfter is how long to wait before the next reconcile is needed to expire the
// environment. Returning this from Reconcile means the operator wakes up once, at expiry,
// instead of polling every environment on a timer.
func RequeueAfter(now, expiresAt time.Time) time.Duration {
	if d := expiresAt.Sub(now); d > 0 {
		return d
	}
	return 0
}

// holdsSlot reports whether env counts against the cluster-wide limit. Environments that are
// being deleted, are for a closed PR, or have expired (with no new SHA waiting) don't.
func holdsSlot(env *previewv1.PreviewEnvironment, now time.Time) bool {
	if env.DeletionTimestamp != nil || !env.Spec.PROpen {
		return false
	}
	st := env.Status
	newSHA := st.DeployedSHA != env.Spec.GitSHA
	if !newSHA && st.ExpiresAt != nil && IsExpired(now, st.ExpiresAt.Time) {
		return false
	}
	return true
}

// Admitted decides whether env may run while at most max environments run at once
// (max <= 0 means no limit).
//
// The rule is "the oldest max active environments run". It depends only on creation
// timestamps, which never change, and not on anything the operator wrote earlier. So it
// can't be fooled by a cache that hasn't yet seen the operator's last status write, and two
// environments can't both take the last slot. Ties on the timestamp (it has one-second
// resolution) are broken by namespace/name.
func Admitted(env *previewv1.PreviewEnvironment, all []previewv1.PreviewEnvironment, max int, now time.Time) bool {
	if max <= 0 {
		return true
	}
	active := make([]*previewv1.PreviewEnvironment, 0, len(all))
	for i := range all {
		if holdsSlot(&all[i], now) {
			active = append(active, &all[i])
		}
	}
	sort.Slice(active, func(i, j int) bool {
		a, b := active[i], active[j]
		if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
			return a.CreationTimestamp.Before(&b.CreationTimestamp)
		}
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		return a.Name < b.Name
	})
	for i := 0; i < len(active) && i < max; i++ {
		if active[i].Namespace == env.Namespace && active[i].Name == env.Name {
			return true
		}
	}
	return false
}

// RolloutState summarises a Deployment the way `kubectl rollout status` does.
type RolloutState struct {
	Ready   bool
	Failed  bool
	Message string
}

// DeploymentRollout reports whether the Deployment's current spec is fully rolled out and
// available. A nil Deployment (not in the cache yet) is still provisioning.
//
// envtest runs no kube-controller-manager and no kubelet, so in integration tests a
// Deployment's status never changes on its own. The tests write the status this function
// looks for, which is exactly what the Deployment controller would write.
func DeploymentRollout(dep *appsv1.Deployment) RolloutState {
	if dep == nil {
		return RolloutState{Message: "waiting for the Deployment to be created"}
	}
	for _, c := range dep.Status.Conditions {
		if c.Type == appsv1.DeploymentProgressing && c.Status == corev1.ConditionFalse &&
			c.Reason == "ProgressDeadlineExceeded" {
			return RolloutState{Failed: true, Message: "rollout stuck: " + c.Message}
		}
	}
	if dep.Status.ObservedGeneration < dep.Generation {
		return RolloutState{Message: "waiting for the Deployment controller to see the new spec"}
	}
	want := int32(1)
	if dep.Spec.Replicas != nil {
		want = *dep.Spec.Replicas
	}
	st := dep.Status
	switch {
	case st.UpdatedReplicas < want:
		return RolloutState{Message: fmt.Sprintf("%d of %d replicas updated", st.UpdatedReplicas, want)}
	case st.Replicas > st.UpdatedReplicas:
		return RolloutState{Message: fmt.Sprintf("%d old replicas still terminating", st.Replicas-st.UpdatedReplicas)}
	case st.AvailableReplicas < st.UpdatedReplicas:
		return RolloutState{Message: fmt.Sprintf("%d of %d updated replicas available", st.AvailableReplicas, st.UpdatedReplicas)}
	}
	return RolloutState{Ready: true, Message: "current SHA is serving"}
}

// Preset is what a Size means in resources.
type Preset struct {
	Quota     corev1.ResourceList         // ResourceQuota for the whole namespace
	Container corev1.ResourceRequirements // the app container, also the LimitRange default
}

// PresetFor returns the resources for a size. Unknown or empty sizes get "small".
func PresetFor(size previewv1.Size) Preset {
	q := resource.MustParse
	mk := func(reqCPU, reqMem, limCPU, limMem, quotaCPU, quotaMem, pods string) Preset {
		return Preset{
			Quota: corev1.ResourceList{
				corev1.ResourceRequestsCPU:    q(quotaCPU),
				corev1.ResourceRequestsMemory: q(quotaMem),
				corev1.ResourceLimitsCPU:      q(quotaCPU),
				corev1.ResourceLimitsMemory:   q(quotaMem),
				corev1.ResourcePods:           q(pods),
				// Preview environments get no LoadBalancers or NodePorts: traffic comes
				// through the shared Ingress, and each LoadBalancer costs money.
				corev1.ResourceServicesLoadBalancers:  q("0"),
				corev1.ResourceServicesNodePorts:      q("0"),
				corev1.ResourcePersistentVolumeClaims: q("0"),
			},
			Container: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: q(reqCPU), corev1.ResourceMemory: q(reqMem)},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: q(limCPU), corev1.ResourceMemory: q(limMem)},
			},
		}
	}
	switch size {
	case previewv1.SizeMedium:
		return mk("250m", "256Mi", "1", "1Gi", "4", "4Gi", "10")
	case previewv1.SizeLarge:
		return mk("500m", "512Mi", "2", "2Gi", "8", "8Gi", "20")
	default:
		return mk("100m", "128Mi", "500m", "512Mi", "2", "2Gi", "5")
	}
}

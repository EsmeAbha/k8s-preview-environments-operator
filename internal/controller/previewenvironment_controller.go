// Package controller reconciles PreviewEnvironment objects into a namespace per pull request.
package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	previewv1 "github.com/EsmeAbha/k8s-preview-environments-operator/api/v1alpha1"
)

// How long to wait before looking again in the few cases no watch event will wake us up.
const (
	requeuePending     = 30 * time.Second // default wait for a free slot under the limit
	requeueTerminating = 5 * time.Second  // an old namespace with this name is still being deleted
	requeueConflict    = 5 * time.Minute  // the namespace name belongs to someone else
	requeueCleanup     = 10 * time.Second // fallback while waiting for our namespace to go away
)

var (
	errNamespaceTaken       = errors.New("namespace exists and is not managed by this PreviewEnvironment")
	errNamespaceTerminating = errors.New("namespace is still terminating")
)

// The RBAC the operator needs, and no more. controller-gen turns these markers into
// config/rbac/role.yaml, and hack/rbac_test.go fails if any rule uses a wildcard.
// There is deliberately no access to Secrets, Pods, or delete on anything except namespaces
// (deleting the namespace deletes everything in it) and PreviewEnvironments (PR closed).
//
// +kubebuilder:rbac:groups=preview.esmeabha.dev,resources=previewenvironments,verbs=get;list;watch;update;delete
// +kubebuilder:rbac:groups=preview.esmeabha.dev,resources=previewenvironments/status,verbs=update
// +kubebuilder:rbac:groups=preview.esmeabha.dev,resources=previewenvironments/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups="",resources=resourcequotas;limitranges;services,verbs=list;watch;create;patch
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=list;watch;create;patch
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies;ingresses,verbs=list;watch;create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// PreviewEnvironmentReconciler turns a PreviewEnvironment into a running preview.
type PreviewEnvironmentReconciler struct {
	// Client reads from the manager's cache and writes to the API server.
	client.Client
	// APIReader reads straight from the API server. It is used where a stale or filtered
	// cache could lead to a wrong decision: the PreviewEnvironment itself, namespace
	// ownership, and re-reading after a status conflict.
	APIReader client.Reader
	Recorder  events.EventRecorder
	Clock     clock.PassiveClock
	Config    Config
	// PendingRequeue is how often a Pending environment checks for a free slot.
	// Zero means 30s. Tests set it lower.
	PendingRequeue time.Duration
}

// childTypes are the kinds the operator creates inside a preview namespace. Watching them
// is what makes drift correction immediate: delete the NetworkPolicy and the delete event
// queues a reconcile of its owner, which applies it again.
func childTypes() []client.Object {
	return []client.Object{
		&corev1.Namespace{},
		&corev1.ResourceQuota{},
		&corev1.LimitRange{},
		&networkingv1.NetworkPolicy{},
		&appsv1.Deployment{},
		&corev1.Service{},
		&networkingv1.Ingress{},
	}
}

// CacheOptions limits the manager's cache to objects this operator created. Without it the
// operator would hold every Deployment, Service and Namespace in the cluster in memory.
func CacheOptions() cache.Options {
	managed := labels.SelectorFromSet(labels.Set{LabelManagedBy: ManagedByValue})
	byObject := map[client.Object]cache.ByObject{}
	for _, obj := range childTypes() {
		byObject[obj] = cache.ByObject{Label: managed}
	}
	return cache.Options{ByObject: byObject}
}

// SetupWithManager registers the controller and its watches.
func (r *PreviewEnvironmentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return r.setup(mgr, childTypes(), controller.Options{})
}

// setup is SetupWithManager with the watched child types as a parameter. Tests use it to
// prove that the drift test depends on the watches (see TestDriftNeedsTheWatch).
func (r *PreviewEnvironmentReconciler) setup(mgr ctrl.Manager, watched []client.Object, opts controller.Options) error {
	if r.Clock == nil {
		r.Clock = clock.RealClock{}
	}
	b := ctrl.NewControllerManagedBy(mgr).
		For(&previewv1.PreviewEnvironment{}).
		Named("previewenvironment").
		WithOptions(opts)
	// Owner references can't point across namespaces, so Owns() won't work here.
	// The owner labels do the same job: map a child event to its PreviewEnvironment.
	mapToOwner := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []ctrl.Request {
		return OwnerRequest(obj)
	})
	for _, obj := range watched {
		b = b.Watches(obj, mapToOwner)
	}
	return b.Complete(r)
}

// Reconcile moves one PreviewEnvironment towards its desired state. It is safe to run any
// number of times: every step either checks before acting or is an idempotent apply.
func (r *PreviewEnvironmentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// Read the PreviewEnvironment from the API server, not the cache. Its status holds
	// timestamps the operator wrote itself and then acts on (when the TTL started, when it
	// became ready). A cache that hasn't caught up with the last status write would make
	// this reconcile repeat a transition: a second "Ready", a second histogram sample.
	// It is one GET per reconcile; children are still read from the cache.
	env := &previewv1.PreviewEnvironment{}
	if err := r.APIReader.Get(ctx, req.NamespacedName, env); err != nil {
		// Not found means it was deleted and the finalizer already ran. Nothing to do.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	nsName := NamespaceName(env.Spec.Repo, env.Spec.PRNumber)

	if !env.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, env, nsName)
	}

	// Add the finalizer before creating anything, so nothing can be created that the
	// operator would not get a chance to clean up. Then stop: the update event brings us
	// straight back. Carrying on would race that event, and the next reconcile would run
	// on a cache that has the finalizer but not yet the status written below.
	if controllerutil.AddFinalizer(env, Finalizer) {
		return ctrl.Result{}, r.Update(ctx, env)
	}

	// The PR was closed or merged. Deleting the object starts the same cleanup as
	// `kubectl delete`, so there is only one cleanup path to get right.
	if !env.Spec.PROpen {
		log.Info("pull request closed, deleting preview environment")
		r.event(env, corev1.EventTypeNormal, "PRClosed", "Delete", "pull request closed, deleting environment")
		return ctrl.Result{}, client.IgnoreNotFound(r.Delete(ctx, env))
	}

	// Work on a copy of the status and write it once at the end, only if it changed.
	before := env.Status.DeepCopy()
	now := r.Clock.Now()
	st := &env.Status
	st.ObservedGeneration = env.Generation
	st.Namespace = nsName
	st.URL = URL(nsName, r.Config)
	if StartTTL(st, env.Spec.GitSHA, now) {
		r.event(env, corev1.EventTypeNormal, "NewSHA", "Deploy", "deploying %s", env.Spec.GitSHA)
	}
	expiresAt := ExpiresAt(st.DeployedAt.Time, ttlOf(env))
	st.ExpiresAt = &metav1.Time{Time: expiresAt}

	result, err := r.reconcileActive(ctx, env, nsName, now, expiresAt)

	if before.Phase != st.Phase {
		r.phaseEvent(env)
	}
	if serr := r.writeStatus(ctx, env, before); serr != nil {
		return ctrl.Result{}, errors.Join(err, serr)
	}
	return result, err
}

// reconcileActive handles an environment that is not being deleted. It only changes
// env.Status in memory; Reconcile writes it.
func (r *PreviewEnvironmentReconciler) reconcileActive(ctx context.Context, env *previewv1.PreviewEnvironment, nsName string, now, expiresAt time.Time) (ctrl.Result, error) {
	// 1. TTL. Once expired, the namespace goes and the object stays as a record. No requeue:
	// the next thing that can change the outcome is a new SHA, and that is a spec update,
	// which triggers a reconcile through the watch on PreviewEnvironments.
	if IsExpired(now, expiresAt) {
		if _, err := r.deleteNamespace(ctx, env, nsName); err != nil {
			return ctrl.Result{}, err
		}
		r.setPhase(env, previewv1.PhaseExpired, metav1.ConditionFalse, "Expired",
			fmt.Sprintf("TTL of %s passed; push a new commit to bring it back", ttlOf(env)))
		return ctrl.Result{}, nil
	}

	// 2. Cluster-wide limit. The list comes from the cache, so it costs no API call.
	var all previewv1.PreviewEnvironmentList
	if err := r.List(ctx, &all); err != nil {
		return ctrl.Result{}, err
	}
	if !Admitted(env, all.Items, r.Config.MaxEnvironments, now) {
		r.setCondition(env, previewv1.ConditionAdmitted, metav1.ConditionFalse, "QuotaExceeded",
			fmt.Sprintf("the cluster limit of %d preview environments is reached; waiting for a free slot", r.Config.MaxEnvironments))
		r.setPhase(env, previewv1.PhasePending, metav1.ConditionFalse, "QuotaExceeded", "waiting for a free slot")
		// Another environment going away doesn't touch this object, so no event will wake
		// us up. Check again shortly, but never sleep past the expiry.
		wait := r.PendingRequeue
		if wait <= 0 {
			wait = requeuePending
		}
		return ctrl.Result{RequeueAfter: min(wait, RequeueAfter(now, expiresAt))}, nil
	}
	r.setCondition(env, previewv1.ConditionAdmitted, metav1.ConditionTrue, "Admitted", "within the cluster limit")

	// 3. Namespace.
	switch err := r.ensureNamespace(ctx, env, nsName); {
	case errors.Is(err, errNamespaceTaken):
		r.setPhase(env, previewv1.PhaseFailed, metav1.ConditionFalse, "NamespaceConflict",
			fmt.Sprintf("namespace %q already exists and is not managed by this PreviewEnvironment", nsName))
		return ctrl.Result{RequeueAfter: requeueConflict}, nil
	case errors.Is(err, errNamespaceTerminating):
		r.setPhase(env, previewv1.PhaseProvisioning, metav1.ConditionFalse, "NamespaceTerminating",
			"waiting for the previous namespace with this name to finish deleting")
		return ctrl.Result{RequeueAfter: requeueTerminating}, nil
	case err != nil:
		return ctrl.Result{}, err
	}

	// 4. Everything inside the namespace, with server-side apply.
	for _, obj := range DesiredChildren(env, nsName, r.Config) {
		if err := r.Apply(ctx, obj, client.FieldOwner(FieldOwner), client.ForceOwnership); err != nil {
			// Usually transient (for example, the ResourceQuota admission plugin rejects new
			// Services until the quota controller has filled in the quota's status), so this
			// is Provisioning, not Failed. Returning the error retries with backoff.
			r.setPhase(env, previewv1.PhaseProvisioning, metav1.ConditionFalse, "ApplyFailed", err.Error())
			return ctrl.Result{}, fmt.Errorf("apply: %w", err)
		}
	}

	// 5. Is the current SHA serving? The Deployment watch wakes us up when its status changes.
	var dep *appsv1.Deployment
	d := &appsv1.Deployment{}
	switch err := r.Get(ctx, types.NamespacedName{Namespace: nsName, Name: AppName}, d); {
	case err == nil:
		dep = d
	case !apierrors.IsNotFound(err): // not found = not in the cache yet; the watch will catch up
		return ctrl.Result{}, err
	}
	rollout := DeploymentRollout(dep)
	switch {
	case rollout.Failed:
		r.setPhase(env, previewv1.PhaseFailed, metav1.ConditionFalse, "RolloutFailed", rollout.Message)
	case rollout.Ready:
		st := &env.Status
		if st.ReadyAt == nil {
			t := metav1.NewTime(now)
			st.ReadyAt = &t
			provisioningSeconds.Observe(now.Sub(st.DeployedAt.Time).Seconds())
		}
		r.setPhase(env, previewv1.PhaseReady, metav1.ConditionTrue, "Serving", rollout.Message)
	default:
		r.setPhase(env, previewv1.PhaseProvisioning, metav1.ConditionFalse, "Provisioning", rollout.Message)
	}

	// Wake up exactly when the TTL runs out. No timer loops over all environments.
	return ctrl.Result{RequeueAfter: RequeueAfter(now, expiresAt)}, nil
}

// ensureNamespace creates the namespace, or checks that an existing one is ours and puts
// back its labels if someone changed them.
func (r *PreviewEnvironmentReconciler) ensureNamespace(ctx context.Context, env *previewv1.PreviewEnvironment, name string) error {
	ns := &corev1.Namespace{}
	// APIReader, not the cache: the cache only holds namespaces with our label, so it
	// can't tell "doesn't exist" from "exists but belongs to someone else".
	err := r.APIReader.Get(ctx, types.NamespacedName{Name: name}, ns)
	switch {
	case apierrors.IsNotFound(err):
		// Create, not apply: if a namespace with this name appears in the meantime, Create
		// fails with AlreadyExists instead of quietly taking it over.
		desired := DesiredNamespace(env, name)
		obj := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: desired.Labels}}
		if err := r.Create(ctx, obj); err != nil {
			return fmt.Errorf("create namespace: %w", err)
		}
		r.event(env, corev1.EventTypeNormal, "NamespaceCreated", "Create", "created namespace %s", name)
		return nil
	case err != nil:
		return err
	case !OwnedBy(ns, env):
		return errNamespaceTaken
	case ns.DeletionTimestamp != nil:
		return errNamespaceTerminating
	}
	// Ours: apply the labels, so a removed Pod Security label comes back.
	return r.Apply(ctx, DesiredNamespace(env, name), client.FieldOwner(FieldOwner), client.ForceOwnership)
}

// deleteNamespace starts deleting env's namespace and reports whether it is gone.
// A namespace that isn't ours counts as gone: the operator never deletes someone else's.
func (r *PreviewEnvironmentReconciler) deleteNamespace(ctx context.Context, env *previewv1.PreviewEnvironment, name string) (bool, error) {
	ns := &corev1.Namespace{}
	if err := r.APIReader.Get(ctx, types.NamespacedName{Name: name}, ns); err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	}
	if !OwnedBy(ns, env) {
		return true, nil
	}
	if ns.DeletionTimestamp == nil {
		// The UID precondition makes sure we delete the namespace we just looked at, not a
		// new one that was created with the same name in between.
		err := r.Delete(ctx, ns, client.Preconditions{UID: &ns.UID}, client.PropagationPolicy(metav1.DeletePropagationBackground))
		if err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("delete namespace: %w", err)
		}
		r.event(env, corev1.EventTypeNormal, "NamespaceDeleted", "Delete", "deleting namespace %s", name)
	}
	return false, nil
}

// finalize runs when the PreviewEnvironment is being deleted. It deletes the namespace and
// waits until it is really gone (the namespace controller deletes its contents first) before
// removing the finalizer. So "the object is gone" always means "the resources are gone".
func (r *PreviewEnvironmentReconciler) finalize(ctx context.Context, env *previewv1.PreviewEnvironment, nsName string) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(env, Finalizer) {
		return ctrl.Result{}, nil
	}
	before := env.Status.DeepCopy()
	r.setPhase(env, previewv1.PhaseDeleting, metav1.ConditionFalse, "Deleting", "deleting namespace "+nsName)
	if before.Phase != env.Status.Phase {
		r.phaseEvent(env)
	}
	if err := r.writeStatus(ctx, env, before); err != nil {
		return ctrl.Result{}, err
	}

	gone, err := r.deleteNamespace(ctx, env, nsName)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !gone {
		// The Namespace watch wakes us when it is deleted; the requeue is a safety net.
		return ctrl.Result{RequeueAfter: requeueCleanup}, nil
	}

	r.event(env, corev1.EventTypeNormal, "CleanedUp", "Delete", "namespace %s is gone, removing finalizer", nsName)
	controllerutil.RemoveFinalizer(env, Finalizer)
	return ctrl.Result{}, client.IgnoreNotFound(r.Update(ctx, env))
}

// writeStatus saves env.Status through the status subresource if it differs from before.
// Skipping no-op writes keeps reconciles from triggering each other forever.
//
// On a conflict (someone changed the object since we read it, usually CI updating the spec)
// it re-reads the object from the API server and writes the same status onto it. That is
// safe because the operator is the only writer of status, and ObservedGeneration says which
// spec the status describes. The spec change has queued another reconcile anyway.
func (r *PreviewEnvironmentReconciler) writeStatus(ctx context.Context, env *previewv1.PreviewEnvironment, before *previewv1.PreviewEnvironmentStatus) error {
	if equality.Semantic.DeepEqual(*before, env.Status) {
		return nil
	}
	desired := env.Status.DeepCopy()
	first := true
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if !first {
			// Refresh env in place, so the caller also holds the latest resourceVersion.
			if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(env), env); err != nil {
				return err
			}
			env.Status = *desired.DeepCopy()
		}
		first = false
		return r.Status().Update(ctx, env)
	})
}

// setPhase sets the phase and the Ready condition together, so they can't disagree.
func (r *PreviewEnvironmentReconciler) setPhase(env *previewv1.PreviewEnvironment, phase previewv1.Phase, ready metav1.ConditionStatus, reason, msg string) {
	env.Status.Phase = phase
	r.setCondition(env, previewv1.ConditionReady, ready, reason, msg)
}

func (r *PreviewEnvironmentReconciler) setCondition(env *previewv1.PreviewEnvironment, typ string, status metav1.ConditionStatus, reason, msg string) {
	// SetStatusCondition only moves LastTransitionTime when Status changes.
	meta.SetStatusCondition(&env.Status.Conditions, metav1.Condition{
		Type:               typ,
		Status:             status,
		Reason:             reason,
		Message:            msg,
		ObservedGeneration: env.Generation,
	})
}

// phaseEvent records an event when the phase changes. Problems are Warnings.
func (r *PreviewEnvironmentReconciler) phaseEvent(env *previewv1.PreviewEnvironment) {
	typ := corev1.EventTypeNormal
	if env.Status.Phase == previewv1.PhaseFailed || env.Status.Phase == previewv1.PhasePending {
		typ = corev1.EventTypeWarning
	}
	msg := string(env.Status.Phase)
	if c := meta.FindStatusCondition(env.Status.Conditions, previewv1.ConditionReady); c != nil {
		msg = c.Message
	}
	r.event(env, typ, string(env.Status.Phase), "Reconcile", "%s", msg)
}

func (r *PreviewEnvironmentReconciler) event(env *previewv1.PreviewEnvironment, typ, reason, action, note string, args ...any) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(env, nil, typ, reason, action, note, args...)
}

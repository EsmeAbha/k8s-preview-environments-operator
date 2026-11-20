package controller

// Integration test harness, using envtest: a real kube-apiserver and etcd, and nothing else.
//
// envtest runs no kube-controller-manager and no kubelet. Three things a real cluster does on
// its own therefore have to be done by the tests, and each is done in exactly one place:
//   - Namespace controller: deletes a terminating namespace's contents, then the namespace.
//     Done by fakeKubeControllers below.
//   - ResourceQuota controller: fills in a new quota's status. Until it does, the API server's
//     quota admission rejects new Services. Done by fakeKubeControllers below.
//   - Deployment controller + kubelet: report a Deployment as available. Done per test by
//     markDeploymentAvailable, because "when is the app ready" is what the tests control.
//
// The operator runs as its real ServiceAccount, bound to the ClusterRole that controller-gen
// generated (config/rbac). envtest's API server enforces RBAC, so if the role were missing a
// permission the operator needs, these tests would fail.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	previewv1 "github.com/EsmeAbha/k8s-preview-environments-operator/api/v1alpha1"
)

const (
	operatorNamespace = "preview-system"
	operatorUser      = "system:serviceaccount:preview-system:preview-env-operator"
	leaseName         = "preview-env-operator-test"
	timeout           = 20 * time.Second
)

var (
	testScheme  = runtime.NewScheme()
	testEnv     *envtest.Environment
	admin       client.Client         // cluster-admin, used by the tests to set up and inspect
	adminSet    *kubernetes.Clientset // for the namespace "finalize" call
	operatorCfg *rest.Config          // the operator's ServiceAccount identity

	// pauseNamespaceController lets a test hold a namespace in Terminating.
	pauseNamespaceController atomic.Bool
)

func TestMain(m *testing.M) {
	if err := clientgoscheme.AddToScheme(testScheme); err != nil {
		panic(err)
	}
	if err := previewv1.AddToScheme(testScheme); err != nil {
		panic(err)
	}
	if os.Getenv("ENVTEST_VERBOSE") != "" {
		logf.SetLogger(zap.New(zap.WriteTo(os.Stderr), zap.UseDevMode(true)))
	} else {
		logf.SetLogger(zap.New(zap.WriteTo(io.Discard)))
		klog.SetLogger(logr.Discard()) // client-go's leader election logs through klog
	}

	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		assets = findLocalAssets(filepath.Join("..", "..", "bin", "k8s"))
	}
	if assets == "" {
		fmt.Println("envtest: no kube-apiserver/etcd found; integration tests will be SKIPPED.")
		fmt.Println("envtest: run `go tool setup-envtest use 1.35.0 --bin-dir ./bin` from the repo root.")
		os.Exit(m.Run())
	}

	testEnv = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: assets,
	}
	started := time.Now()
	cfg, err := testEnv.Start()
	if err != nil {
		fmt.Println("envtest: failed to start:", err)
		os.Exit(1)
	}
	fmt.Printf("envtest: control plane started in %s\n", time.Since(started).Round(time.Millisecond))

	code := func() int {
		defer func() {
			_ = testEnv.Stop()
			stopLeftoverProcesses(assets)
		}()
		if err := setupCluster(cfg); err != nil {
			fmt.Println("envtest: setup failed:", err)
			return 1
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go fakeKubeControllers(ctx)
		return m.Run()
	}()
	os.Exit(code)
}

// setupCluster creates the admin clients, applies config/rbac and creates the operator's user.
func setupCluster(cfg *rest.Config) error {
	var err error
	if admin, err = client.New(cfg, client.Options{Scheme: testScheme}); err != nil {
		return err
	}
	if adminSet, err = kubernetes.NewForConfig(cfg); err != nil {
		return err
	}
	ctx := context.Background()
	if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: operatorNamespace}}); err != nil {
		return err
	}
	// The real manifests, so a typo or a missing rule in them fails the tests.
	for _, f := range []string{"service_account.yaml", "role.yaml", "role_binding.yaml",
		"leader_election_role.yaml", "leader_election_role_binding.yaml"} {
		if err := applyFile(ctx, filepath.Join("..", "..", "config", "rbac", f)); err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
	}
	user, err := testEnv.AddUser(envtest.User{
		Name:   operatorUser,
		Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + operatorNamespace, "system:authenticated"},
	}, nil)
	if err != nil {
		return err
	}
	operatorCfg = user.Config()
	return nil
}

// applyFile creates every object in a YAML file.
func applyFile(ctx context.Context, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	dec := utilyaml.NewYAMLOrJSONDecoder(f, 4096)
	for {
		u := &unstructured.Unstructured{}
		if err := dec.Decode(&u.Object); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if len(u.Object) == 0 {
			continue
		}
		if err := admin.Create(ctx, u); err != nil && !apierrors.IsAlreadyExists(err) {
			return err
		}
	}
}

func findLocalAssets(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.IsDir() {
			return filepath.Join(dir, e.Name())
		}
	}
	return ""
}

// fakeKubeControllers stands in for the two kube-controller-manager loops the operator relies
// on (see the comment at the top of this file). It polls; a real controller watches.
func fakeKubeControllers(ctx context.Context) {
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		// ResourceQuota controller: a new quota gets status.hard and zero usage.
		var quotas corev1.ResourceQuotaList
		if admin.List(ctx, &quotas) == nil {
			for i := range quotas.Items {
				q := &quotas.Items[i]
				if q.Status.Hard != nil {
					continue
				}
				q.Status.Hard = q.Spec.Hard
				q.Status.Used = corev1.ResourceList{}
				for k := range q.Spec.Hard {
					q.Status.Used[k] = resource.MustParse("0")
				}
				_ = admin.Status().Update(ctx, q)
			}
		}
		// Namespace controller: delete what's inside a terminating namespace, then finalize it.
		if pauseNamespaceController.Load() {
			continue
		}
		var nss corev1.NamespaceList
		if admin.List(ctx, &nss, client.MatchingLabels{LabelManagedBy: ManagedByValue}) != nil {
			continue
		}
		for i := range nss.Items {
			n := &nss.Items[i]
			if n.DeletionTimestamp == nil {
				continue
			}
			for _, obj := range []client.Object{&appsv1.Deployment{}, &corev1.Service{}, &networkingv1.Ingress{},
				&networkingv1.NetworkPolicy{}, &corev1.ResourceQuota{}, &corev1.LimitRange{}} {
				_ = admin.DeleteAllOf(ctx, obj, client.InNamespace(n.Name))
			}
			n.Spec.Finalizers = nil
			_, _ = adminSet.CoreV1().Namespaces().Finalize(ctx, n, metav1.UpdateOptions{})
		}
	}
}

// ---- per-test helpers ----

type operatorOpts struct {
	max     int
	clock   clock.PassiveClock
	watched []client.Object // nil = the production list
}

// startOperator runs the operator's manager, exactly as cmd/main.go builds it, as the
// operator's ServiceAccount, with leader election on. It returns the namespace the test
// should create its PreviewEnvironments in. Cleanup deletes them (which exercises the
// finalizer) before stopping the manager.
func startOperator(t *testing.T, o operatorOpts) string {
	t.Helper()
	if testEnv == nil {
		t.Skip("envtest assets not available")
	}
	mgr, err := ctrl.NewManager(operatorCfg, ctrl.Options{
		Scheme:                        testScheme,
		Cache:                         CacheOptions(),
		Metrics:                       metricsserver.Options{BindAddress: "0"},
		LeaderElection:                true,
		LeaderElectionID:              leaseName,
		LeaderElectionNamespace:       operatorNamespace,
		LeaderElectionReleaseOnCancel: true,
		// Each test starts a new manager in the same process, with the same controller name.
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		t.Fatal(err)
	}
	recorder = &recordingRecorder{inner: mgr.GetEventRecorder("preview-env-operator"), seen: map[string][]string{}}
	r := &PreviewEnvironmentReconciler{
		Client:         mgr.GetClient(),
		APIReader:      mgr.GetAPIReader(),
		Recorder:       recorder,
		Clock:          o.clock,
		PendingRequeue: 500 * time.Millisecond,
		Config: Config{
			PreviewDomain: "preview.example.com", IngressClassName: "nginx",
			IngressNamespace: "ingress-nginx", MaxEnvironments: o.max,
		},
	}
	watched := o.watched
	if watched == nil {
		watched = childTypes()
	}
	if err := r.setup(mgr, watched, controller.Options{}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("manager: %v", err)
		}
	})

	// The namespace for this test's PreviewEnvironments. Registered after the manager's
	// cleanup, so it runs first, while the operator is still there to finalize.
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "ci-"}}
	if err := admin.Create(context.Background(), ns); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		pauseNamespaceController.Store(false)
		_ = admin.DeleteAllOf(ctx, &previewv1.PreviewEnvironment{}, client.InNamespace(ns.Name))
		eventually(t, timeout, "PreviewEnvironments finalized and gone", func() (bool, string) {
			var list previewv1.PreviewEnvironmentList
			if err := admin.List(ctx, &list, client.InNamespace(ns.Name)); err != nil {
				return false, err.Error()
			}
			return len(list.Items) == 0, fmt.Sprintf("%d left", len(list.Items))
		})
	})
	return ns.Name
}

// eventually polls cond until it returns true or the timeout passes.
func eventually(t *testing.T, d time.Duration, what string, cond func() (bool, string)) {
	t.Helper()
	deadline := time.Now().Add(d)
	last := ""
	for time.Now().Before(deadline) {
		ok, msg := cond()
		if ok {
			return
		}
		last = msg
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s (last: %s)", d, what, last)
}

func newEnv(namespace, name, repo string, pr int32) *previewv1.PreviewEnvironment {
	return &previewv1.PreviewEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: previewv1.PreviewEnvironmentSpec{
			Repo: repo, PRNumber: pr, GitSHA: "aaaaaaa",
			Image: "ghcr.io/esmeabha/shop:sha-aaaaaaa", PROpen: true,
		},
	}
}

func create(t *testing.T, obj client.Object) {
	t.Helper()
	if err := admin.Create(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
}

func get(t *testing.T, key types.NamespacedName, obj client.Object) error {
	t.Helper()
	return admin.Get(context.Background(), key, obj)
}

// update re-reads the object and applies change, retrying on conflict (the operator writes
// status and finalizers concurrently).
func update(t *testing.T, obj client.Object, change func()) {
	t.Helper()
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := admin.Get(context.Background(), client.ObjectKeyFromObject(obj), obj); err != nil {
			return err
		}
		change()
		return admin.Update(context.Background(), obj)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// waitPhase waits until the PreviewEnvironment reports phase and returns it.
func waitPhase(t *testing.T, env *previewv1.PreviewEnvironment, phase previewv1.Phase) *previewv1.PreviewEnvironment {
	t.Helper()
	got := &previewv1.PreviewEnvironment{}
	eventually(t, timeout, "phase "+string(phase), func() (bool, string) {
		if err := get(t, client.ObjectKeyFromObject(env), got); err != nil {
			return false, err.Error()
		}
		return got.Status.Phase == phase, fmt.Sprintf("phase=%q conditions=%v", got.Status.Phase, got.Status.Conditions)
	})
	return got
}

// markDeploymentAvailable writes the status the Deployment controller would write once the
// current pod template is rolled out and its pod passes readiness.
func markDeploymentAvailable(t *testing.T, namespace string) {
	t.Helper()
	dep := &appsv1.Deployment{}
	eventually(t, timeout, "Deployment to exist", func() (bool, string) {
		err := get(t, types.NamespacedName{Namespace: namespace, Name: AppName}, dep)
		return err == nil, fmt.Sprint(err)
	})
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := get(t, client.ObjectKeyFromObject(dep), dep); err != nil {
			return err
		}
		dep.Status = appsv1.DeploymentStatus{
			ObservedGeneration: dep.Generation,
			Replicas:           1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1,
		}
		return admin.Status().Update(context.Background(), dep)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// recordingRecorder passes every event to the real recorder and also remembers its reason.
//
// Tests check reasons here rather than by listing Events from the API server, because
// client-go names an event "<object>.<UnixNano>". On Windows the wall clock is coarse, so two
// events for one object in the same reconcile can get the same name, and the second is
// dropped as AlreadyExists. That is a property of the test machine, not of the operator.
// TestCreateProvisionsEverythingAndBecomesReady still checks that real Events reach the API.
type recordingRecorder struct {
	inner events.EventRecorder
	mu    sync.Mutex
	seen  map[string][]string // "namespace/name" -> reasons, in order
}

func (r *recordingRecorder) Eventf(regarding, related runtime.Object, eventtype, reason, action, note string, args ...interface{}) {
	if o, ok := regarding.(client.Object); ok {
		r.mu.Lock()
		key := o.GetNamespace() + "/" + o.GetName()
		r.seen[key] = append(r.seen[key], reason)
		r.mu.Unlock()
	}
	r.inner.Eventf(regarding, related, eventtype, reason, action, note, args...)
}

// recorder is the current test's recorder.
var recorder *recordingRecorder

// hasEvent reports whether the operator recorded an event with reason for env.
func hasEvent(env *previewv1.PreviewEnvironment, reason string) (bool, string) {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	reasons := recorder.seen[env.Namespace+"/"+env.Name]
	for _, r := range reasons {
		if r == reason {
			return true, ""
		}
	}
	return false, "events: " + strings.Join(reasons, ",")
}

// offsetClock is real time plus an adjustable offset. Moving the offset lets a test put the
// operator a few seconds before expiry without waiting an hour. Time still passes normally,
// so RequeueAfter (which uses real timers) is what has to wake the operator at expiry.
type offsetClock struct{ offset atomic.Int64 }

func (c *offsetClock) Now() time.Time                  { return time.Now().Add(time.Duration(c.offset.Load())) }
func (c *offsetClock) Since(t time.Time) time.Duration { return c.Now().Sub(t) }
func (c *offsetClock) set(d time.Duration)             { c.offset.Store(int64(d)) }

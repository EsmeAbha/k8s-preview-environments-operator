package controller

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	previewv1 "github.com/EsmeAbha/k8s-preview-environments-operator/api/v1alpha1"
)

var testCfg = Config{PreviewDomain: "preview.example.com", IngressClassName: "nginx", IngressNamespace: "ingress-nginx"}

func sampleEnv() *previewv1.PreviewEnvironment {
	return &previewv1.PreviewEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: "shop-pr-123", Namespace: "previews"},
		Spec: previewv1.PreviewEnvironmentSpec{
			Repo: "EsmeAbha/shop", PRNumber: 123, GitSHA: "3f2c9a1",
			Image: "ghcr.io/esmeabha/shop:sha-3f2c9a1", TTL: &metav1.Duration{Duration: 48 * time.Hour},
			Size: previewv1.SizeSmall, PROpen: true, ContainerPort: 8080,
		},
	}
}

const ns = "pr-123-esmeabha-shop"

func TestBuildersAreDeterministic(t *testing.T) {
	// Idempotency starts here: the same input must always produce the same desired state,
	// or every reconcile would look like a change.
	a := DesiredChildren(sampleEnv(), ns, testCfg)
	b := DesiredChildren(sampleEnv(), ns, testCfg)
	if !reflect.DeepEqual(a, b) {
		t.Fatal("DesiredChildren returned different results for the same input")
	}
}

func TestEverythingIsLabelledAndInTheNamespace(t *testing.T) {
	for _, obj := range DesiredChildren(sampleEnv(), ns, testCfg) {
		v := reflect.ValueOf(obj).Elem()
		meta := v.FieldByName("ObjectMetaApplyConfiguration").Elem()
		name := *meta.FieldByName("Name").Interface().(*string)
		namespace := *meta.FieldByName("Namespace").Interface().(*string)
		labels := meta.FieldByName("Labels").Interface().(map[string]string)
		if namespace != ns {
			t.Errorf("%T %s is in namespace %q, want %q", obj, name, namespace, ns)
		}
		// Without these labels the cache filter would hide the object and the watch could
		// not map it back to its owner, so drift would go unnoticed.
		if labels[LabelManagedBy] != ManagedByValue || labels[LabelOwnerName] != "shop-pr-123" {
			t.Errorf("%T %s is missing owner labels: %v", obj, name, labels)
		}
	}
}

func TestPoliciesAndLimitsComeBeforeTheApp(t *testing.T) {
	var order []string
	for _, obj := range DesiredChildren(sampleEnv(), ns, testCfg) {
		order = append(order, reflect.TypeOf(obj).Elem().Name())
	}
	got := strings.Join(order, ",")
	want := "ResourceQuotaApplyConfiguration,LimitRangeApplyConfiguration," +
		"NetworkPolicyApplyConfiguration,NetworkPolicyApplyConfiguration,NetworkPolicyApplyConfiguration," +
		"DeploymentApplyConfiguration,ServiceApplyConfiguration,IngressApplyConfiguration"
	if got != want {
		t.Errorf("apply order:\n got %s\nwant %s", got, want)
	}
}

func TestNamespaceEnforcesRestrictedPodSecurity(t *testing.T) {
	n := DesiredNamespace(sampleEnv(), ns)
	if n.Labels["pod-security.kubernetes.io/enforce"] != "restricted" {
		t.Errorf("namespace labels = %v, want pod-security restricted", n.Labels)
	}
	if !OwnedBy(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Labels: n.Labels}}, sampleEnv()) {
		t.Error("the namespace the operator creates must pass its own OwnedBy check")
	}
}

func TestDeployment(t *testing.T) {
	d := DesiredDeployment(sampleEnv(), ns, testCfg)
	pod := d.Spec.Template
	c := pod.Spec.Containers[0]
	if *c.Image != "ghcr.io/esmeabha/shop:sha-3f2c9a1" {
		t.Errorf("image = %s", *c.Image)
	}
	if pod.Annotations[AnnotationGitSHA] != "3f2c9a1" {
		t.Errorf("pod template must carry the SHA so a new SHA rolls the Deployment; annotations = %v", pod.Annotations)
	}
	sc := c.SecurityContext
	if *sc.AllowPrivilegeEscalation || !*sc.RunAsNonRoot || sc.Capabilities.Drop[0] != "ALL" ||
		*sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Error("container must meet the restricted Pod Security profile")
	}
	if *pod.Spec.AutomountServiceAccountToken {
		t.Error("the preview app must not get a Kubernetes API token")
	}
	if c.Resources.Limits.Memory().IsZero() {
		t.Error("container needs resource limits to fit the ResourceQuota")
	}
	if *d.Spec.Replicas != 1 {
		t.Errorf("replicas = %d", *d.Spec.Replicas)
	}

	// A new SHA with the same image tag still changes the pod template.
	env2 := sampleEnv()
	env2.Spec.GitSHA = "aaaaaaa"
	d2 := DesiredDeployment(env2, ns, testCfg)
	if reflect.DeepEqual(d.Spec.Template, d2.Spec.Template) {
		t.Error("changing only the SHA must change the pod template")
	}
}

func TestNetworkPolicies(t *testing.T) {
	env := sampleEnv()
	deny := DesiredDenyAllPolicy(env, ns)
	if len(deny.Spec.PodSelector.MatchLabels) != 0 || len(deny.Spec.Ingress) != 0 || len(deny.Spec.Egress) != 0 {
		t.Error("default-deny must select every pod and allow nothing")
	}
	if !reflect.DeepEqual(deny.Spec.PolicyTypes, []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress}) {
		t.Errorf("default-deny policyTypes = %v, want Ingress and Egress", deny.Spec.PolicyTypes)
	}

	allow := DesiredAllowIngressPolicy(env, ns, "ingress-nginx")
	from := allow.Spec.Ingress[0].From[0]
	if from.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "ingress-nginx" {
		t.Errorf("ingress allowed from %v, want the ingress-nginx namespace only", from.NamespaceSelector.MatchLabels)
	}
	if allow.Spec.Ingress[0].Ports[0].Port.IntValue() != 8080 {
		t.Errorf("ingress port = %v", allow.Spec.Ingress[0].Ports[0].Port)
	}

	egress := DesiredAllowEgressPolicy(env, ns)
	except := strings.Join(egress.Spec.Egress[1].To[0].IPBlock.Except, ",")
	if !strings.Contains(except, "169.254.0.0/16") || !strings.Contains(except, "10.0.0.0/8") {
		t.Errorf("egress must block the metadata endpoint and private ranges; except = %s", except)
	}
}

func TestIngress(t *testing.T) {
	ing := DesiredIngress(sampleEnv(), ns, testCfg)
	if got := *ing.Spec.Rules[0].Host; got != "pr-123-esmeabha-shop.preview.example.com" {
		t.Errorf("host = %s", got)
	}
	if *ing.Spec.IngressClassName != "nginx" {
		t.Errorf("ingressClassName = %s", *ing.Spec.IngressClassName)
	}
}

func TestPhaseCollector(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = previewv1.AddToScheme(scheme)
	mk := func(name string, phase previewv1.Phase) *previewv1.PreviewEnvironment {
		e := sampleEnv()
		e.Name, e.Status.Phase = name, phase
		return e
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		mk("a", previewv1.PhaseReady), mk("b", previewv1.PhaseReady),
		mk("c", previewv1.PhaseExpired), mk("d", ""), // no status yet counts as Pending
	).Build()

	want := `
# HELP preview_environments Number of PreviewEnvironments by phase.
# TYPE preview_environments gauge
preview_environments{phase="Deleting"} 0
preview_environments{phase="Expired"} 1
preview_environments{phase="Failed"} 0
preview_environments{phase="Pending"} 1
preview_environments{phase="Provisioning"} 0
preview_environments{phase="Ready"} 2
`
	if err := testutil.CollectAndCompare(NewPhaseCollector(c), strings.NewReader(want)); err != nil {
		t.Error(err)
	}
}

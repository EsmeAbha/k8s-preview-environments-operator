package controller

import (
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	appsv1ac "k8s.io/client-go/applyconfigurations/apps/v1"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	metav1ac "k8s.io/client-go/applyconfigurations/meta/v1"
	networkingv1ac "k8s.io/client-go/applyconfigurations/networking/v1"

	previewv1 "github.com/EsmeAbha/k8s-preview-environments-operator/api/v1alpha1"
)

// This file builds the desired state of every object in a preview namespace. The builders
// are pure: same input, same output, no API calls.
//
// They return server-side apply configurations rather than full objects. An apply
// configuration only contains the fields the operator cares about, and the API server
// merges it with what is there. That gives three properties for free:
//   - Idempotent: applying the same configuration again changes nothing.
//   - Drift correction: a deleted object is recreated, and a field the operator owns that
//     someone edited is set back (the apply uses ForceOwnership).
//   - No fights with defaulting: fields the API server fills in (strategy,
//     terminationMessagePath, ...) are not in the configuration, so they never look "changed".

// Config is the cluster-level settings, set by flags on the manager.
type Config struct {
	// PreviewDomain is the parent domain of every preview host, e.g. "preview.example.com".
	PreviewDomain string
	// IngressClassName is the IngressClass for preview Ingresses, e.g. "nginx".
	IngressClassName string
	// IngressNamespace is where the ingress controller runs. Its pods are the only ones
	// allowed to connect to preview pods.
	IngressNamespace string
	// MaxEnvironments is the cluster-wide limit on preview environments. 0 means no limit.
	MaxEnvironments int
}

// Names of the objects inside a preview namespace.
const (
	QuotaName              = "preview-quota"
	LimitRangeName         = "preview-limits"
	DenyAllPolicyName      = "default-deny"
	AllowIngressPolicyName = "allow-from-ingress-controller"
	AllowEgressPolicyName  = "allow-egress-dns-and-internet"
)

// DesiredNamespace is the preview namespace. It is created with a typed Create (not apply)
// the first time, so that an existing namespace with the same name is never taken over.
func DesiredNamespace(env *previewv1.PreviewEnvironment, name string) *corev1ac.NamespaceApplyConfiguration {
	labels := OwnerLabels(env)
	// Pod Security Admission: pods in the namespace must meet the "restricted" profile.
	// The PR's code is untrusted, so it should not get privileged pods or host mounts.
	labels["pod-security.kubernetes.io/enforce"] = "restricted"
	labels["pod-security.kubernetes.io/enforce-version"] = "latest"
	return corev1ac.Namespace(name).WithLabels(labels)
}

// DesiredChildren is everything inside the namespace, in the order it should be applied:
// limits and network policies first, so the app's pods never start without them.
func DesiredChildren(env *previewv1.PreviewEnvironment, namespace string, cfg Config) []runtime.ApplyConfiguration {
	return []runtime.ApplyConfiguration{
		DesiredResourceQuota(env, namespace),
		DesiredLimitRange(env, namespace),
		DesiredDenyAllPolicy(env, namespace),
		DesiredAllowIngressPolicy(env, namespace, cfg.IngressNamespace),
		DesiredAllowEgressPolicy(env, namespace),
		DesiredDeployment(env, namespace, cfg),
		DesiredService(env, namespace),
		DesiredIngress(env, namespace, cfg),
	}
}

// DesiredResourceQuota caps what the whole namespace can use.
func DesiredResourceQuota(env *previewv1.PreviewEnvironment, ns string) *corev1ac.ResourceQuotaApplyConfiguration {
	p := PresetFor(env.Spec.Size)
	return corev1ac.ResourceQuota(QuotaName, ns).
		WithLabels(OwnerLabels(env)).
		WithSpec(corev1ac.ResourceQuotaSpec().WithHard(p.Quota))
}

// DesiredLimitRange gives containers that don't set resources a default. Without it, a pod
// with no resources would be rejected by the ResourceQuota.
func DesiredLimitRange(env *previewv1.PreviewEnvironment, ns string) *corev1ac.LimitRangeApplyConfiguration {
	p := PresetFor(env.Spec.Size)
	return corev1ac.LimitRange(LimitRangeName, ns).
		WithLabels(OwnerLabels(env)).
		WithSpec(corev1ac.LimitRangeSpec().WithLimits(
			corev1ac.LimitRangeItem().
				WithType(corev1.LimitTypeContainer).
				WithDefaultRequest(p.Container.Requests).
				WithDefault(p.Container.Limits),
		))
}

// DesiredDenyAllPolicy blocks all traffic in and out of every pod in the namespace. The two
// allow policies below then open only what is needed. NetworkPolicies add up, so the result
// is "deny everything except what an allow policy names".
func DesiredDenyAllPolicy(env *previewv1.PreviewEnvironment, ns string) *networkingv1ac.NetworkPolicyApplyConfiguration {
	return networkingv1ac.NetworkPolicy(DenyAllPolicyName, ns).
		WithLabels(OwnerLabels(env)).
		WithSpec(networkingv1ac.NetworkPolicySpec().
			WithPodSelector(metav1ac.LabelSelector()). // empty selector = every pod
			WithPolicyTypes(networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress))
}

// DesiredAllowIngressPolicy lets the ingress controller, and nothing else, reach the app port.
func DesiredAllowIngressPolicy(env *previewv1.PreviewEnvironment, ns, ingressNamespace string) *networkingv1ac.NetworkPolicyApplyConfiguration {
	return networkingv1ac.NetworkPolicy(AllowIngressPolicyName, ns).
		WithLabels(OwnerLabels(env)).
		WithSpec(networkingv1ac.NetworkPolicySpec().
			WithPodSelector(metav1ac.LabelSelector().WithMatchLabels(PodSelector())).
			WithPolicyTypes(networkingv1.PolicyTypeIngress).
			WithIngress(networkingv1ac.NetworkPolicyIngressRule().
				WithFrom(networkingv1ac.NetworkPolicyPeer().
					// kubernetes.io/metadata.name is set on every namespace by the API server,
					// so this can't be spoofed by labelling another namespace.
					WithNamespaceSelector(metav1ac.LabelSelector().
						WithMatchLabels(map[string]string{"kubernetes.io/metadata.name": ingressNamespace}))).
				WithPorts(networkingv1ac.NetworkPolicyPort().
					WithProtocol(corev1.ProtocolTCP).
					WithPort(intstr.FromInt32(portOf(env))))))
}

// privateRanges are blocked for egress: other workloads in the cluster and the VPC, and the
// cloud metadata endpoint (169.254.169.254), which can hand out node credentials.
var privateRanges = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "169.254.0.0/16"}

// DesiredAllowEgressPolicy lets the app resolve DNS and call the public internet, but not
// reach private addresses. A preview runs code from a pull request that hasn't been reviewed.
func DesiredAllowEgressPolicy(env *previewv1.PreviewEnvironment, ns string) *networkingv1ac.NetworkPolicyApplyConfiguration {
	dns := networkingv1ac.NetworkPolicyEgressRule().
		WithTo(networkingv1ac.NetworkPolicyPeer().
			WithNamespaceSelector(metav1ac.LabelSelector().
				WithMatchLabels(map[string]string{"kubernetes.io/metadata.name": "kube-system"})).
			WithPodSelector(metav1ac.LabelSelector().
				WithMatchLabels(map[string]string{"k8s-app": "kube-dns"}))).
		WithPorts(
			networkingv1ac.NetworkPolicyPort().WithProtocol(corev1.ProtocolUDP).WithPort(intstr.FromInt32(53)),
			networkingv1ac.NetworkPolicyPort().WithProtocol(corev1.ProtocolTCP).WithPort(intstr.FromInt32(53)),
		)
	internet := networkingv1ac.NetworkPolicyEgressRule().
		WithTo(networkingv1ac.NetworkPolicyPeer().
			WithIPBlock(networkingv1ac.IPBlock().WithCIDR("0.0.0.0/0").WithExcept(privateRanges...)))
	return networkingv1ac.NetworkPolicy(AllowEgressPolicyName, ns).
		WithLabels(OwnerLabels(env)).
		WithSpec(networkingv1ac.NetworkPolicySpec().
			WithPodSelector(metav1ac.LabelSelector().WithMatchLabels(PodSelector())).
			WithPolicyTypes(networkingv1.PolicyTypeEgress).
			WithEgress(dns, internet))
}

// DesiredDeployment runs one replica of the PR's image.
func DesiredDeployment(env *previewv1.PreviewEnvironment, ns string, cfg Config) *appsv1ac.DeploymentApplyConfiguration {
	p := PresetFor(env.Spec.Size)
	port := portOf(env)
	podLabels := OwnerLabels(env)
	for k, v := range PodSelector() {
		podLabels[k] = v
	}
	container := corev1ac.Container().
		WithName("app").
		WithImage(env.Spec.Image).
		WithPorts(corev1ac.ContainerPort().WithName("http").WithContainerPort(port).WithProtocol(corev1.ProtocolTCP)).
		WithEnv(
			corev1ac.EnvVar().WithName("PREVIEW_GIT_SHA").WithValue(env.Spec.GitSHA),
			corev1ac.EnvVar().WithName("PREVIEW_URL").WithValue("https://"+Host(ns, cfg.PreviewDomain)),
		).
		WithResources(corev1ac.ResourceRequirements().
			WithRequests(p.Container.Requests).
			WithLimits(p.Container.Limits)).
		// A TCP check is the most we can assume about an unknown app. "Available" then means
		// "accepting connections", not just "process started".
		WithReadinessProbe(corev1ac.Probe().
			WithTCPSocket(corev1ac.TCPSocketAction().WithPort(intstr.FromString("http"))).
			WithPeriodSeconds(5)).
		// These four settings are what the "restricted" Pod Security profile requires.
		WithSecurityContext(corev1ac.SecurityContext().
			WithAllowPrivilegeEscalation(false).
			WithRunAsNonRoot(true).
			WithCapabilities(corev1ac.Capabilities().WithDrop("ALL")).
			WithSeccompProfile(corev1ac.SeccompProfile().WithType(corev1.SeccompProfileTypeRuntimeDefault)))

	return appsv1ac.Deployment(AppName, ns).
		WithLabels(OwnerLabels(env)).
		WithSpec(appsv1ac.DeploymentSpec().
			WithReplicas(1).
			WithRevisionHistoryLimit(2).
			WithProgressDeadlineSeconds(300). // report Failed after 5 minutes without progress
			WithSelector(metav1ac.LabelSelector().WithMatchLabels(PodSelector())).
			WithStrategy(appsv1ac.DeploymentStrategy().WithType(appsv1.RollingUpdateDeploymentStrategyType)).
			WithTemplate(corev1ac.PodTemplateSpec().
				WithLabels(podLabels).
				// Changing this annotation changes the pod template, which starts a rollout.
				WithAnnotations(map[string]string{AnnotationGitSHA: env.Spec.GitSHA}).
				WithSpec(corev1ac.PodSpec().
					WithAutomountServiceAccountToken(false). // the app has no reason to call the Kubernetes API
					WithEnableServiceLinks(false).
					WithContainers(container))))
}

// DesiredService exposes the app inside the namespace on port 80.
func DesiredService(env *previewv1.PreviewEnvironment, ns string) *corev1ac.ServiceApplyConfiguration {
	return corev1ac.Service(AppName, ns).
		WithLabels(OwnerLabels(env)).
		WithSpec(corev1ac.ServiceSpec().
			WithType(corev1.ServiceTypeClusterIP).
			WithSelector(PodSelector()).
			WithPorts(corev1ac.ServicePort().
				WithName("http").
				WithPort(80).
				WithTargetPort(intstr.FromString("http")).
				WithProtocol(corev1.ProtocolTCP)))
}

// DesiredIngress routes the preview host to the Service. The tls entry has no secretName:
// the ingress controller is expected to serve a wildcard certificate for the preview domain
// as its default (see README, "Limits").
func DesiredIngress(env *previewv1.PreviewEnvironment, ns string, cfg Config) *networkingv1ac.IngressApplyConfiguration {
	host := Host(ns, cfg.PreviewDomain)
	return networkingv1ac.Ingress(AppName, ns).
		WithLabels(OwnerLabels(env)).
		WithSpec(networkingv1ac.IngressSpec().
			WithIngressClassName(cfg.IngressClassName).
			WithTLS(networkingv1ac.IngressTLS().WithHosts(host)).
			WithRules(networkingv1ac.IngressRule().
				WithHost(host).
				WithHTTP(networkingv1ac.HTTPIngressRuleValue().
					WithPaths(networkingv1ac.HTTPIngressPath().
						WithPath("/").
						WithPathType(networkingv1.PathTypePrefix).
						WithBackend(networkingv1ac.IngressBackend().
							WithService(networkingv1ac.IngressServiceBackend().
								WithName(AppName).
								WithPort(networkingv1ac.ServiceBackendPort().WithName("http"))))))))
}

// URL is what goes in status.url.
func URL(namespace string, cfg Config) string {
	return "https://" + Host(namespace, cfg.PreviewDomain)
}

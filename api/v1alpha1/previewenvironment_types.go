package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Size picks a ResourceQuota and LimitRange preset for the preview namespace.
// +kubebuilder:validation:Enum=small;medium;large
type Size string

const (
	SizeSmall  Size = "small"
	SizeMedium Size = "medium"
	SizeLarge  Size = "large"
)

// PreviewEnvironmentSpec is what CI writes: which pull request to run and which build of it.
type PreviewEnvironmentSpec struct {
	// Repo is the GitHub repository, as "owner/name".
	// It can't change after creation: the namespace name is derived from it.
	// +kubebuilder:validation:MaxLength=100
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="repo is immutable"
	Repo string `json:"repo"`

	// PRNumber is the pull request number. It can't change after creation.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="prNumber is immutable"
	PRNumber int32 `json:"prNumber"`

	// GitSHA is the commit being previewed. A new SHA restarts the TTL and rolls the Deployment.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{7,40}$`
	GitSHA string `json:"gitSHA"`

	// Image is the container image to run. It must be pinned by digest (@sha256:...) or by a
	// tag; the floating ":latest" tag is rejected because it makes a preview unreproducible.
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern=`^[a-z0-9][a-z0-9._/:-]*(@sha256:[a-f0-9]{64}|:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})$`
	// +kubebuilder:validation:XValidation:rule="!self.endsWith(':latest')",message="image must not use the :latest tag"
	Image string `json:"image"`

	// TTL is how long the environment lives after the last new SHA, for example "48h".
	// Between 1h and 168h (one week).
	// +kubebuilder:default="48h"
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1h') && duration(self) <= duration('168h')",message="ttl must be between 1h and 168h"
	// +optional
	TTL *metav1.Duration `json:"ttl,omitempty"` // a pointer: omitempty never drops a struct, so a Go client would send "0s" and skip the default

	// Size selects the ResourceQuota and LimitRange preset.
	// +kubebuilder:default=small
	// +optional
	Size Size `json:"size,omitempty"`

	// PROpen is false once the pull request is closed or merged. The operator then deletes
	// this object, which triggers cleanup.
	// +kubebuilder:default=true
	// +optional
	PROpen bool `json:"prOpen"` // no omitempty: a Go client would drop "false" and the API server would default it back to true

	// ContainerPort is the port the app listens on.
	// +kubebuilder:default=8080
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	ContainerPort int32 `json:"containerPort,omitempty"`
}

// Phase is a one-word summary of where the environment is. Conditions carry the detail.
// +kubebuilder:validation:Enum=Pending;Provisioning;Ready;Failed;Expired;Deleting
type Phase string

const (
	// PhasePending: waiting for a free slot under the cluster-wide limit.
	PhasePending Phase = "Pending"
	// PhaseProvisioning: objects are created, the Deployment is not available yet.
	PhaseProvisioning Phase = "Provisioning"
	// PhaseReady: the current SHA is rolled out and available.
	PhaseReady Phase = "Ready"
	// PhaseFailed: something needs a human (rollout stuck, namespace name taken).
	PhaseFailed Phase = "Failed"
	// PhaseExpired: the TTL passed and the namespace was deleted. A new SHA revives it.
	PhaseExpired Phase = "Expired"
	// PhaseDeleting: the object is being deleted and the namespace is being cleaned up.
	PhaseDeleting Phase = "Deleting"
)

// Condition types.
const (
	// ConditionReady is True when the current SHA is serving.
	ConditionReady = "Ready"
	// ConditionAdmitted is False when the cluster-wide limit on preview environments is reached.
	ConditionAdmitted = "Admitted"
)

// PreviewEnvironmentStatus is written only by the operator, through the status subresource.
type PreviewEnvironmentStatus struct {
	// Phase is a short summary. Use conditions for decisions.
	// +optional
	Phase Phase `json:"phase,omitempty"`

	// Conditions follow the standard Kubernetes conventions.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// ObservedGeneration is the spec generation the status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Namespace is the dedicated namespace for this environment.
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// URL is where the preview is served.
	// +optional
	URL string `json:"url,omitempty"`

	// DeployedSHA is the SHA the TTL clock was last started for.
	// +optional
	DeployedSHA string `json:"deployedSHA,omitempty"`

	// DeployedAt is when the operator first saw DeployedSHA. The TTL counts from here.
	// +optional
	DeployedAt *metav1.Time `json:"deployedAt,omitempty"`

	// ReadyAt is when DeployedSHA first became available.
	// +optional
	ReadyAt *metav1.Time `json:"readyAt,omitempty"`

	// ExpiresAt is DeployedAt + TTL.
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`
}

// PreviewEnvironment is a short-lived environment for one pull request.
//
// The name length limit keeps the owner labels the operator puts on child objects valid
// (label values are at most 63 characters).
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=pe;preview
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63",message="metadata.name must be at most 63 characters"
// +kubebuilder:printcolumn:name="Repo",type=string,JSONPath=`.spec.repo`
// +kubebuilder:printcolumn:name="PR",type=integer,JSONPath=`.spec.prNumber`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="URL",type=string,JSONPath=`.status.url`
// +kubebuilder:printcolumn:name="Expires",type=date,JSONPath=`.status.expiresAt`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type PreviewEnvironment struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   PreviewEnvironmentSpec   `json:"spec"`
	Status PreviewEnvironmentStatus `json:"status,omitempty"`
}

// PreviewEnvironmentList is a list of PreviewEnvironments.
//
// +kubebuilder:object:root=true
type PreviewEnvironmentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PreviewEnvironment `json:"items"`
}

func init() {
	SchemeBuilder.Register(&PreviewEnvironment{}, &PreviewEnvironmentList{})
}

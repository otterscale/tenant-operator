/*
Copyright 2026 The OtterScale Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// MemberRole determines the RBAC permissions a member or group is granted in
// the workspace namespace.
//
// Each role name is also the ClusterRole bound in the workspace namespace, so
// adding a role means updating three places that cannot be derived from these
// constants: the Enum marker below, the controller's +kubebuilder:rbac
// clusterroles/bind resourceNames, and harborRoleID's Harbor role mapping.
// +kubebuilder:validation:Enum=admin;edit;view
// +enum
type MemberRole string

const (
	// MemberRoleAdmin has full control over the workspace resources.
	MemberRoleAdmin MemberRole = "admin"
	// MemberRoleEdit can create/update application resources but cannot modify role bindings.
	MemberRoleEdit MemberRole = "edit"
	// MemberRoleView has read-only access to resources.
	MemberRoleView MemberRole = "view"
)

// AllMemberRoles returns every MemberRole, ordered from most to least
// privileged, so the enumeration lives in one place.
func AllMemberRoles() []MemberRole {
	return []MemberRole{MemberRoleAdmin, MemberRoleEdit, MemberRoleView}
}

// WorkspaceMember defines a single member entity associated with a workspace.
type WorkspaceMember struct {
	// Role defines the authorization level (admin, edit, view).
	// +required
	Role MemberRole `json:"role"`

	// Subject is the unique identifier of the member (e.g., OIDC subject or username).
	// It is used directly as the Kubernetes RBAC Subject and as the member's Harbor
	// identity: Harbor federates against the same OIDC provider, so the two match
	// by construction.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Subject string `json:"subject"`

	// Name is the human-readable display name of the member.
	// +optional
	Name *string `json:"name,omitempty"`

	// ServiceAccount indicates whether this member is a service account
	// rather than a human user.
	// +optional
	ServiceAccount bool `json:"serviceAccount,omitempty"`
}

// WorkspaceGroup grants a role to everyone who belongs to a group.
type WorkspaceGroup struct {
	// The format is a CEL rule rather than a Pattern because only a rule can say
	// in its error what to enter. A rule needs a MaxLength here and a MaxItems on
	// Groups to stay within the API server's cost limit. 255 is Keycloak's limit
	// on a group name, so a name entered by mistake gets the rule's error too.
	//
	// Nothing else checks the format, and the API server does not check a stored
	// subject again: one that got in without the rule would be bound as it is.

	// Subject is the id Keycloak gave the group, a lowercase UUID. It is used
	// directly as the Kubernetes RBAC Subject and as the name of the group member
	// in Harbor, so the access stays when the group is renamed. The id is not
	// checked against Keycloak, so one nobody belongs to grants nothing.
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:XValidation:rule="self.matches('^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$')",message="group subject must be the id of a Keycloak group, a lowercase UUID such as 3f2b8c1e-7a4d-4e9b-9c65-0d1e2f3a4b5c, not its name"
	// +required
	Subject string `json:"subject"`

	// Role defines the authorization level (admin, edit, view).
	// +required
	Role MemberRole `json:"role"`

	// Name is the human-readable display name of the group. It has no effect on
	// access.
	// +optional
	Name *string `json:"name,omitempty"`
}

// NetworkIsolationSpec configures the workspace's ingress restrictions, enforced
// with a standard Kubernetes NetworkPolicy.
// +kubebuilder:validation:XValidation:rule="!has(self.allowedNamespaces) || size(self.allowedNamespaces) == 0 || self.enabled",message="allowedNamespaces can only be set when network isolation is enabled"
type NetworkIsolationSpec struct {
	// Enabled toggles the enforcement of network isolation.
	// If true, ingress is denied except from the workspace's own namespace and
	// the allowed namespaces below.
	// +optional
	Enabled bool `json:"enabled"`

	// AllowedNamespaces lists external namespaces permitted to reach this workspace
	// while isolation is enabled. Include system namespaces (e.g. 'istio-system',
	// 'monitoring') here if the workloads need them.
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=63
	// +kubebuilder:validation:items:Pattern=`^([a-z0-9]([-a-z0-9]*[a-z0-9])?)$`
	// +optional
	AllowedNamespaces []string `json:"allowedNamespaces,omitempty"`
}

// WorkspaceSpec defines the desired state of the Workspace: its members and
// groups, resource constraints and network security settings.
type WorkspaceSpec struct {
	// Namespace is the Kubernetes Namespace created for this workspace, and must
	// be unique across all Workspaces.
	// When omitted, a 6-character name is auto-generated by the mutating webhook.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^$|^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="namespace is immutable"
	// +kubebuilder:validation:XValidation:rule="!(self in ['default','kube-system','kube-public','kube-node-lease','otterscale-system'])",message="namespace is reserved and cannot be used for a workspace"
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// Members is the list of members granted access to this workspace.
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:XValidation:rule="self.exists(u, u.role == 'admin')",message="at least one workspace member must have role 'admin'"
	// +required
	Members []WorkspaceMember `json:"members"`

	// Groups is the list of groups granted access to this workspace, in addition
	// to Members. Each subject may appear only once. A group with the admin role
	// does not count as the admin that Members must include.
	// +listType=map
	// +listMapKey=subject
	// +kubebuilder:validation:MaxItems=256
	// +optional
	Groups []WorkspaceGroup `json:"groups,omitempty"`

	// ResourceQuota defines the resource constraints applied to the namespace.
	// +optional
	ResourceQuota *corev1.ResourceQuotaSpec `json:"resourceQuota,omitempty"`

	// LimitRange defines the default resource limits and requests for the workspace's pods.
	// +optional
	LimitRange *corev1.LimitRangeSpec `json:"limitRange,omitempty"`

	// NetworkIsolation defines the ingress traffic rules for the workspace.
	// +optional
	NetworkIsolation NetworkIsolationSpec `json:"networkIsolation,omitzero"`
}

// ResourceReference points at a Kubernetes resource managed by the operator.
type ResourceReference struct {
	// Name is the name of the referenced resource.
	// +required
	Name string `json:"name"`

	// Namespace is the namespace of the referenced resource.
	// Empty for cluster-scoped resources.
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// WorkspaceStatus is the observed state of the Workspace: references to the
// Kubernetes resources the operator created for it.
type WorkspaceStatus struct {
	// ObservedGeneration is the most recent Workspace generation the controller
	// processed, so clients can tell whether the latest spec change took effect.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// NamespaceRef is a reference to the Namespace managed by this Workspace.
	// +optional
	NamespaceRef *ResourceReference `json:"namespaceRef,omitempty"`

	// ResourceQuotaRef is a reference to the ResourceQuota managed by this Workspace.
	// +optional
	ResourceQuotaRef *ResourceReference `json:"resourceQuotaRef,omitempty"`

	// LimitRangeRef is a reference to the LimitRange managed by this Workspace.
	// +optional
	LimitRangeRef *ResourceReference `json:"limitRangeRef,omitempty"`

	// RoleBindingRefs references the RBAC RoleBindings created for the members
	// and groups.
	// +listType=map
	// +listMapKey=name
	// +optional
	RoleBindingRefs []ResourceReference `json:"roleBindingRefs,omitempty"`

	// NetworkPolicyRef is a reference to the NetworkPolicy enforcing network isolation.
	// +optional
	NetworkPolicyRef *ResourceReference `json:"networkPolicyRef,omitempty"`

	// ImagePullSecretRef is a reference to the docker-registry Secret holding the
	// Harbor robot credentials for image pull/push.
	// +optional
	ImagePullSecretRef *ResourceReference `json:"imagePullSecretRef,omitempty"`

	// HelmRepositoryRef is a reference to the FluxCD HelmRepository for the
	// workspace's Harbor OCI registry.
	// +optional
	HelmRepositoryRef *ResourceReference `json:"helmRepositoryRef,omitempty"`

	// Conditions holds the Workspace's status conditions (e.g. Ready).
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:storageversion
// +kubebuilder:resource:scope=Cluster,categories={otterscale}
// +kubebuilder:printcolumn:name="Namespace",type=string,JSONPath=`.status.namespaceRef.name`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// Workspace is the Schema for the workspaces API: a logical isolation unit
// (a Namespace) with its policies, quotas and member access.
type Workspace struct {
	metav1.TypeMeta `json:",inline"`

	// Standard object's metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// Spec defines the desired behavior of the Workspace.
	// +required
	Spec WorkspaceSpec `json:"spec"`

	// Status represents the current information about the Workspace.
	// +optional
	Status WorkspaceStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// WorkspaceList contains a list of Workspace resources.
type WorkspaceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []Workspace `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &Workspace{}, &WorkspaceList{})
		return nil
	})
}

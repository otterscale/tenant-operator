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

package workspace

import (
	"context"
	"fmt"
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlutil "sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	tenantv1alpha1 "github.com/otterscale/tenant-operator/api/v1alpha1"
)

const (
	// GroupPrefixKey is the tenant-operator-config key carrying the prefix that
	// turns a Workspace group's subject into the Kubernetes group bound in RBAC.
	GroupPrefixKey = "GroupPrefix"

	// DefaultGroupPrefix applies when GroupPrefixKey is unset or empty. It is
	// the prefix the OtterScale server prepends to the groups and client roles it
	// forwards from the user's token.
	DefaultGroupPrefix = "oidc:"
)

// OperatorGroupPrefix returns the prefix of the Kubernetes groups that
// Workspace groups are bound as.
func OperatorGroupPrefix(ctx context.Context, c client.Client) (string, error) {
	globalConfig, err := operatorConfigData(ctx, c)
	if err != nil {
		return "", err
	}
	if prefix := globalConfig[GroupPrefixKey]; prefix != "" {
		return prefix, nil
	}
	return DefaultGroupPrefix, nil
}

// ValidateGroupSubjects refuses a group whose subject already starts with the
// operator's group prefix. roleSubjects adds the prefix, so such a subject would
// be bound under the prefix twice, which no token carries: the group would get
// no access, and the Workspace would still report Ready.
//
// The prefix is operator config, so this cannot be a rule of the CRD. The
// config is read only when ws has groups, so a workspace without any never
// fails on it; when it cannot be read, the error is returned rather than the
// subjects let through unchecked.
func ValidateGroupSubjects(ctx context.Context, c client.Client, ws *tenantv1alpha1.Workspace) error {
	if len(ws.Spec.Groups) == 0 {
		return nil
	}
	prefix, err := OperatorGroupPrefix(ctx, c)
	if err != nil {
		return fmt.Errorf("failed to check the group subjects against the group prefix: %w", err)
	}
	for i, group := range ws.Spec.Groups {
		if strings.HasPrefix(group.Subject, prefix) {
			return fmt.Errorf(
				"spec.groups[%d].subject %q starts with the group prefix %q: give the subject without the prefix, which the operator adds",
				i, group.Subject, prefix)
		}
	}
	return nil
}

// roleSubjects returns the RBAC subjects holding each role in w: members as
// Users, groups as Groups named groupPrefix + subject. A role nobody holds has no
// entry, which makes this the one place that decides which roles are held.
func roleSubjects(w *tenantv1alpha1.Workspace, groupPrefix string) map[tenantv1alpha1.MemberRole][]rbacv1.Subject {
	subjectsByRole := make(map[tenantv1alpha1.MemberRole][]rbacv1.Subject)
	for _, member := range w.Spec.Members {
		subjectsByRole[member.Role] = append(subjectsByRole[member.Role], rbacv1.Subject{
			Kind:     rbacv1.UserKind,
			APIGroup: rbacv1.GroupName,
			Name:     member.Subject,
		})
	}
	for _, group := range w.Spec.Groups {
		subjectsByRole[group.Role] = append(subjectsByRole[group.Role], rbacv1.Subject{
			Kind:     rbacv1.GroupKind,
			APIGroup: rbacv1.GroupName,
			Name:     groupPrefix + group.Subject,
		})
	}
	return subjectsByRole
}

// HeldRoles returns the roles some member or group of w holds, most privileged
// first: the roles ReconcileRoleBindings keeps a RoleBinding for.
func HeldRoles(w *tenantv1alpha1.Workspace) []tenantv1alpha1.MemberRole {
	// The prefix only changes subject names, never which roles are held.
	subjectsByRole := roleSubjects(w, "")
	var held []tenantv1alpha1.MemberRole
	for _, role := range tenantv1alpha1.AllMemberRoles() {
		if len(subjectsByRole[role]) > 0 {
			held = append(held, role)
		}
	}
	return held
}

// ReconcileRoleBindings binds each role to its members and groups.
func ReconcileRoleBindings(ctx context.Context, c client.Client, scheme *runtime.Scheme, w *tenantv1alpha1.Workspace, version string) error {
	groupPrefix, err := OperatorGroupPrefix(ctx, c)
	if err != nil {
		return err
	}
	subjectsByRole := roleSubjects(w, groupPrefix)

	// Deterministic order.
	for _, role := range tenantv1alpha1.AllMemberRoles() {
		if err := reconcileRoleBinding(ctx, c, scheme, w, version, role, subjectsByRole[role]); err != nil {
			return err
		}
	}
	return nil
}

// reconcileRoleBinding binds a role to its subjects, deleting the binding when
// the role has none.
func reconcileRoleBinding(ctx context.Context, c client.Client, scheme *runtime.Scheme, w *tenantv1alpha1.Workspace, version string, role tenantv1alpha1.MemberRole, subjects []rbacv1.Subject) error {
	binding := &rbacv1.RoleBinding{
		Name:      WorkspaceRoleBindingName(role),
		Namespace: w.Spec.Namespace,
	}

	if len(subjects) == 0 {
		if err := client.IgnoreNotFound(c.Delete(ctx, binding)); err != nil {
			return fmt.Errorf("deleting RoleBinding for role %q: %w", role, err)
		}
		return nil
	}

	op, err := ctrlutil.CreateOrUpdate(ctx, c, binding, func() error {
		binding.Labels = LabelsForWorkspace(w.Name, version)
		binding.Subjects = subjects
		binding.RoleRef = rbacv1.RoleRef{
			Kind:     clusterRoleKind,
			APIGroup: rbacv1.GroupName,
			Name:     string(role),
		}
		return ctrlutil.SetControllerReference(w, binding, scheme)
	})
	if err != nil {
		return fmt.Errorf("reconciling RoleBinding for role %q: %w", role, err)
	}
	if op != ctrlutil.OperationResultNone {
		log.FromContext(ctx).Info("RoleBinding reconciled", "operation", op, "name", binding.Name)
	}
	return nil
}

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
	"errors"
	"fmt"
	"slices"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/validate/content"
	"sigs.k8s.io/controller-runtime/pkg/client"

	tenantv1alpha1 "github.com/otterscale/tenant-operator/api/v1alpha1"
)

// privilegedGroups are cluster super-admin groups that bypass all
// workspace-level authorization. They are answered locally, with no API call.
var privilegedGroups = []string{"system:masters", "kubeadm:cluster-admins"}

// AuthorizeCreation checks whether the requesting user may create a Workspace.
//
// Allowed callers, checked cheapest-first:
//   - Members of a privileged group
//   - A user listed as an "admin" member in the new workspace
//   - A user the cluster authorizer grants cluster-wide access (see hasClusterWideAccess)
func AuthorizeCreation(ctx context.Context, c client.Client, userInfo authenticationv1.UserInfo, ws *tenantv1alpha1.Workspace) error {
	if inPrivilegedGroup(userInfo) {
		return nil
	}

	if isWorkspaceAdmin(userInfo.Username, ws) {
		return nil
	}

	ok, err := hasClusterWideAccess(ctx, c, userInfo)
	if err != nil {
		return failedCheck(err)
	}
	if ok {
		return nil
	}

	return fmt.Errorf("workspace creator must be listed as a member with the 'admin' role")
}

// AuthorizeModification checks whether the requesting user may update or delete
// the given Workspace. The workspace parameter must be the **old** (pre-update)
// object, so a user cannot grant themselves admin and approve it in one request.
//
// Allowed callers, checked cheapest-first:
//   - Members of a privileged group
//   - A member whose role is "admin" in the old spec
//   - A user in a group whose role is "admin" in the old spec (see isWorkspaceGroupAdmin)
//   - A user the cluster authorizer grants cluster-wide access (see hasClusterWideAccess)
//
// The operator itself gets no exemption: its patches of the workspaces/status
// subresource do not reach this webhook, but its update that backfills the
// namespace label does and is checked like any other caller's.
func AuthorizeModification(ctx context.Context, c client.Client, userInfo authenticationv1.UserInfo, workspace *tenantv1alpha1.Workspace) error {
	if inPrivilegedGroup(userInfo) {
		return nil
	}

	if isWorkspaceAdmin(userInfo.Username, workspace) {
		return nil
	}

	groupAdmin, groupErr := isWorkspaceGroupAdmin(ctx, c, userInfo, workspace)
	if groupAdmin {
		return nil
	}
	if groupErr != nil {
		groupErr = fmt.Errorf("failed to check workspace group roles: %w", groupErr)
	}

	ok, err := hasClusterWideAccess(ctx, c, userInfo)
	if ok {
		return nil
	}

	if err := errors.Join(groupErr, err); err != nil {
		return failedCheck(err)
	}
	return fmt.Errorf("only users with the 'admin' role defined in this workspace, as a member or through a group, can modify or delete it")
}

// failedCheck reports checks that could not be made, as the server's failure
// and not as a refusal. The admission handler answers with the first Kubernetes
// API error inside an error and drops the text around it, so the whole text
// goes into one such error.
func failedCheck(err error) error {
	return apierrors.NewInternalError(err)
}

// hasClusterWideAccess reports whether the cluster authorizer grants the user
// every verb on every resource in every group — what cluster-admin carries.
//
// Asking the API server, rather than enumerating ClusterRoleBindings locally,
// avoids caching cluster-wide RBAC in the operator's memory to answer one yes/no
// question, and recognises an equivalently-powerful role under another name —
// the local check only matched the ClusterRole literally named "cluster-admin".
func hasClusterWideAccess(ctx context.Context, c client.Client, userInfo authenticationv1.UserInfo) (bool, error) {
	extra := make(map[string]authorizationv1.ExtraValue, len(userInfo.Extra))
	for key, value := range userInfo.Extra {
		extra[key] = authorizationv1.ExtraValue(value)
	}

	// RBAC matches a wildcard request only against a wildcard rule, so this
	// resolves to "is this subject bound to something as broad as cluster-admin".
	review := &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   userInfo.Username,
			Groups: userInfo.Groups,
			UID:    userInfo.UID,
			Extra:  extra,
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Verb:     "*",
				Group:    "*",
				Resource: "*",
			},
		},
	}
	if err := c.Create(ctx, review); err != nil {
		return false, fmt.Errorf("failed to check cluster-wide access: %w", err)
	}
	return review.Status.Allowed, nil
}

func inPrivilegedGroup(userInfo authenticationv1.UserInfo) bool {
	for _, g := range userInfo.Groups {
		if slices.Contains(privilegedGroups, g) {
			return true
		}
	}
	return false
}

// ValidateNamespaceUniqueness ensures no other Workspace already claims the same
// target namespace, which would leave the second one stuck at Ready=False.
func ValidateNamespaceUniqueness(ctx context.Context, reader client.Reader, ws *tenantv1alpha1.Workspace) error {
	var list tenantv1alpha1.WorkspaceList
	if err := reader.List(ctx, &list); err != nil {
		return fmt.Errorf("failed to list workspaces for namespace uniqueness check: %w", err)
	}
	for i := range list.Items {
		existing := &list.Items[i]
		if existing.Name != ws.Name && existing.Spec.Namespace == ws.Spec.Namespace {
			return fmt.Errorf("namespace %q is already used by workspace %q", ws.Spec.Namespace, existing.Name)
		}
	}
	return nil
}

// ValidateWorkspaceName ensures the name can be used as a Kubernetes label value.
func ValidateWorkspaceName(name string) error {
	if len(name) > content.LabelValueMaxLength {
		return fmt.Errorf("workspace metadata.name must be no more than %d bytes", content.LabelValueMaxLength)
	}
	return nil
}

func isWorkspaceGroupAdmin(ctx context.Context, c client.Client, userInfo authenticationv1.UserInfo, workspace *tenantv1alpha1.Workspace) (bool, error) {
	hasAdminGroup := slices.ContainsFunc(workspace.Spec.Groups, func(g tenantv1alpha1.WorkspaceGroup) bool {
		return g.Role == tenantv1alpha1.MemberRoleAdmin
	})
	if !hasAdminGroup {
		return false, nil
	}

	prefix, err := OperatorGroupPrefix(ctx, c)
	if err != nil {
		return false, err
	}
	for _, subject := range roleSubjects(workspace, prefix)[tenantv1alpha1.MemberRoleAdmin] {
		if subject.Kind == rbacv1.GroupKind && slices.Contains(userInfo.Groups, subject.Name) {
			return true, nil
		}
	}
	return false, nil
}

func isWorkspaceAdmin(username string, workspace *tenantv1alpha1.Workspace) bool {
	for _, m := range workspace.Spec.Members {
		if m.Subject == username && m.Role == tenantv1alpha1.MemberRoleAdmin {
			return true
		}
	}
	return false
}

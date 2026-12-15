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

package workspace_test

import (
	"context"
	"fmt"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/validate/content"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	tenantv1alpha1 "github.com/otterscale/tenant-operator/api/v1alpha1"

	"github.com/otterscale/tenant-operator/internal/workspace"
)

func newWorkspace(members []tenantv1alpha1.WorkspaceMember) *tenantv1alpha1.Workspace {
	return newWorkspaceWithName("test-workspace", "test-ns", members)
}

func newWorkspaceWithName(name, namespace string, members []tenantv1alpha1.WorkspaceMember) *tenantv1alpha1.Workspace {
	labels := make(map[string]string, len(members))
	for _, m := range members {
		labels[workspace.UserLabelPrefix+m.Subject] = "true"
	}
	return &tenantv1alpha1.Workspace{
		Name:   name,
		Labels: labels,
		Spec: tenantv1alpha1.WorkspaceSpec{
			Namespace: namespace,
			Members:   members,
		},
	}
}

// newFakeClient stands in for the cluster authorizer: a SubjectAccessReview is
// answered "allowed" when its user, or any of its groups, appears in
// clusterWide. Everything else behaves as the normal fake.
//
// The production check is a wildcard SubjectAccessReview, so the fake only has
// to decide who the authorizer would wave through; it does not model RBAC.
func newFakeClient(clusterWide []string, objs ...runtime.Object) client.Client {
	s := runtime.NewScheme()
	_ = corev1.AddToScheme(s)
	_ = authorizationv1.AddToScheme(s)
	_ = tenantv1alpha1.AddToScheme(s)

	allowed := func(review *authorizationv1.SubjectAccessReview) bool {
		if slices.Contains(clusterWide, review.Spec.User) {
			return true
		}
		return slices.ContainsFunc(review.Spec.Groups, func(g string) bool {
			return slices.Contains(clusterWide, g)
		})
	}

	return fake.NewClientBuilder().
		WithScheme(s).
		WithRuntimeObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				review, ok := obj.(*authorizationv1.SubjectAccessReview)
				if !ok {
					return c.Create(ctx, obj, opts...)
				}
				review.Status.Allowed = allowed(review)
				return nil
			},
		}).
		Build()
}

var _ = Describe("AuthorizeCreation", func() {
	var (
		ctx context.Context
		c   client.Client
		ws  *tenantv1alpha1.Workspace
	)

	Context("role and identity checks", func() {
		BeforeEach(func() {
			ctx = context.Background()
			c = newFakeClient([]string{"super-admin"})
			ws = newWorkspace([]tenantv1alpha1.WorkspaceMember{
				{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "alice"},
				{Role: tenantv1alpha1.MemberRoleEdit, Subject: "bob"},
			})
		})

		DescribeTable("should allow or deny based on caller identity",
			func(user authenticationv1.UserInfo, shouldSucceed bool) {
				err := workspace.AuthorizeCreation(ctx, c, user, ws)
				if shouldSucceed {
					Expect(err).NotTo(HaveOccurred())
				} else {
					Expect(err).To(HaveOccurred())
				}
			},
			Entry("privileged group bypasses all checks",
				authenticationv1.UserInfo{Username: "any-user", Groups: []string{"system:masters"}}, true),
			Entry("creator listed as admin is allowed",
				authenticationv1.UserInfo{Username: "alice"}, true),
			Entry("user bound to cluster-admin is allowed even without admin role",
				authenticationv1.UserInfo{Username: "super-admin"}, true),
			Entry("creator listed as edit only is denied",
				authenticationv1.UserInfo{Username: "bob"}, false),
			Entry("creator not listed at all is denied",
				authenticationv1.UserInfo{Username: "mallory"}, false),
			Entry("non-privileged group does not help",
				authenticationv1.UserInfo{Username: "mallory", Groups: []string{"system:authenticated"}}, false),
		)

		// The creator vouches for the workspace's first admin; a group anyone
		// could later be added to does not.
		It("should deny a creator who is admin only through a group", func() {
			ws.Spec.Groups = []tenantv1alpha1.WorkspaceGroup{
				{Subject: "dev-admins", Role: tenantv1alpha1.MemberRoleAdmin},
			}

			err := workspace.AuthorizeCreation(ctx, c,
				authenticationv1.UserInfo{Username: "dave", Groups: []string{"oidc:dev-admins"}}, ws)
			Expect(err).To(MatchError(ContainSubstring("workspace creator must be listed as a member with the 'admin' role")))
		})
	})

})

var _ = Describe("AuthorizeModification", func() {
	var (
		ctx context.Context
		c   client.Client
		ws  *tenantv1alpha1.Workspace
	)

	Context("role and identity checks", func() {
		BeforeEach(func() {
			ctx = context.Background()
			// Cluster-wide access for a user, a group and a service account;
			// "viewer" is a user the authorizer knows but does not grant it to.
			c = newFakeClient([]string{
				"super-admin",
				"ops-team",
				"system:serviceaccount:ci:deployer",
			})
			ws = newWorkspace([]tenantv1alpha1.WorkspaceMember{
				{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "alice"},
				{Role: tenantv1alpha1.MemberRoleEdit, Subject: "bob"},
				{Role: tenantv1alpha1.MemberRoleView, Subject: "charlie"},
			})
		})

		DescribeTable("should allow or deny based on caller identity",
			func(user authenticationv1.UserInfo, shouldSucceed bool) {
				err := workspace.AuthorizeModification(ctx, c, user, ws)
				if shouldSucceed {
					Expect(err).NotTo(HaveOccurred())
				} else {
					Expect(err).To(HaveOccurred())
				}
			},
			// Privileged groups
			Entry("system:masters group is allowed",
				authenticationv1.UserInfo{Username: "any-user", Groups: []string{"system:masters"}}, true),
			Entry("kubeadm:cluster-admins group is allowed",
				authenticationv1.UserInfo{Username: "any-user", Groups: []string{"kubeadm:cluster-admins"}}, true),
			Entry("privileged group among other groups",
				authenticationv1.UserInfo{Username: "any-user", Groups: []string{"dev-team", "system:masters", "ops"}}, true),
			// Workspace admin
			Entry("workspace admin member is allowed",
				authenticationv1.UserInfo{Username: "alice"}, true),
			// Cluster-wide access, as answered by the authorizer
			Entry("user granted cluster-wide access is allowed",
				authenticationv1.UserInfo{Username: "super-admin"}, true),
			Entry("user whose group is granted cluster-wide access is allowed",
				authenticationv1.UserInfo{Username: "someone", Groups: []string{"ops-team"}}, true),
			Entry("service account granted cluster-wide access is allowed",
				authenticationv1.UserInfo{Username: "system:serviceaccount:ci:deployer"}, true),
			// Denied
			Entry("workspace edit member is denied",
				authenticationv1.UserInfo{Username: "bob"}, false),
			Entry("workspace view member is denied",
				authenticationv1.UserInfo{Username: "charlie"}, false),
			Entry("user without cluster-wide access is denied",
				authenticationv1.UserInfo{Username: "viewer"}, false),
			Entry("unknown user is denied",
				authenticationv1.UserInfo{Username: "mallory"}, false),
			Entry("empty username with no groups is denied",
				authenticationv1.UserInfo{}, false),
			Entry("non-privileged group is denied",
				authenticationv1.UserInfo{Username: "mallory", Groups: []string{"system:authenticated", "dev-team"}}, false),
		)
	})

	// Groups arrive in the caller's identity already prefixed (the OtterScale
	// server prepends "oidc:"), while spec.groups holds the bare names.
	Context("group roles", func() {
		BeforeEach(func() {
			ctx = context.Background()
			c = newFakeClient(nil)
			ws = newWorkspace([]tenantv1alpha1.WorkspaceMember{
				{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "alice"},
			})
			ws.Spec.Groups = []tenantv1alpha1.WorkspaceGroup{
				{Subject: "dev-admins", Role: tenantv1alpha1.MemberRoleAdmin},
				{Subject: "dev-team", Role: tenantv1alpha1.MemberRoleEdit},
				{Subject: "auditors", Role: tenantv1alpha1.MemberRoleView},
			}
		})

		DescribeTable("should allow or deny based on the caller's groups",
			func(user authenticationv1.UserInfo, shouldSucceed bool) {
				err := workspace.AuthorizeModification(ctx, c, user, ws)
				if shouldSucceed {
					Expect(err).NotTo(HaveOccurred())
				} else {
					Expect(err).To(HaveOccurred())
				}
			},
			Entry("member of an admin group is allowed",
				authenticationv1.UserInfo{Username: "dave", Groups: []string{"oidc:dev-admins"}}, true),
			Entry("admin group among other groups is allowed",
				authenticationv1.UserInfo{Username: "dave", Groups: []string{"system:authenticated", "oidc:dev-admins"}}, true),
			Entry("member of an edit group is denied",
				authenticationv1.UserInfo{Username: "dave", Groups: []string{"oidc:dev-team"}}, false),
			Entry("member of a view group is denied",
				authenticationv1.UserInfo{Username: "dave", Groups: []string{"oidc:auditors"}}, false),
			Entry("admin group name without the prefix is denied",
				authenticationv1.UserInfo{Username: "dave", Groups: []string{"dev-admins"}}, false),
			Entry("admin group name under another prefix is denied",
				authenticationv1.UserInfo{Username: "dave", Groups: []string{"corp-sso:dev-admins"}}, false),
			Entry("username equal to the admin group name is denied",
				authenticationv1.UserInfo{Username: "oidc:dev-admins"}, false),
		)

		// Only a Group subject of the admin RoleBinding stands for a group. A
		// personal admin whose subject reads like a prefixed group name is a User
		// subject, and admits nobody for belonging to a group of that name.
		It("should deny a caller whose group is named like a personal admin's subject", func() {
			ws = newWorkspace([]tenantv1alpha1.WorkspaceMember{
				{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "oidc:dev-team"},
			})
			// An unrelated admin group, so the group rule is in play at all.
			ws.Spec.Groups = []tenantv1alpha1.WorkspaceGroup{
				{Subject: "ops-leads", Role: tenantv1alpha1.MemberRoleAdmin},
			}

			err := workspace.AuthorizeModification(ctx, c,
				authenticationv1.UserInfo{Username: "dave", Groups: []string{"oidc:dev-team"}}, ws)
			Expect(err).To(MatchError(ContainSubstring("only users with the 'admin' role")))

			Expect(workspace.AuthorizeModification(ctx, c,
				authenticationv1.UserInfo{Username: "erin", Groups: []string{"oidc:ops-leads"}}, ws)).To(Succeed())
		})

		It("should match admin groups under the prefix set in the operator config", func() {
			c = newFakeClient(nil, &corev1.ConfigMap{
				Name:      workspace.OperatorConfigName,
				Namespace: workspace.OperatorNamespace,
				Data:      map[string]string{workspace.GroupPrefixKey: "corp-sso:"},
			})

			Expect(workspace.AuthorizeModification(ctx, c,
				authenticationv1.UserInfo{Username: "dave", Groups: []string{"corp-sso:dev-admins"}}, ws)).To(Succeed())
			Expect(workspace.AuthorizeModification(ctx, c,
				authenticationv1.UserInfo{Username: "dave", Groups: []string{"oidc:dev-admins"}}, ws)).NotTo(Succeed())
		})

		// Without the prefix the operator cannot tell whose groups match, so no
		// group admits anyone; the other ways in still work, and a workspace
		// with no admin group never needs the prefix at all.
		Context("when the operator config cannot be read", func() {
			BeforeEach(func() {
				c = interceptor.NewClient(newFakeClient([]string{"super-admin"}).(client.WithWatch), interceptor.Funcs{
					Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*corev1.ConfigMap); ok {
							return fmt.Errorf("connection refused")
						}
						return cl.Get(ctx, key, obj, opts...)
					},
				})
			})

			It("should deny a member of an admin group, reporting the read error", func() {
				err := workspace.AuthorizeModification(ctx, c,
					authenticationv1.UserInfo{Username: "dave", Groups: []string{"oidc:dev-admins"}}, ws)
				Expect(err).To(MatchError(ContainSubstring("connection refused")))
			})

			It("should still allow a user granted cluster-wide access", func() {
				Expect(workspace.AuthorizeModification(ctx, c,
					authenticationv1.UserInfo{Username: "super-admin"}, ws)).To(Succeed())
			})

			It("should still allow an admin member", func() {
				Expect(workspace.AuthorizeModification(ctx, c,
					authenticationv1.UserInfo{Username: "alice"}, ws)).To(Succeed())
			})

			It("should not read the config for a workspace without an admin group", func() {
				ws.Spec.Groups = ws.Spec.Groups[1:]
				err := workspace.AuthorizeModification(ctx, c,
					authenticationv1.UserInfo{Username: "dave", Groups: []string{"oidc:dev-admins"}}, ws)
				Expect(err).To(MatchError(ContainSubstring("only users with the 'admin' role")))
			})
		})

		It("should tell a denied caller that an admin group also counts", func() {
			err := workspace.AuthorizeModification(ctx, c,
				authenticationv1.UserInfo{Username: "dave", Groups: []string{"oidc:dev-team"}}, ws)
			Expect(err).To(MatchError(ContainSubstring("only users with the 'admin' role")))
			Expect(err).To(MatchError(ContainSubstring("group")))
		})
	})

	Context("with empty members", func() {
		BeforeEach(func() {
			ctx = context.Background()
			c = newFakeClient(nil)
			ws = newWorkspace(nil)
		})

		It("should deny a regular user", func() {
			err := workspace.AuthorizeModification(ctx, c, authenticationv1.UserInfo{Username: "alice"}, ws)
			Expect(err).To(HaveOccurred())
		})

		It("should allow a privileged user", func() {
			err := workspace.AuthorizeModification(ctx, c, authenticationv1.UserInfo{
				Username: "admin",
				Groups:   []string{"system:masters"},
			}, ws)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	// The authorizer is the only source of truth now, so a caller it denies is
	// denied however the cluster's RBAC happens to be shaped.
	Context("authorizer failures", func() {
		It("should deny a user the authorizer does not grant cluster-wide access", func() {
			err := workspace.AuthorizeModification(context.Background(), newFakeClient([]string{"someone-else"}),
				authenticationv1.UserInfo{Username: "tricky-user"}, newWorkspace(nil))
			Expect(err).To(HaveOccurred())
		})
	})
})

var _ = Describe("ValidateNamespaceUniqueness", func() {
	var (
		ctx    context.Context
		reader client.Reader
	)

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("should allow creation when no other workspace uses the namespace", func() {
		reader = newFakeClient(nil,
			newWorkspaceWithName("ws-other", "ns-other", []tenantv1alpha1.WorkspaceMember{
				{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "alice"},
			}),
		)
		ws := newWorkspaceWithName("ws-new", "ns-new", []tenantv1alpha1.WorkspaceMember{
			{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "bob"},
		})

		err := workspace.ValidateNamespaceUniqueness(ctx, reader, ws)
		Expect(err).NotTo(HaveOccurred())
	})

	It("should deny creation when another workspace already uses the namespace", func() {
		reader = newFakeClient(nil,
			newWorkspaceWithName("ws-existing", "shared-ns", []tenantv1alpha1.WorkspaceMember{
				{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "alice"},
			}),
		)
		ws := newWorkspaceWithName("ws-conflict", "shared-ns", []tenantv1alpha1.WorkspaceMember{
			{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "bob"},
		})

		err := workspace.ValidateNamespaceUniqueness(ctx, reader, ws)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(`namespace "shared-ns" is already used by workspace "ws-existing"`))
	})

	It("should not conflict with itself (same name)", func() {
		reader = newFakeClient(nil,
			newWorkspaceWithName("ws-self", "ns-self", []tenantv1alpha1.WorkspaceMember{
				{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "alice"},
			}),
		)
		ws := newWorkspaceWithName("ws-self", "ns-self", []tenantv1alpha1.WorkspaceMember{
			{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "alice"},
		})

		err := workspace.ValidateNamespaceUniqueness(ctx, reader, ws)
		Expect(err).NotTo(HaveOccurred())
	})

	It("should allow creation when no workspaces exist", func() {
		reader = newFakeClient(nil)
		ws := newWorkspaceWithName("ws-first", "ns-first", []tenantv1alpha1.WorkspaceMember{
			{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "alice"},
		})

		err := workspace.ValidateNamespaceUniqueness(ctx, reader, ws)
		Expect(err).NotTo(HaveOccurred())
	})
})

var _ = Describe("ValidateNamespaceAvailable", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	newNamespace := func(name string) *corev1.Namespace {
		return &corev1.Namespace{Name: name}
	}

	It("should allow a namespace nothing has created yet", func() {
		reader := newFakeClient(nil, newNamespace("someone-elses-ns"))
		ws := newWorkspaceWithName("ws-new", "ns-free", nil)

		Expect(workspace.ValidateNamespaceAvailable(ctx, reader, ws)).To(Succeed())
	})

	// Admitting this would produce a NamespaceConflictError on every reconcile,
	// with no way out: reconcile will not adopt the namespace and spec.namespace
	// is immutable. The rejection has to happen here or not at all.
	It("should deny a namespace that already exists", func() {
		reader := newFakeClient(nil, newNamespace("taken-ns"))
		ws := newWorkspaceWithName("ws-new", "taken-ns", nil)

		err := workspace.ValidateNamespaceAvailable(ctx, reader, ws)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(`namespace "taken-ns" already exists`))
		Expect(err.Error()).To(ContainSubstring("spec.namespace"), "the message should say how to proceed")
	})

	It("should allow when the cluster has no namespaces at all", func() {
		reader := newFakeClient(nil)
		ws := newWorkspaceWithName("ws-first", "ns-first", nil)

		Expect(workspace.ValidateNamespaceAvailable(ctx, reader, ws)).To(Succeed())
	})

	// A restored namespace (Velero strips ownerReferences, keeps labels) is the
	// reconciler's adoption case; admission must let the restored Workspace
	// through so reconcile can re-own it.
	It("should allow an ownerless namespace carrying the workspace's identity labels", func() {
		restored := newNamespace("restored-ns")
		restored.Labels = workspace.LabelsForWorkspace("ws-restored", "old-version")
		reader := newFakeClient(nil, restored)
		ws := newWorkspaceWithName("ws-restored", "restored-ns", nil)

		Expect(workspace.ValidateNamespaceAvailable(ctx, reader, ws)).To(Succeed())
	})

	It("should deny an adoptable namespace that is terminating", func() {
		terminating := newNamespace("restored-ns")
		terminating.Labels = workspace.LabelsForWorkspace("ws-restored", "old-version")
		now := metav1.Now()
		terminating.DeletionTimestamp = &now
		terminating.Finalizers = []string{"kubernetes"}
		reader := newFakeClient(nil, terminating)
		ws := newWorkspaceWithName("ws-restored", "restored-ns", nil)

		err := workspace.ValidateNamespaceAvailable(ctx, reader, ws)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(`namespace "restored-ns" is terminating`))
	})

	It("should deny an ownerless namespace labeled for another workspace", func() {
		restored := newNamespace("restored-ns")
		restored.Labels = workspace.LabelsForWorkspace("ws-other", "old-version")
		reader := newFakeClient(nil, restored)
		ws := newWorkspaceWithName("ws-restored", "restored-ns", nil)

		err := workspace.ValidateNamespaceAvailable(ctx, reader, ws)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(`namespace "restored-ns" already exists`))
	})

	It("should deny a labeled namespace that is owned by something else", func() {
		owned := newNamespace("restored-ns")
		owned.Labels = workspace.LabelsForWorkspace("ws-restored", "old-version")
		owned.OwnerReferences = []metav1.OwnerReference{
			{APIVersion: "v1", Kind: "Pod", Name: "x", UID: "someone-else"},
		}
		reader := newFakeClient(nil, owned)
		ws := newWorkspaceWithName("ws-restored", "restored-ns", nil)

		Expect(workspace.ValidateNamespaceAvailable(ctx, reader, ws)).To(HaveOccurred())
	})
})

var _ = Describe("ValidateWorkspaceName", func() {
	It("should allow a name shorter than the label value limit", func() {
		err := workspace.ValidateWorkspaceName(strings.Repeat("a", content.LabelValueMaxLength-1))
		Expect(err).NotTo(HaveOccurred())
	})

	It("should allow a name at the label value limit", func() {
		err := workspace.ValidateWorkspaceName(strings.Repeat("a", content.LabelValueMaxLength))
		Expect(err).NotTo(HaveOccurred())
	})

	It("should deny a name longer than the label value limit", func() {
		err := workspace.ValidateWorkspaceName(strings.Repeat("a", content.LabelValueMaxLength+1))
		Expect(err).To(MatchError(fmt.Sprintf(
			"workspace metadata.name must be no more than %d bytes", content.LabelValueMaxLength)))
	})
})

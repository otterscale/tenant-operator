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

package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	tenantv1alpha1 "github.com/otterscale/tenant-operator/api/v1alpha1"
	rbacv1 "k8s.io/api/rbac/v1"
)

var _ = Describe("Workspace Controller - CEL Validation", func() {
	const (
		timeout  = time.Second * 10
		interval = time.Millisecond * 250
	)

	var (
		ctx          context.Context
		workspace    *tenantv1alpha1.Workspace
		resourceName string
	)

	BeforeEach(func() {
		ctx = context.Background()
		resourceName = string(uuid.NewUUID())
	})

	AfterEach(func() {
		if workspace != nil {
			nsName := types.NamespacedName{Name: resourceName}
			if err := k8sClient.Get(ctx, nsName, workspace); err == nil {
				Expect(k8sClient.Delete(ctx, workspace)).To(Succeed())
				Eventually(func() bool {
					return errors.IsNotFound(k8sClient.Get(ctx, nsName, workspace))
				}, timeout, interval).Should(BeTrue())
			}
		}
	})

	createImpersonatedClient := func(user string, groups []string) client.Client {
		cfgCopy := *cfg
		if groups == nil {
			groups = []string{"system:authenticated"}
		}
		cfgCopy.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: groups}
		c, err := client.New(&cfgCopy, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		return c
	}

	Context("Sample", func() {
		It("should be accepted as it is, with no field the API does not know", func() {
			manifest, err := os.ReadFile(filepath.Join("..", "..", "config", "samples", "tenant_v1alpha1_workspace.yaml"))
			Expect(err).NotTo(HaveOccurred())
			var sample unstructured.Unstructured
			Expect(yaml.Unmarshal(manifest, &sample.Object)).To(Succeed())

			strict := client.WithFieldValidation(k8sClient, metav1.FieldValidationStrict)
			Expect(strict.Create(ctx, &sample, client.DryRunAll)).To(Succeed())
		})
	})

	Context("Admission Policy - Create Authorization", func() {
		It("should allow creation when creator is listed as admin", func() {
			userClient := createImpersonatedClient("alice", nil)
			workspace = &tenantv1alpha1.Workspace{
				Name: resourceName,
				Spec: tenantv1alpha1.WorkspaceSpec{
					Namespace: string(uuid.NewUUID()),
					Members: []tenantv1alpha1.WorkspaceMember{
						{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "alice"},
					},
				},
			}
			Expect(userClient.Create(ctx, workspace)).To(Succeed())
		})

		It("should deny creation when creator is not listed as admin", func() {
			userClient := createImpersonatedClient("mallory", nil)
			workspace = &tenantv1alpha1.Workspace{
				Name: resourceName,
				Spec: tenantv1alpha1.WorkspaceSpec{
					Namespace: string(uuid.NewUUID()),
					Members: []tenantv1alpha1.WorkspaceMember{
						{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "someone-else"},
					},
				},
			}
			err := userClient.Create(ctx, workspace)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("workspace creator must be listed as a member with the 'admin' role"))
		})

		It("should deny creation when creator is listed as edit only", func() {
			userClient := createImpersonatedClient("bob", nil)
			workspace = &tenantv1alpha1.Workspace{
				Name: resourceName,
				Spec: tenantv1alpha1.WorkspaceSpec{
					Namespace: string(uuid.NewUUID()),
					Members: []tenantv1alpha1.WorkspaceMember{
						{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "someone-else"},
						{Role: tenantv1alpha1.MemberRoleEdit, Subject: "bob"},
					},
				},
			}
			err := userClient.Create(ctx, workspace)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("workspace creator must be listed as a member with the 'admin' role"))
		})

		It("should allow system:masters to create workspace for others", func() {
			masterClient := createImpersonatedClient("cluster-admin", []string{"system:masters"})
			workspace = &tenantv1alpha1.Workspace{
				Name: resourceName,
				Spec: tenantv1alpha1.WorkspaceSpec{
					Namespace: string(uuid.NewUUID()),
					Members: []tenantv1alpha1.WorkspaceMember{
						{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "someone-else"},
					},
				},
			}
			Expect(masterClient.Create(ctx, workspace)).To(Succeed())
		})

		It("should allow user bound to cluster-admin ClusterRole to create workspace for others", func() {
			binding := &rbacv1.ClusterRoleBinding{
				Name: "test-cluster-admin-create-" + resourceName,
				RoleRef: rbacv1.RoleRef{
					APIGroup: rbacv1.GroupName,
					Kind:     "ClusterRole",
					Name:     "cluster-admin",
				},
				Subjects: []rbacv1.Subject{
					{Kind: rbacv1.UserKind, Name: "cluster-admin-user", APIGroup: rbacv1.GroupName},
				},
			}
			Expect(k8sClient.Create(ctx, binding)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, binding) }()

			caClient := createImpersonatedClient("cluster-admin-user", nil)
			workspace = &tenantv1alpha1.Workspace{
				Name: resourceName,
				Spec: tenantv1alpha1.WorkspaceSpec{
					Namespace: string(uuid.NewUUID()),
					Members: []tenantv1alpha1.WorkspaceMember{
						{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "someone-else"},
					},
				},
			}
			Expect(caClient.Create(ctx, workspace)).To(Succeed())
		})

		It("should deny creation when another workspace already uses the same namespace", func() {
			sharedNS := string(uuid.NewUUID())

			firstWS := &tenantv1alpha1.Workspace{
				Name: resourceName,
				Spec: tenantv1alpha1.WorkspaceSpec{
					Namespace: sharedNS,
					Members: []tenantv1alpha1.WorkspaceMember{
						{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "alice"},
					},
				},
			}
			aliceClient := createImpersonatedClient("alice", nil)
			Expect(aliceClient.Create(ctx, firstWS)).To(Succeed())
			workspace = firstWS

			secondName := string(uuid.NewUUID())
			secondWS := &tenantv1alpha1.Workspace{
				Name: secondName,
				Spec: tenantv1alpha1.WorkspaceSpec{
					Namespace: sharedNS,
					Members: []tenantv1alpha1.WorkspaceMember{
						{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "bob"},
					},
				},
			}
			bobClient := createImpersonatedClient("bob", nil)
			err := bobClient.Create(ctx, secondWS)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("is already used by workspace"))
		})
	})

	Context("Admission Policy - Update/Delete Authorization", func() {
		BeforeEach(func() {
			workspace = &tenantv1alpha1.Workspace{
				Name: resourceName,
				Spec: tenantv1alpha1.WorkspaceSpec{
					Namespace: string(uuid.NewUUID()),
					Members: []tenantv1alpha1.WorkspaceMember{
						{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "admin-user"},
					},
				},
			}
			Expect(k8sClient.Create(ctx, workspace)).To(Succeed())
		})

		It("should allow system:masters to update workspace", func() {
			masterClient := createImpersonatedClient("cluster-admin", []string{"system:masters"})

			nsName := types.NamespacedName{Name: resourceName}
			var w tenantv1alpha1.Workspace
			Expect(k8sClient.Get(ctx, nsName, &w)).To(Succeed())

			w.Spec.NetworkIsolation.Enabled = true
			Expect(masterClient.Update(ctx, &w)).To(Succeed())
		})

		It("should deny non-admin user updates", func() {
			nonAdminClient := createImpersonatedClient("random-user", []string{"system:authenticated"})

			nsName := types.NamespacedName{Name: resourceName}
			var w tenantv1alpha1.Workspace
			Expect(k8sClient.Get(ctx, nsName, &w)).To(Succeed())

			w.Spec.NetworkIsolation.Enabled = true
			err := nonAdminClient.Update(ctx, &w)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("only users with the 'admin' role"))
		})

		It("should allow admin user defined in workspace to update", func() {
			adminClient := createImpersonatedClient("admin-user", []string{"system:authenticated"})

			nsName := types.NamespacedName{Name: resourceName}
			var w tenantv1alpha1.Workspace
			Expect(k8sClient.Get(ctx, nsName, &w)).To(Succeed())

			w.Spec.NetworkIsolation.Enabled = true
			Expect(adminClient.Update(ctx, &w)).To(Succeed())
		})

		It("should allow user bound to cluster-admin ClusterRole to update workspace", func() {
			binding := &rbacv1.ClusterRoleBinding{
				Name: "test-cluster-admin-" + resourceName,
				RoleRef: rbacv1.RoleRef{
					APIGroup: rbacv1.GroupName,
					Kind:     "ClusterRole",
					Name:     "cluster-admin",
				},
				Subjects: []rbacv1.Subject{
					{Kind: rbacv1.UserKind, Name: "cluster-admin-user", APIGroup: rbacv1.GroupName},
				},
			}
			Expect(k8sClient.Create(ctx, binding)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, binding) }()

			caClient := createImpersonatedClient("cluster-admin-user", []string{"system:authenticated"})

			nsName := types.NamespacedName{Name: resourceName}
			var w tenantv1alpha1.Workspace
			Expect(k8sClient.Get(ctx, nsName, &w)).To(Succeed())

			w.Spec.NetworkIsolation.Enabled = true
			Expect(caClient.Update(ctx, &w)).To(Succeed())
		})

		It("should allow workspace admin to delete workspace", func() {
			adminClient := createImpersonatedClient("admin-user", []string{"system:authenticated"})

			nsName := types.NamespacedName{Name: resourceName}
			var w tenantv1alpha1.Workspace
			Expect(k8sClient.Get(ctx, nsName, &w)).To(Succeed())

			Expect(adminClient.Delete(ctx, &w)).To(Succeed())

			// Already gone; keep AfterEach from deleting it again.
			workspace = nil
		})

		It("should deny non-admin user from deleting workspace", func() {
			nonAdminClient := createImpersonatedClient("random-user", []string{"system:authenticated"})

			nsName := types.NamespacedName{Name: resourceName}
			var w tenantv1alpha1.Workspace
			Expect(k8sClient.Get(ctx, nsName, &w)).To(Succeed())

			err := nonAdminClient.Delete(ctx, &w)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("only users with the 'admin' role"))
		})

		It("should allow system:masters to delete workspace", func() {
			masterClient := createImpersonatedClient("cluster-admin", []string{"system:masters"})

			nsName := types.NamespacedName{Name: resourceName}
			var w tenantv1alpha1.Workspace
			Expect(k8sClient.Get(ctx, nsName, &w)).To(Succeed())

			Expect(masterClient.Delete(ctx, &w)).To(Succeed())

			workspace = nil
		})
	})

	Context("Admission Policy - Update/Delete Authorization through a group", func() {
		var (
			groupAdminClient  client.Client
			groupEditorClient client.Client
		)

		BeforeEach(func() {
			workspace = &tenantv1alpha1.Workspace{
				Name: resourceName,
				Spec: tenantv1alpha1.WorkspaceSpec{
					Namespace: string(uuid.NewUUID()),
					Members: []tenantv1alpha1.WorkspaceMember{
						{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "admin-user"},
					},
					Groups: []tenantv1alpha1.WorkspaceGroup{
						{Subject: adminGroupID, Role: tenantv1alpha1.MemberRoleAdmin},
						{Subject: editGroupID, Role: tenantv1alpha1.MemberRoleEdit},
					},
				},
			}
			Expect(k8sClient.Create(ctx, workspace)).To(Succeed())

			groupAdminClient = createImpersonatedClient("dave", []string{"system:authenticated", adminGroupID})
			groupEditorClient = createImpersonatedClient("dave", []string{"system:authenticated", editGroupID})
		})

		It("should allow a member of an admin group to update workspace", func() {
			var w tenantv1alpha1.Workspace
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: resourceName}, &w)).To(Succeed())

			w.Spec.NetworkIsolation.Enabled = true
			Expect(groupAdminClient.Update(ctx, &w)).To(Succeed())
		})

		It("should allow a member of an admin group to delete workspace", func() {
			var w tenantv1alpha1.Workspace
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: resourceName}, &w)).To(Succeed())

			Expect(groupAdminClient.Delete(ctx, &w)).To(Succeed())

			workspace = nil
		})

		It("should deny a member of an edit group from updating workspace", func() {
			var w tenantv1alpha1.Workspace
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: resourceName}, &w)).To(Succeed())

			w.Spec.NetworkIsolation.Enabled = true
			err := groupEditorClient.Update(ctx, &w)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("only users with the 'admin' role"))
		})

		It("should deny a member of an edit group from deleting workspace", func() {
			var w tenantv1alpha1.Workspace
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: resourceName}, &w)).To(Succeed())

			err := groupEditorClient.Delete(ctx, &w)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("only users with the 'admin' role"))
		})
	})

	Context("CRD CEL Validations", func() {
		It("should reject a Workspace with no admin member", func() {
			workspace = &tenantv1alpha1.Workspace{
				Name: resourceName,
				Spec: tenantv1alpha1.WorkspaceSpec{
					Namespace: string(uuid.NewUUID()),
					Members: []tenantv1alpha1.WorkspaceMember{
						{Role: tenantv1alpha1.MemberRoleView, Subject: "view-user"},
					},
				},
			}
			err := k8sClient.Create(ctx, workspace)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("at least one workspace member must have role 'admin'"))
		})

		It("should reject a reserved namespace", func() {
			workspace = &tenantv1alpha1.Workspace{
				Name: resourceName,
				Spec: tenantv1alpha1.WorkspaceSpec{
					Namespace: "kube-system",
					Members: []tenantv1alpha1.WorkspaceMember{
						{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "admin-user"},
					},
				},
			}
			err := k8sClient.Create(ctx, workspace)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("namespace is reserved and cannot be used for a workspace"))
		})

		It("should reject invalid allowedNamespaces entries", func() {
			workspace = &tenantv1alpha1.Workspace{
				Name: resourceName,
				Spec: tenantv1alpha1.WorkspaceSpec{
					Namespace: string(uuid.NewUUID()),
					Members: []tenantv1alpha1.WorkspaceMember{
						{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "admin-user"},
					},
					NetworkIsolation: tenantv1alpha1.NetworkIsolationSpec{
						Enabled:           true,
						AllowedNamespaces: []string{"BAD_NAMESPACE"},
					},
				},
			}
			err := k8sClient.Create(ctx, workspace)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.networkIsolation.allowedNamespaces[0]"))
			Expect(err.Error()).To(ContainSubstring("should match '^([a-z0-9]"))
		})
	})

	Context("CRD Group List Validations", func() {
		workspaceWithGroups := func(groups ...tenantv1alpha1.WorkspaceGroup) *tenantv1alpha1.Workspace {
			return &tenantv1alpha1.Workspace{
				Name: resourceName,
				Spec: tenantv1alpha1.WorkspaceSpec{
					Namespace: string(uuid.NewUUID()),
					Members: []tenantv1alpha1.WorkspaceMember{
						{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "admin-user"},
					},
					Groups: groups,
				},
			}
		}

		It("should accept group ids with any display name, or none", func() {
			workspace = workspaceWithGroups(
				tenantv1alpha1.WorkspaceGroup{Subject: adminGroupID, Role: tenantv1alpha1.MemberRoleAdmin},
				tenantv1alpha1.WorkspaceGroup{Subject: editGroupID, Role: tenantv1alpha1.MemberRoleEdit, Name: new("R&D Team/中文_01")},
				tenantv1alpha1.WorkspaceGroup{Subject: viewGroupID, Role: tenantv1alpha1.MemberRoleView, Name: new("")},
			)
			Expect(k8sClient.Create(ctx, workspace)).To(Succeed())

			var stored tenantv1alpha1.Workspace
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: resourceName}, &stored)).To(Succeed())
			Expect(stored.Spec.Groups).To(Equal(workspace.Spec.Groups))
			Expect(stored.Spec.Groups[1].Name).To(HaveValue(Equal("R&D Team/中文_01")))
		})

		It("should accept two groups with the same display name", func() {
			workspace = workspaceWithGroups(
				tenantv1alpha1.WorkspaceGroup{Subject: editGroupID, Role: tenantv1alpha1.MemberRoleEdit, Name: new("dev-team")},
				tenantv1alpha1.WorkspaceGroup{Subject: viewGroupID, Role: tenantv1alpha1.MemberRoleView, Name: new("dev-team")},
			)
			Expect(k8sClient.Create(ctx, workspace)).To(Succeed())
		})

		const subjectRule = "group subject must be the id of a Keycloak group, a lowercase UUID such as"

		DescribeTable("should reject a group subject that is not a group id, naming the entry and what to enter",
			func(subject string) {
				workspace = workspaceWithGroups(
					tenantv1alpha1.WorkspaceGroup{Subject: adminGroupID, Role: tenantv1alpha1.MemberRoleAdmin},
					tenantv1alpha1.WorkspaceGroup{Subject: subject, Role: tenantv1alpha1.MemberRoleView, Name: new("dev-team")},
				)
				err := k8sClient.Create(ctx, workspace)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("spec.groups[1].subject"))
				Expect(err.Error()).To(ContainSubstring(subjectRule))
			},
			Entry("the cluster's superuser group", "system:masters"),
			Entry("the cluster's group of everyone signed in", "system:authenticated"),
			Entry("a client role as the cluster knows it", "oidc:admin"),
			Entry("a group id with the client role prefix", "oidc:"+editGroupID),
			Entry("a group name", "dev-team"),
			Entry("a group path", "/dev-team"),
			Entry("the longest name Keycloak accepts", strings.Repeat("g", 255)),
			Entry("an uppercase id", strings.ToUpper(editGroupID)),
			Entry("an id with its last digit missing", editGroupID[:35]),
			Entry("an id with a letter that is no hex digit", "g"+editGroupID[1:]),
			Entry("an id without hyphens", strings.ReplaceAll(editGroupID, "-", "")),
			Entry("an id with more after it", editGroupID+"0"),
			Entry("an id with more before it", "0"+editGroupID),
			Entry("an id with a trailing newline", editGroupID+"\n"),
			Entry("an id on the second line", "system:masters\n"+editGroupID),
			Entry("nothing", ""),
		)

		It("should reject an update that turns a group id into something else", func() {
			workspace = workspaceWithGroups(
				tenantv1alpha1.WorkspaceGroup{Subject: editGroupID, Role: tenantv1alpha1.MemberRoleEdit},
			)
			Expect(k8sClient.Create(ctx, workspace)).To(Succeed())

			workspace.Spec.Groups[0].Subject = "system:authenticated"
			err := k8sClient.Update(ctx, workspace)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.groups[0].subject"))
			Expect(err.Error()).To(ContainSubstring(subjectRule))
		})

		It("should reject a group role other than admin, edit or view, naming the entry", func() {
			workspace = workspaceWithGroups(
				tenantv1alpha1.WorkspaceGroup{Subject: adminGroupID, Role: tenantv1alpha1.MemberRoleAdmin},
				tenantv1alpha1.WorkspaceGroup{Subject: editGroupID, Role: "owner"},
			)
			err := k8sClient.Create(ctx, workspace)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.groups[1].role"))
			Expect(err.Error()).To(ContainSubstring(`Unsupported value: "owner"`))
		})

		It("should accept 256 groups and reject one more", func() {
			groups := make([]tenantv1alpha1.WorkspaceGroup, 257)
			for i := range groups {
				groups[i] = tenantv1alpha1.WorkspaceGroup{
					Subject: fmt.Sprintf("%08x-0000-4000-8000-000000000000", i), Role: tenantv1alpha1.MemberRoleView,
				}
			}
			workspace = workspaceWithGroups(groups...)
			err := k8sClient.Create(ctx, workspace)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.groups"))
			Expect(err.Error()).To(ContainSubstring("must have at most 256 items"))

			workspace = workspaceWithGroups(groups[:256]...)
			Expect(k8sClient.Create(ctx, workspace)).To(Succeed())
		})

		It("should reject a group id listed twice whatever the names are, naming the duplicate", func() {
			workspace = workspaceWithGroups(
				tenantv1alpha1.WorkspaceGroup{Subject: editGroupID, Role: tenantv1alpha1.MemberRoleEdit, Name: new("dev-team")},
				tenantv1alpha1.WorkspaceGroup{Subject: editGroupID, Role: tenantv1alpha1.MemberRoleView, Name: new("auditors")},
			)
			err := k8sClient.Create(ctx, workspace)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.groups[1]"))
			Expect(err.Error()).To(ContainSubstring("Duplicate value"))
			Expect(err.Error()).To(ContainSubstring(editGroupID))
		})

		It("should reject an update that lists a group id twice", func() {
			workspace = workspaceWithGroups(
				tenantv1alpha1.WorkspaceGroup{Subject: editGroupID, Role: tenantv1alpha1.MemberRoleEdit},
			)
			Expect(k8sClient.Create(ctx, workspace)).To(Succeed())

			workspace.Spec.Groups = append(workspace.Spec.Groups,
				tenantv1alpha1.WorkspaceGroup{Subject: editGroupID, Role: tenantv1alpha1.MemberRoleAdmin})
			err := k8sClient.Update(ctx, workspace)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("Duplicate value"))
		})

		It("should reject a Workspace whose only admin is a group", func() {
			workspace = workspaceWithGroups(
				tenantv1alpha1.WorkspaceGroup{Subject: adminGroupID, Role: tenantv1alpha1.MemberRoleAdmin},
			)
			workspace.Spec.Members = []tenantv1alpha1.WorkspaceMember{
				{Role: tenantv1alpha1.MemberRoleView, Subject: "view-user"},
			}
			err := k8sClient.Create(ctx, workspace)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("at least one workspace member must have role 'admin'"))
		})
	})

})

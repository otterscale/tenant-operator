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
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	tenantv1alpha1 "github.com/otterscale/tenant-operator/api/v1alpha1"
	"github.com/otterscale/tenant-operator/internal/workspace"
)

// newNamespaceReader returns a reader holding exactly the named Namespaces, so
// a spec can say which generated names are already taken.
func newNamespaceReader(names ...string) client.Reader {
	s := runtime.NewScheme()
	Expect(corev1.AddToScheme(s)).To(Succeed())

	existing := make([]runtime.Object, 0, len(names))
	for _, name := range names {
		existing = append(existing, &corev1.Namespace{Name: name})
	}
	return fake.NewClientBuilder().WithScheme(s).WithRuntimeObjects(existing...).Build()
}

// rejectFirstReader reports the first n names it is asked about as taken and
// every later one as free, recording what it was asked. That makes the retry
// observable, in a name space too large to collide in on purpose.
type rejectFirstReader struct {
	client.Reader
	remaining int
	asked     []string
}

func (r *rejectFirstReader) Get(_ context.Context, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	r.asked = append(r.asked, key.Name)
	if r.remaining > 0 {
		r.remaining--
		return nil // found — the name is taken
	}
	return apierrors.NewNotFound(corev1.Resource("namespaces"), key.Name)
}

var _ = Describe("Workspace Webhook", func() {
	var (
		obj       *tenantv1alpha1.Workspace
		defaulter WorkspaceCustomDefaulter
	)

	BeforeEach(func() {
		obj = &tenantv1alpha1.Workspace{
			Name: "test-workspace",
			Spec: tenantv1alpha1.WorkspaceSpec{
				Namespace: "test-ns",
				Members: []tenantv1alpha1.WorkspaceMember{
					{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "admin-user"},
				},
			},
		}
		defaulter = WorkspaceCustomDefaulter{Reader: newNamespaceReader()}
	})

	Context("Namespace Label", func() {
		It("should mirror an explicit spec.namespace as a label", func() {
			Expect(defaulter.Default(context.Background(), obj)).To(Succeed())

			Expect(obj.Labels).To(HaveKeyWithValue(workspace.LabelWorkspaceNamespace, "test-ns"))
		})

		It("should mirror a generated spec.namespace as a label", func() {
			obj.Spec.Namespace = ""

			Expect(defaulter.Default(context.Background(), obj)).To(Succeed())

			Expect(obj.Spec.Namespace).NotTo(BeEmpty())
			Expect(obj.Labels).To(HaveKeyWithValue(workspace.LabelWorkspaceNamespace, obj.Spec.Namespace))
		})
	})

	Context("Member Label Synchronization", func() {
		It("should mirror member subjects as labels on create", func() {
			obj.Spec.Members = []tenantv1alpha1.WorkspaceMember{
				{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "admin-user"},
				{Role: tenantv1alpha1.MemberRoleView, Subject: "view-user"},
			}

			Expect(defaulter.Default(context.Background(), obj)).To(Succeed())

			Expect(obj.Labels).To(HaveKeyWithValue(workspace.UserLabelPrefix+"admin-user", "true"))
			Expect(obj.Labels).To(HaveKeyWithValue(workspace.UserLabelPrefix+"view-user", "true"))
		})

		It("should not mirror group subjects", func() {
			const groupID = "3f2b8c1e-7a4d-4e9b-9c65-0d1e2f3a4b5c"
			obj.Spec.Members = []tenantv1alpha1.WorkspaceMember{
				{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "admin-user"},
			}
			obj.Spec.Groups = []tenantv1alpha1.WorkspaceGroup{
				{Role: tenantv1alpha1.MemberRoleEdit, Subject: groupID},
			}

			Expect(defaulter.Default(context.Background(), obj)).To(Succeed())

			Expect(obj.Labels).To(HaveKeyWithValue(workspace.UserLabelPrefix+"admin-user", "true"))
			Expect(obj.Labels).NotTo(HaveKey(workspace.UserLabelPrefix + groupID))
		})

		It("should remove stale user labels when members are removed", func() {
			obj.Labels = map[string]string{
				workspace.UserLabelPrefix + "admin-user":   "true",
				workspace.UserLabelPrefix + "removed-user": "true",
			}
			obj.Spec.Members = []tenantv1alpha1.WorkspaceMember{
				{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "admin-user"},
			}

			Expect(defaulter.Default(context.Background(), obj)).To(Succeed())

			Expect(obj.Labels).To(HaveKeyWithValue(workspace.UserLabelPrefix+"admin-user", "true"))
			Expect(obj.Labels).NotTo(HaveKey(workspace.UserLabelPrefix + "removed-user"))
		})

		It("should correctly sync labels when member list is completely replaced", func() {
			obj.Labels = map[string]string{
				workspace.UserLabelPrefix + "old-admin": "true",
				workspace.UserLabelPrefix + "old-view":  "true",
			}
			obj.Spec.Members = []tenantv1alpha1.WorkspaceMember{
				{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "new-admin"},
				{Role: tenantv1alpha1.MemberRoleEdit, Subject: "new-editor"},
			}

			Expect(defaulter.Default(context.Background(), obj)).To(Succeed())

			Expect(obj.Labels).To(HaveKeyWithValue(workspace.UserLabelPrefix+"new-admin", "true"))
			Expect(obj.Labels).To(HaveKeyWithValue(workspace.UserLabelPrefix+"new-editor", "true"))
			Expect(obj.Labels).NotTo(HaveKey(workspace.UserLabelPrefix + "old-admin"))
			Expect(obj.Labels).NotTo(HaveKey(workspace.UserLabelPrefix + "old-view"))
		})

		It("should preserve non-user custom labels", func() {
			obj.Labels = map[string]string{
				"my-custom-label":                        "my-custom-value",
				"another-label":                          "another-value",
				workspace.UserLabelPrefix + "stale-user": "true",
			}
			obj.Spec.Members = []tenantv1alpha1.WorkspaceMember{
				{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "admin-user"},
			}

			Expect(defaulter.Default(context.Background(), obj)).To(Succeed())

			Expect(obj.Labels).To(HaveKeyWithValue("my-custom-label", "my-custom-value"))
			Expect(obj.Labels).To(HaveKeyWithValue("another-label", "another-value"))
			Expect(obj.Labels).To(HaveKeyWithValue(workspace.UserLabelPrefix+"admin-user", "true"))
			Expect(obj.Labels).NotTo(HaveKey(workspace.UserLabelPrefix + "stale-user"))
		})

		It("should handle workspace with nil labels", func() {
			obj.Labels = nil
			obj.Spec.Members = []tenantv1alpha1.WorkspaceMember{
				{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "admin-user"},
			}

			Expect(defaulter.Default(context.Background(), obj)).To(Succeed())

			Expect(obj.Labels).To(HaveKeyWithValue(workspace.UserLabelPrefix+"admin-user", "true"))
		})

		It("should handle members with special characters in their subject", func() {
			obj.Spec.Members = []tenantv1alpha1.WorkspaceMember{
				{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "user.example.com"},
			}

			Expect(defaulter.Default(context.Background(), obj)).To(Succeed())

			Expect(obj.Labels).To(HaveKeyWithValue(workspace.UserLabelPrefix+"user.example.com", "true"))
		})

		It("should handle empty members slice without panic", func() {
			obj.Spec.Members = []tenantv1alpha1.WorkspaceMember{}

			Expect(defaulter.Default(context.Background(), obj)).To(Succeed())

			for k := range obj.Labels {
				Expect(k).NotTo(HavePrefix(workspace.UserLabelPrefix))
			}
		})

		It("should be idempotent across multiple invocations", func() {
			obj.Spec.Members = []tenantv1alpha1.WorkspaceMember{
				{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "admin-user"},
				{Role: tenantv1alpha1.MemberRoleView, Subject: "view-user"},
			}

			Expect(defaulter.Default(context.Background(), obj)).To(Succeed())
			firstLabels := make(map[string]string)
			maps.Copy(firstLabels, obj.Labels)

			Expect(defaulter.Default(context.Background(), obj)).To(Succeed())
			Expect(obj.Labels).To(Equal(firstLabels))
		})

	})

	Context("Namespace Auto-Generation", func() {
		It("should auto-generate a 6-character namespace when empty", func() {
			obj.Spec.Namespace = ""

			Expect(defaulter.Default(context.Background(), obj)).To(Succeed())

			Expect(obj.Spec.Namespace).To(HaveLen(6))
			Expect(obj.Spec.Namespace).To(MatchRegexp(`^[a-z][a-z0-9]{5}$`))
		})

		It("should not overwrite namespace when explicitly provided", func() {
			obj.Spec.Namespace = "my-custom-ns"

			Expect(defaulter.Default(context.Background(), obj)).To(Succeed())

			Expect(obj.Spec.Namespace).To(Equal("my-custom-ns"))
		})

		It("should generate unique names on successive calls", func() {
			names := make(map[string]struct{}, 10)
			for range 10 {
				names[generateNamespaceName()] = struct{}{}
			}
			Expect(len(names)).To(BeNumerically(">=", 2))
		})

		// A generated name landing on an existing Namespace would produce a
		// Workspace that can never reconcile and can never be renamed.
		It("should discard generated names an existing namespace already holds", func() {
			reader := &rejectFirstReader{remaining: 3}
			defaulter.Reader = reader
			obj.Spec.Namespace = ""

			Expect(defaulter.Default(context.Background(), obj)).To(Succeed())

			Expect(reader.asked).To(HaveLen(4), "should have kept looking past the three taken names")
			Expect(reader.asked[:3]).NotTo(ContainElement(obj.Spec.Namespace),
				"a name reported as taken must not be handed out")
			Expect(obj.Spec.Namespace).To(Equal(reader.asked[3]))
		})

		It("should fail admission rather than reuse a name when every candidate is taken", func() {
			reader := &rejectFirstReader{remaining: namespaceNameAttempts}
			defaulter.Reader = reader
			obj.Spec.Namespace = ""

			err := defaulter.Default(context.Background(), obj)
			Expect(err).To(MatchError(ContainSubstring("could not generate an unused namespace name")))
			Expect(reader.asked).To(HaveLen(namespaceNameAttempts), "the retry must be bounded")
			Expect(obj.Spec.Namespace).To(BeEmpty(), "a failed generation must not leave a name behind")
		})
	})

})

func newAccessReviewDenyingClient() client.Client {
	s := runtime.NewScheme()
	Expect(corev1.AddToScheme(s)).To(Succeed())
	Expect(authorizationv1.AddToScheme(s)).To(Succeed())

	return fake.NewClientBuilder().
		WithScheme(s).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*authorizationv1.SubjectAccessReview); ok {
					return nil
				}
				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()
}

func newGroupAdminAdmissionContext(user authenticationv1.UserInfo) context.Context {
	return admission.NewContextWithRequest(context.Background(), admission.Request{UserInfo: user})
}

var _ = Describe("Workspace Validator group admins", func() {
	const (
		adminGroupID = "0b9d2c4e-51f7-4a86-9d3b-7e2a1c6f8d05"
		editGroupID  = "3f2b8c1e-7a4d-4e9b-9c65-0d1e2f3a4b5c"
		viewGroupID  = "c81e7a90-2d6b-4f13-8b4a-95d0e3f7a162"
	)

	var (
		validator WorkspaceCustomValidator
		oldWs     *tenantv1alpha1.Workspace
		dave      authenticationv1.UserInfo
	)

	BeforeEach(func() {
		validator = WorkspaceCustomValidator{Reader: newNamespaceReader(), Client: newAccessReviewDenyingClient()}
		oldWs = &tenantv1alpha1.Workspace{
			Name: "test-workspace",
			Spec: tenantv1alpha1.WorkspaceSpec{
				Namespace: "test-ns",
				Members: []tenantv1alpha1.WorkspaceMember{
					{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "alice"},
				},
				Groups: []tenantv1alpha1.WorkspaceGroup{
					{Subject: editGroupID, Role: tenantv1alpha1.MemberRoleEdit},
				},
			},
		}
		dave = authenticationv1.UserInfo{Username: "dave", Groups: []string{editGroupID}}
	})

	It("should let a member of an admin group update and delete the workspace", func() {
		oldWs.Spec.Groups[0].Role = tenantv1alpha1.MemberRoleAdmin
		newWs := oldWs.DeepCopy()
		newWs.Spec.Groups = append(newWs.Spec.Groups, tenantv1alpha1.WorkspaceGroup{
			Subject: viewGroupID, Role: tenantv1alpha1.MemberRoleView,
		})

		_, err := validator.ValidateUpdate(newGroupAdminAdmissionContext(dave), oldWs, newWs)
		Expect(err).NotTo(HaveOccurred())

		_, err = validator.ValidateDelete(newGroupAdminAdmissionContext(dave), oldWs)
		Expect(err).NotTo(HaveOccurred())
	})

	It("should deny promoting the caller's own group to admin", func() {
		newWs := oldWs.DeepCopy()
		newWs.Spec.Groups[0].Role = tenantv1alpha1.MemberRoleAdmin

		_, err := validator.ValidateUpdate(newGroupAdminAdmissionContext(dave), oldWs, newWs)
		Expect(err).To(MatchError(ContainSubstring("only users with the 'admin' role")))
	})

	It("should deny adding the caller's own group as admin", func() {
		dave.Groups = []string{adminGroupID}
		newWs := oldWs.DeepCopy()
		newWs.Spec.Groups = append(newWs.Spec.Groups, tenantv1alpha1.WorkspaceGroup{
			Subject: adminGroupID, Role: tenantv1alpha1.MemberRoleAdmin,
		})

		_, err := validator.ValidateUpdate(newGroupAdminAdmissionContext(dave), oldWs, newWs)
		Expect(err).To(MatchError(ContainSubstring("only users with the 'admin' role")))
	})

	It("should deny a member of an edit group deleting the workspace", func() {
		_, err := validator.ValidateDelete(newGroupAdminAdmissionContext(dave), oldWs)
		Expect(err).To(MatchError(ContainSubstring("only users with the 'admin' role")))
	})
})

// These go through the admission handler, as it picks the part of an error that
// the caller gets to see.
var _ = Describe("Workspace Validator cluster-wide access check", func() {
	const adminGroupID = "9d1c7f52-3b0e-4a86-8f27-6e5d4c3b2a19"

	var (
		reviewErr error
		ws        *tenantv1alpha1.Workspace
	)

	answer := func(operation admissionv1.Operation, user string, groups ...string) admission.Response {
		s := runtime.NewScheme()
		Expect(corev1.AddToScheme(s)).To(Succeed())
		Expect(tenantv1alpha1.AddToScheme(s)).To(Succeed())
		raw, err := json.Marshal(ws)
		Expect(err).NotTo(HaveOccurred())

		req := admission.Request{
			Operation: operation,
			UserInfo:  authenticationv1.UserInfo{Username: user, Groups: groups},
		}
		if operation != admissionv1.Delete {
			req.Object.Raw = raw
		}
		if operation != admissionv1.Create {
			req.OldObject.Raw = raw
		}
		c := fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(interceptor.Funcs{
			Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
				return reviewErr
			},
		}).Build()
		return admission.WithValidator(s, &WorkspaceCustomValidator{Reader: c, Client: c}).
			Handler.Handle(context.Background(), req)
	}

	BeforeEach(func() {
		reviewErr = apierrors.NewForbidden(
			authorizationv1.Resource("subjectaccessreviews"), "", errors.New("the operator may not create them"))
		ws = &tenantv1alpha1.Workspace{
			Name: "test-workspace",
			Spec: tenantv1alpha1.WorkspaceSpec{
				Namespace: "test-ns",
				Members: []tenantv1alpha1.WorkspaceMember{
					{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "alice"},
				},
				Groups: []tenantv1alpha1.WorkspaceGroup{
					{Role: tenantv1alpha1.MemberRoleAdmin, Subject: adminGroupID},
				},
			},
		}
	})

	DescribeTable("should refuse with a server error that says the check failed",
		func(operation admissionv1.Operation) {
			for _, reviewErr = range []error{reviewErr, context.DeadlineExceeded} {
				resp := answer(operation, "dave")
				Expect(resp.Allowed).To(BeFalse())
				Expect(resp.Result.Code).To(BeEquivalentTo(http.StatusInternalServerError))
				Expect(resp.Result.Message).To(ContainSubstring(
					"failed to check cluster-wide access: " + reviewErr.Error()))
			}
		},
		Entry("on create", admissionv1.Create),
		Entry("on update", admissionv1.Update),
		Entry("on delete", admissionv1.Delete),
	)

	DescribeTable("should answer 403 when the check finds no access",
		func(operation admissionv1.Operation, message string) {
			reviewErr = nil

			resp := answer(operation, "dave")
			Expect(resp.Allowed).To(BeFalse())
			Expect(resp.Result.Code).To(BeEquivalentTo(http.StatusForbidden))
			Expect(resp.Result.Message).To(ContainSubstring(message))
		},
		Entry("on create", admissionv1.Create, "workspace creator must be listed as a member"),
		Entry("on update", admissionv1.Update, "only users with the 'admin' role"),
		Entry("on delete", admissionv1.Delete, "only users with the 'admin' role"),
	)

	DescribeTable("should not need the check for a caller whose access is known without it",
		func(operation admissionv1.Operation, user string, groups ...string) {
			Expect(answer(operation, user, groups...).Allowed).To(BeTrue())
		},
		Entry("an admin member on create", admissionv1.Create, "alice"),
		Entry("an admin member on update", admissionv1.Update, "alice"),
		Entry("an admin member on delete", admissionv1.Delete, "alice"),
		Entry("a member of an admin group on update", admissionv1.Update, "dave", adminGroupID),
		Entry("a member of an admin group on delete", admissionv1.Delete, "dave", adminGroupID),
		Entry("a privileged group on create", admissionv1.Create, "root", "system:masters"),
		Entry("a privileged group on update", admissionv1.Update, "root", "system:masters"),
		Entry("a privileged group on delete", admissionv1.Delete, "root", "system:masters"),
	)
})

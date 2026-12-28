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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
					{Subject: "dev-team", Role: tenantv1alpha1.MemberRoleEdit},
				},
			},
		}
		dave = authenticationv1.UserInfo{Username: "dave", Groups: []string{"oidc:dev-team"}}
	})

	It("should let a member of an admin group update and delete the workspace", func() {
		oldWs.Spec.Groups[0].Role = tenantv1alpha1.MemberRoleAdmin
		newWs := oldWs.DeepCopy()
		newWs.Spec.Groups = append(newWs.Spec.Groups, tenantv1alpha1.WorkspaceGroup{
			Subject: "auditors", Role: tenantv1alpha1.MemberRoleView,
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
		dave.Groups = []string{"oidc:dev-admins"}
		newWs := oldWs.DeepCopy()
		newWs.Spec.Groups = append(newWs.Spec.Groups, tenantv1alpha1.WorkspaceGroup{
			Subject: "dev-admins", Role: tenantv1alpha1.MemberRoleAdmin,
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
var _ = Describe("Workspace Validator failed checks", func() {
	const (
		configFailure = "failed to check workspace group roles: key GroupPrefix of ConfigMap " +
			`otterscale-system/tenant-operator-config is "oidc: "`
		reviewFailure = "failed to check cluster-wide access: subjectaccessreviews.authorization.k8s.io is forbidden"
	)

	var (
		validator *WorkspaceCustomValidator
		reviewErr error
		ws        *tenantv1alpha1.Workspace
	)

	answer := func(operation admissionv1.Operation) *metav1.Status {
		s := runtime.NewScheme()
		Expect(tenantv1alpha1.AddToScheme(s)).To(Succeed())
		raw, err := json.Marshal(ws)
		Expect(err).NotTo(HaveOccurred())

		req := admission.Request{
			Operation: operation,
			UserInfo:  authenticationv1.UserInfo{Username: "dave", Groups: []string{"oidc:dev-team"}},
		}
		if operation != admissionv1.Delete {
			req.Object.Raw = raw
		}
		if operation != admissionv1.Create {
			req.OldObject.Raw = raw
		}
		resp := admission.WithValidator(s, validator).Handler.Handle(context.Background(), req)
		Expect(resp.Allowed).To(BeFalse())
		return resp.Result
	}

	BeforeEach(func() {
		reviewErr = apierrors.NewForbidden(
			authorizationv1.Resource("subjectaccessreviews"), "", errors.New("the operator may not create them"))
		config := newGroupPrefixClient(map[string]string{workspace.GroupPrefixKey: "oidc: "}, nil)
		validator = &WorkspaceCustomValidator{
			Reader: newGroupPrefixReader(),
			Client: interceptor.NewClient(config.(client.WithWatch), interceptor.Funcs{
				Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
					return reviewErr
				},
			}),
		}
		ws = &tenantv1alpha1.Workspace{
			Name: "test-workspace",
			Spec: tenantv1alpha1.WorkspaceSpec{
				Namespace: "test-ns",
				Members: []tenantv1alpha1.WorkspaceMember{
					{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "alice"},
				},
				Groups: []tenantv1alpha1.WorkspaceGroup{
					{Subject: "dev-team", Role: tenantv1alpha1.MemberRoleAdmin},
				},
			},
		}
	})

	DescribeTable("should show the caller both checks when both fail",
		func(operation admissionv1.Operation) {
			result := answer(operation)
			Expect(result.Message).To(And(ContainSubstring(configFailure), ContainSubstring(reviewFailure)))
			Expect(result.Code).To(BeEquivalentTo(http.StatusInternalServerError))
		},
		Entry("on update", admissionv1.Update),
		Entry("on delete", admissionv1.Delete),
	)

	DescribeTable("should say which check failed when only the cluster-wide one does",
		func(operation admissionv1.Operation) {
			ws.Spec.Groups = nil

			result := answer(operation)
			Expect(result.Message).To(ContainSubstring(reviewFailure))
			Expect(result.Code).To(BeEquivalentTo(http.StatusInternalServerError))
		},
		Entry("on create", admissionv1.Create),
		Entry("on update", admissionv1.Update),
		Entry("on delete", admissionv1.Delete),
	)

	It("should show the failed group check when the cluster-wide one finds no access", func() {
		reviewErr = nil

		result := answer(admissionv1.Delete)
		Expect(result.Message).To(ContainSubstring(configFailure))
		Expect(result.Code).To(BeEquivalentTo(http.StatusInternalServerError))
	})

	It("should answer 403 when the checks are made and find no access", func() {
		reviewErr = nil
		ws.Spec.Groups = nil

		result := answer(admissionv1.Delete)
		Expect(result.Message).To(ContainSubstring("only users with the 'admin' role"))
		Expect(result.Code).To(BeEquivalentTo(http.StatusForbidden))
	})
})

func newGroupPrefixReader() client.Reader {
	s := runtime.NewScheme()
	Expect(corev1.AddToScheme(s)).To(Succeed())
	Expect(tenantv1alpha1.AddToScheme(s)).To(Succeed())
	return fake.NewClientBuilder().WithScheme(s).Build()
}

func newGroupPrefixClient(config map[string]string, getErr error) client.Client {
	s := runtime.NewScheme()
	Expect(corev1.AddToScheme(s)).To(Succeed())

	builder := fake.NewClientBuilder().WithScheme(s)
	if config != nil {
		builder = builder.WithObjects(&corev1.ConfigMap{
			Name:      workspace.OperatorConfigName,
			Namespace: workspace.OperatorNamespace,
			Data:      config,
		})
	}
	return builder.WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.ConfigMap); ok && getErr != nil {
				return getErr
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
}

var _ = Describe("Workspace Validator group prefix", func() {
	var (
		ws   *tenantv1alpha1.Workspace
		root authenticationv1.UserInfo
	)

	newValidator := func(c client.Client) WorkspaceCustomValidator {
		return WorkspaceCustomValidator{Reader: newGroupPrefixReader(), Client: c}
	}

	BeforeEach(func() {
		ws = &tenantv1alpha1.Workspace{
			Name: "test-workspace",
			Spec: tenantv1alpha1.WorkspaceSpec{
				Namespace: "test-ns",
				Members: []tenantv1alpha1.WorkspaceMember{
					{Role: tenantv1alpha1.MemberRoleAdmin, Subject: "alice"},
				},
				Groups: []tenantv1alpha1.WorkspaceGroup{
					{Subject: "dev-team", Role: tenantv1alpha1.MemberRoleEdit},
					{Subject: "oidc:auditors", Role: tenantv1alpha1.MemberRoleView},
				},
			},
		}
		root = authenticationv1.UserInfo{Username: "root", Groups: []string{"system:masters"}}
	})

	It("should refuse a subject with the prefix on create, naming the entry", func() {
		validator := newValidator(newGroupPrefixClient(nil, nil))

		_, err := validator.ValidateCreate(newGroupAdminAdmissionContext(root), ws)
		Expect(err).To(MatchError(And(
			ContainSubstring(`spec.groups[1].subject "oidc:auditors"`),
			ContainSubstring(`group prefix "oidc:"`),
			ContainSubstring("without the prefix"),
		)))
	})

	It("should refuse a subject with the prefix on update", func() {
		validator := newValidator(newGroupPrefixClient(nil, nil))
		oldWs := ws.DeepCopy()
		oldWs.Spec.Groups = oldWs.Spec.Groups[:1]

		_, err := validator.ValidateUpdate(newGroupAdminAdmissionContext(root), oldWs, ws)
		Expect(err).To(MatchError(ContainSubstring(`spec.groups[1].subject "oidc:auditors"`)))
	})

	It("should admit subjects without the prefix", func() {
		validator := newValidator(newGroupPrefixClient(nil, nil))
		ws.Spec.Groups[1].Subject = "auditors"

		_, err := validator.ValidateCreate(newGroupAdminAdmissionContext(root), ws)
		Expect(err).NotTo(HaveOccurred())
	})

	It("should admit a subject that has the prefix elsewhere than at its start", func() {
		validator := newValidator(newGroupPrefixClient(nil, nil))
		ws.Spec.Groups[1].Subject = "team-oidc:auditors"

		_, err := validator.ValidateCreate(newGroupAdminAdmissionContext(root), ws)
		Expect(err).NotTo(HaveOccurred())
	})

	It("should let a workspace that already lists a subject with the prefix be corrected", func() {
		validator := newValidator(newGroupPrefixClient(nil, nil))
		newWs := ws.DeepCopy()
		newWs.Spec.Groups[1].Subject = "auditors"

		_, err := validator.ValidateUpdate(newGroupAdminAdmissionContext(root), ws, newWs)
		Expect(err).NotTo(HaveOccurred())
	})

	It("should let a workspace that lists a subject with the prefix be deleted", func() {
		validator := newValidator(newGroupPrefixClient(nil, nil))

		_, err := validator.ValidateDelete(newGroupAdminAdmissionContext(root), ws)
		Expect(err).NotTo(HaveOccurred())
	})

	It("should check against the prefix the operator config sets", func() {
		validator := newValidator(newGroupPrefixClient(map[string]string{workspace.GroupPrefixKey: "corp-sso:"}, nil))

		By("Admitting a subject under the default prefix, which is no prefix here")
		_, err := validator.ValidateCreate(newGroupAdminAdmissionContext(root), ws)
		Expect(err).NotTo(HaveOccurred())

		ws.Spec.Groups[0].Subject = "corp-sso:dev-team"
		_, err = validator.ValidateCreate(newGroupAdminAdmissionContext(root), ws)
		Expect(err).To(MatchError(And(
			ContainSubstring(`spec.groups[0].subject "corp-sso:dev-team"`),
			ContainSubstring(`group prefix "corp-sso:"`),
		)))
	})

	It("should refuse a workspace with groups while the operator config cannot be read", func() {
		validator := newValidator(newGroupPrefixClient(nil, errors.New("the API server is away")))

		_, err := validator.ValidateCreate(newGroupAdminAdmissionContext(root), ws)
		Expect(err).To(MatchError(ContainSubstring("the API server is away")))

		oldWs := ws.DeepCopy()
		_, err = validator.ValidateUpdate(newGroupAdminAdmissionContext(root), oldWs, ws)
		Expect(err).To(MatchError(ContainSubstring("the API server is away")))
	})

	It("should refuse a workspace with groups while the configured prefix has surrounding whitespace", func() {
		validator := newValidator(newGroupPrefixClient(map[string]string{workspace.GroupPrefixKey: "oidc:\n"}, nil))
		ws.Spec.Groups = ws.Spec.Groups[:1]

		_, err := validator.ValidateCreate(newGroupAdminAdmissionContext(root), ws)
		Expect(err).To(MatchError(ContainSubstring("key GroupPrefix of ConfigMap otterscale-system/tenant-operator-config")))
	})

	It("should not read the operator config for a workspace without groups", func() {
		validator := newValidator(newGroupPrefixClient(nil, errors.New("the API server is away")))
		ws.Spec.Groups = nil

		_, err := validator.ValidateCreate(newGroupAdminAdmissionContext(root), ws)
		Expect(err).NotTo(HaveOccurred())
	})
})

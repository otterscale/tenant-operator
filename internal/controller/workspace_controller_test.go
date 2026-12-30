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
	goerrors "errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	tenantv1alpha1 "github.com/otterscale/tenant-operator/api/v1alpha1"
	"github.com/otterscale/tenant-operator/internal/harbor"
	"github.com/otterscale/tenant-operator/internal/labels"
	ws "github.com/otterscale/tenant-operator/internal/workspace"
)

const (
	adminGroupID = "0b9d2c4e-51f7-4a86-9d3b-7e2a1c6f8d05"
	editGroupID  = "3f2b8c1e-7a4d-4e9b-9c65-0d1e2f3a4b5c"
	viewGroupID  = "c81e7a90-2d6b-4f13-8b4a-95d0e3f7a162"
)

func isObject[T client.Object](obj client.Object) bool {
	_, ok := obj.(T)
	return ok
}

var _ = Describe("Workspace Controller", func() {
	const (
		timeout   = time.Second * 10
		interval  = time.Millisecond * 250
		adminUser = "admin-user"
		viewUser  = "view-user"
	)

	var (
		ctx           context.Context
		reconciler    *WorkspaceReconciler
		harborFake    *fakeHarborClient
		workspace     *tenantv1alpha1.Workspace
		resourceName  string
		namespaceName string
	)

	// --- Helpers ---

	makeWorkspace := func(name, namespace string, mods ...func(*tenantv1alpha1.Workspace)) *tenantv1alpha1.Workspace {
		w := &tenantv1alpha1.Workspace{
			Name: name,
			Spec: tenantv1alpha1.WorkspaceSpec{
				Namespace: namespace,
				Members: []tenantv1alpha1.WorkspaceMember{
					{Role: tenantv1alpha1.MemberRoleAdmin, Subject: adminUser},
				},
			},
		}
		for _, mod := range mods {
			mod(w)
		}
		return w
	}

	executeReconcile := func() {
		nsName := types.NamespacedName{Name: resourceName}
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nsName})
		Expect(err).NotTo(HaveOccurred())
	}

	fullyReconcile := func() {
		executeReconcile()
	}

	fetchResource := func(obj client.Object, name, namespace string) {
		key := types.NamespacedName{Name: name, Namespace: namespace}
		Eventually(func() error {
			return k8sClient.Get(ctx, key, obj)
		}, timeout, interval).Should(Succeed())
	}

	applyOperatorConfig := func(data map[string]string) {
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Namespace{
			Name: ws.OperatorNamespace,
		}))).To(Succeed())

		globalConfig := &corev1.ConfigMap{
			Name:      ws.OperatorConfigName,
			Namespace: ws.OperatorNamespace,
			Data:      data,
		}
		if err := k8sClient.Create(ctx, globalConfig); errors.IsAlreadyExists(err) {
			fetchResource(globalConfig, ws.OperatorConfigName, ws.OperatorNamespace)
			globalConfig.Data = data
			Expect(k8sClient.Update(ctx, globalConfig)).To(Succeed())
		} else {
			Expect(err).NotTo(HaveOccurred())
		}
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, globalConfig))).To(Succeed())
		})
	}

	interceptReconcilerClient := func(funcs interceptor.Funcs) {
		c, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		reconciler.Client = interceptor.NewClient(c, funcs)
	}

	// --- Lifecycle ---

	BeforeEach(func() {
		ctx = context.Background()
		resourceName = string(uuid.NewUUID())
		namespaceName = string(uuid.NewUUID())
		harborFake = &fakeHarborClient{}
		reconciler = &WorkspaceReconciler{
			Client:          k8sClient,
			Scheme:          k8sClient.Scheme(),
			Recorder:        events.NewFakeRecorder(100),
			NewHarborClient: newFakeHarborClient(harborFake),
		}
		workspace = makeWorkspace(resourceName, namespaceName)
	})

	JustBeforeEach(func() {
		Expect(k8sClient.Create(ctx, workspace)).To(Succeed())
	})

	AfterEach(func() {
		nsName := types.NamespacedName{Name: resourceName}
		if err := k8sClient.Get(ctx, nsName, workspace); err == nil {
			Expect(k8sClient.Delete(ctx, workspace)).To(Succeed())
			Eventually(func() bool {
				return errors.IsNotFound(k8sClient.Get(ctx, nsName, workspace))
			}, timeout, interval).Should(BeTrue())
		}
	})

	// --- Tests ---

	Context("Basic Reconciliation", func() {
		It("should fully provision the workspace resources", func() {
			fullyReconcile()

			By("Verifying the namespace")
			var ns corev1.Namespace
			fetchResource(&ns, namespaceName, "")
			Expect(ns.Labels).To(HaveKeyWithValue("app.kubernetes.io/managed-by", "tenant-operator"))

			By("Verifying the Admin RoleBinding")
			var rb rbacv1.RoleBinding
			fetchResource(&rb, ws.WorkspaceRoleBindingName(tenantv1alpha1.MemberRoleAdmin), namespaceName)
			Expect(rb.Subjects).To(ContainElement(WithTransform(func(s rbacv1.Subject) string { return s.Name }, Equal(adminUser))))

			By("Verifying the deployer ServiceAccount and its namespaced admin RoleBinding")
			var deployerSA corev1.ServiceAccount
			fetchResource(&deployerSA, ws.ServiceAccountName, namespaceName)
			var deployerBinding rbacv1.RoleBinding
			fetchResource(&deployerBinding, ws.ServiceAccountName, namespaceName)

			// TokenReview is cluster-scoped, so the namespaced binding above
			// cannot grant it: only this ClusterRoleBinding can. Its subject is
			// the default ServiceAccount, not the deployer.
			By("Verifying the token reviewer ClusterRoleBinding")
			var tokenReviewerBinding rbacv1.ClusterRoleBinding
			fetchResource(&tokenReviewerBinding, ws.TokenReviewerClusterRoleBindingName(resourceName), "")
			Expect(tokenReviewerBinding.RoleRef.Name).To(Equal(ws.TokenReviewerClusterRoleName))
			Expect(tokenReviewerBinding.Subjects).To(ConsistOf(rbacv1.Subject{
				Kind:      rbacv1.ServiceAccountKind,
				Name:      "default",
				Namespace: namespaceName,
			}))
			// Without the OwnerReference the binding would outlive the
			// workspace, since nothing else deletes it.
			Expect(tokenReviewerBinding.OwnerReferences).To(HaveLen(1))
			Expect(tokenReviewerBinding.OwnerReferences[0].Name).To(Equal(resourceName))

			By("Verifying status updates")
			fetchResource(workspace, resourceName, "")
			Expect(workspace.Status.NamespaceRef.Name).To(Equal(namespaceName))

			readyCond := apimeta.FindStatusCondition(workspace.Status.Conditions, "Ready")
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Status).To(Equal(metav1.ConditionTrue))
		})

		It("should record a Reconciled event", func() {
			recorder := events.NewFakeRecorder(10)
			reconciler.Recorder = recorder

			fullyReconcile()

			Expect(recorder.Events).To(HaveLen(1))
			Expect(recorder.Events).To(Receive(HavePrefix("Normal Reconciled ")))
		})
	})

	Context("Status Write Failure", func() {
		It("should retry when only the final status cannot be written", func() {
			interceptReconcilerClient(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if len(obj.(*tenantv1alpha1.Workspace).Status.Conditions) > 0 {
						return goerrors.New("the API server refused the status")
					}
					return c.SubResource(subResource).Patch(ctx, obj, patch, opts...)
				},
			})

			_, err := reconciler.Reconcile(ctx, reconcile.Request{Name: resourceName})
			Expect(err).To(MatchError(ContainSubstring("the API server refused the status")))
		})
	})

	Context("Harbor Integration", func() {
		It("should publish the Harbor refs once the resources exist", func() {
			fullyReconcile()

			var pullSecret corev1.Secret
			fetchResource(&pullSecret, ws.ImagePullSecretName, namespaceName)
			Expect(pullSecret.Type).To(Equal(corev1.SecretTypeDockerConfigJson))

			By("Listing the pull secret on the namespace's default ServiceAccount")
			var defaultSA corev1.ServiceAccount
			fetchResource(&defaultSA, "default", namespaceName)
			Expect(defaultSA.ImagePullSecrets).To(ContainElement(
				corev1.LocalObjectReference{Name: ws.ImagePullSecretName}))

			fetchResource(workspace, resourceName, "")
			Expect(workspace.Status.ImagePullSecretRef).NotTo(BeNil())
			Expect(workspace.Status.ImagePullSecretRef.Name).To(Equal(ws.ImagePullSecretName))
			Expect(workspace.Status.HelmRepositoryRef).NotTo(BeNil())
			Expect(workspace.Status.HelmRepositoryRef.Name).To(Equal(ws.HelmRepositoryName))
		})

		// The robot is created before the Secret is written, so a failure in
		// between leaves a robot with no recoverable credentials. Harbor reveals a
		// secret only when it sets one, so a fresh one is the only way back.
		It("should rebuild a missing image pull secret by refreshing the robot secret", func() {
			harborFake.robotExists = true

			fullyReconcile()

			Expect(harborFake.refreshes).To(Equal(1), "a missing Secret must trigger exactly one refresh")

			var pullSecret corev1.Secret
			fetchResource(&pullSecret, ws.ImagePullSecretName, namespaceName)
			Expect(pullSecret.Data).To(HaveKey(corev1.DockerConfigJsonKey))
			Expect(string(pullSecret.Data[corev1.DockerConfigJsonKey])).
				To(ContainSubstring("refreshed-robot-secret"), "the rebuilt Secret must carry the new credentials")

			fetchResource(workspace, resourceName, "")
			Expect(workspace.Status.ImagePullSecretRef).NotTo(BeNil())
		})

		// Refreshing invalidates the live secret, so it must only happen when there
		// is nothing to lose.
		It("should not refresh the robot secret while the image pull secret is intact", func() {
			fullyReconcile() // creates the robot and writes the Secret

			harborFake.robotExists = true
			executeReconcile()

			Expect(harborFake.refreshes).To(BeZero(), "an intact Secret must never be rotated out from under its users")

			var pullSecret corev1.Secret
			fetchResource(&pullSecret, ws.ImagePullSecretName, namespaceName)
			Expect(string(pullSecret.Data[corev1.DockerConfigJsonKey])).
				To(ContainSubstring("fake-robot-secret"), "the original credentials must survive")
		})

		// Harbor federates against the same OIDC provider as the cluster, so a
		// member's RBAC subject is already the name Harbor knows it by. Pinning the
		// value that reaches the Harbor client keeps that assumption checkable.
		It("should identify a member in Harbor by its RBAC subject", func() {
			fullyReconcile()

			Expect(harborFake.desiredMembers).To(ConsistOf(harbor.ProjectMember{
				Kind:   harbor.MemberUser,
				Name:   adminUser,
				RoleID: harbor.RoleProjectAdmin,
			}))
		})

		It("should report pending Harbor members on the Ready condition", func() {
			harborFake.missingUsers = []string{adminUser}

			result, err := reconciler.Reconcile(ctx, reconcile.Request{Name: resourceName})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(5 * time.Minute))

			fetchResource(workspace, resourceName, "")
			readyCond := apimeta.FindStatusCondition(workspace.Status.Conditions, "Ready")
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
			Expect(readyCond.Reason).To(Equal("HarborMembersPending"))
			Expect(readyCond.Message).To(ContainSubstring(adminUser))
		})
	})

	Context("Watch Setup", func() {
		It("should register all watches with the manager", func() {
			mgr, err := ctrl.NewManager(cfg, ctrl.Options{
				Scheme:         k8sClient.Scheme(),
				LeaderElection: false,
				Metrics:        metricsserver.Options{BindAddress: "0"},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect((&WorkspaceReconciler{
				Client:          mgr.GetClient(),
				Scheme:          mgr.GetScheme(),
				Recorder:        events.NewFakeRecorder(100),
				NewHarborClient: newFakeHarborClient(&fakeHarborClient{}),
			}).SetupWithManager(mgr)).To(Succeed())
		})

		// Flux is a prerequisite, not an optional integration, so a cluster
		// without its CRDs must be refused at startup with a message naming the
		// requirement — not left to fail once the informer starts.
		It("should refuse to start when a required CRD is absent", func() {
			mgr, err := ctrl.NewManager(cfg, ctrl.Options{
				Scheme:         k8sClient.Scheme(),
				LeaderElection: false,
				Metrics:        metricsserver.Options{BindAddress: "0"},
				MapperProvider: func(*rest.Config, *http.Client) (apimeta.RESTMapper, error) {
					// Serves nothing, so every kind reports a no-match.
					return apimeta.NewDefaultRESTMapper(nil), nil
				},
			})
			Expect(err).NotTo(HaveOccurred())

			err = (&WorkspaceReconciler{
				Client:          mgr.GetClient(),
				Scheme:          mgr.GetScheme(),
				Recorder:        events.NewFakeRecorder(100),
				NewHarborClient: newFakeHarborClient(&fakeHarborClient{}),
			}).SetupWithManager(mgr)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("are required by the tenant operator"))
		})
	})

	Context("Rancher Project", func() {
		const rancherProjectID = "c-m-abcde:p-vwxyz"

		// The Rancher Project ID is operator-wide configuration read from the
		// tenant-operator-config ConfigMap, not a Workspace spec field.
		BeforeEach(func() {
			applyOperatorConfig(map[string]string{ws.RancherProjectIDKey: rancherProjectID})
		})

		It("should reconcile the namespace annotation from the global config", func() {
			fullyReconcile()

			var ns corev1.Namespace
			fetchResource(&ns, namespaceName, "")
			Expect(ns.Annotations).To(HaveKeyWithValue("field.cattle.io/projectId", rancherProjectID))

			ns.Annotations["field.cattle.io/projectId"] = "local:p-wrong"
			Expect(k8sClient.Update(ctx, &ns)).To(Succeed())
			executeReconcile()

			fetchResource(&ns, namespaceName, "")
			Expect(ns.Annotations).To(HaveKeyWithValue("field.cattle.io/projectId", rancherProjectID))
		})

		It("should enqueue every workspace when the global config changes", func() {
			globalConfig := &corev1.ConfigMap{}
			fetchResource(globalConfig, ws.OperatorConfigName, ws.OperatorNamespace)

			Expect(reconciler.enqueueAllWorkspacesIf(ws.IsOperatorConfig)(ctx, globalConfig)).To(ContainElement(
				reconcile.Request{Name: resourceName},
			))

			By("Ignoring ConfigMaps that are not the global config")
			Expect(reconciler.enqueueAllWorkspacesIf(ws.IsOperatorConfig)(ctx, &corev1.ConfigMap{
				Name: "unrelated-config", Namespace: namespaceName,
			})).To(BeEmpty())
		})

		It("should log which change reached no workspace, as nothing retries it", func() {
			interceptReconcilerClient(interceptor.Funcs{
				List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					return goerrors.New("the cache is not synced")
				},
			})
			var logs strings.Builder
			ctx = log.IntoContext(ctx, zap.New(zap.WriteTo(&logs)))

			Expect(reconciler.enqueueAllWorkspacesIf(ws.IsOperatorConfig)(ctx, &corev1.ConfigMap{
				Name: ws.OperatorConfigName, Namespace: ws.OperatorNamespace,
			})).To(BeEmpty())

			Expect(logs.String()).To(And(
				ContainSubstring("they keep the old value until their next reconcile"),
				ContainSubstring(`"namespace":"otterscale-system","name":"tenant-operator-config"`),
				ContainSubstring("the cache is not synced"),
			))
		})
	})

	Context("Namespace Conflict Handling", func() {
		It("should set Ready=False with NamespaceConflict when namespace already exists", func() {
			By("Creating an existing namespace not owned by the workspace")
			Expect(k8sClient.Create(ctx, &corev1.Namespace{
				Name: namespaceName,
			})).To(Succeed())

			By("Reconciling - a namespace conflict is permanent, so no error and no requeue")
			nsName := types.NamespacedName{Name: resourceName}
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nsName})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying the status condition is updated")
			fetchResource(workspace, resourceName, "")
			readyCond := apimeta.FindStatusCondition(workspace.Status.Conditions, "Ready")
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
			Expect(readyCond.Reason).To(Equal("NamespaceConflict"))

			By("Granting nobody access to a namespace that belongs to someone else")
			var bindings rbacv1.RoleBindingList
			Expect(k8sClient.List(ctx, &bindings, client.InNamespace(namespaceName))).To(Succeed())
			Expect(bindings.Items).To(BeEmpty())
		})
	})

	Context("Reconcile Error Classification", func() {
		// A recorder that has seen nothing, so assertions about one call's events
		// are not confused by the reconcile before it.
		freshRecorder := func() *events.FakeRecorder {
			recorder := events.NewFakeRecorder(10)
			reconciler.Recorder = recorder
			return recorder
		}

		// Every domain sync reads then writes, so a concurrent write surfaces as a
		// 409. The next attempt re-reads and succeeds — a retry, not a failure.
		It("should retry a conflicting write without touching status or events", func() {
			fullyReconcile()
			fetchResource(workspace, resourceName, "")
			Expect(apimeta.FindStatusCondition(workspace.Status.Conditions, "Ready").Status).
				To(Equal(metav1.ConditionTrue))

			recorder := freshRecorder()
			conflict := errors.NewConflict(
				schema.GroupResource{Resource: "resourcequotas"},
				ws.ResourceQuotaName,
				goerrors.New("the object has been modified"))

			result, err := reconciler.handleReconcileError(ctx, workspace, harbor.MemberSync{
				Failed: []harbor.MemberFailure{{
					Operation: harbor.OperationRemove,
					Member:    harbor.ProjectMember{Kind: harbor.MemberUser, Name: "left-the-team"},
					Err:       goerrors.New(`removing user "left-the-team": unexpected status 500`),
				}},
			}, conflict)
			Expect(err).To(MatchError(conflict), "the conflict is handed back for the rate-limited retry")
			Expect(result.IsZero()).To(BeTrue())
			Expect(recorder.Events).To(BeEmpty(), "a routine conflict must not raise a Warning")

			fetchResource(workspace, resourceName, "")
			Expect(apimeta.FindStatusCondition(workspace.Status.Conditions, "Ready").Status).
				To(Equal(metav1.ConditionTrue), "Ready must survive a conflict untouched")
		})

		// EventRecorder.Eventf treats its note as a format string, and Harbor error
		// notes carry percent-encoded response bodies.
		It("should record an error note containing % verbatim", func() {
			fullyReconcile()

			recorder := freshRecorder()
			_, err := reconciler.handleReconcileError(ctx, workspace, harbor.MemberSync{},
				goerrors.New(`ensuring Harbor project: unexpected status 400: {"message":"bad path /a%2Fb"}`))
			Expect(err).To(HaveOccurred())

			var note string
			Eventually(recorder.Events).Should(Receive(&note))
			Expect(note).To(ContainSubstring("/a%2Fb"))
			Expect(note).NotTo(ContainSubstring("%!"), "the note must not be re-expanded as a format string")
		})
	})

	Context("Resource Management", func() {
		BeforeEach(func() {
			workspace = makeWorkspace(resourceName, namespaceName, func(w *tenantv1alpha1.Workspace) {
				w.Spec.ResourceQuota = &corev1.ResourceQuotaSpec{
					Hard: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("10")},
				}
				w.Spec.LimitRange = &corev1.LimitRangeSpec{
					Limits: []corev1.LimitRangeItem{{
						Type:    corev1.LimitTypeContainer,
						Default: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")},
					}},
				}
			})
		})

		It("should manage ResourceQuota and LimitRange lifecycles", func() {
			fullyReconcile()

			By("Verifying creation")
			var quota corev1.ResourceQuota
			fetchResource(&quota, ws.ResourceQuotaName, namespaceName)
			Expect(quota.Spec.Hard[corev1.ResourcePods]).To(Equal(resource.MustParse("10")))

			var limit corev1.LimitRange
			fetchResource(&limit, ws.LimitRangeName, namespaceName)
			Expect(limit.Spec.Limits[0].Default[corev1.ResourceCPU]).To(Equal(resource.MustParse("500m")))

			By("Updating Spec to remove constraints")
			fetchResource(workspace, resourceName, "")
			workspace.Spec.ResourceQuota = nil
			workspace.Spec.LimitRange = nil
			Expect(k8sClient.Update(ctx, workspace)).To(Succeed())

			executeReconcile()

			By("Verifying deletion")
			Expect(errors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: ws.ResourceQuotaName, Namespace: namespaceName}, &quota))).To(BeTrue())
			Expect(errors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: ws.LimitRangeName, Namespace: namespaceName}, &limit))).To(BeTrue())
		})
	})

	Context("Network Isolation", func() {
		BeforeEach(func() {
			workspace = makeWorkspace(resourceName, namespaceName, func(w *tenantv1alpha1.Workspace) {
				w.Spec.NetworkIsolation = tenantv1alpha1.NetworkIsolationSpec{
					Enabled:           true,
					AllowedNamespaces: []string{"kube-system"},
				}
			})
		})

		It("should manage NetworkPolicy lifecycle", func() {
			fullyReconcile()

			By("Verifying NetworkPolicy creation")
			var netpol networkingv1.NetworkPolicy
			fetchResource(&netpol, ws.NetworkPolicyName, namespaceName)
			Expect(netpol.Spec.Ingress).NotTo(BeEmpty())

			By("Disabling NetworkIsolation")
			fetchResource(workspace, resourceName, "")
			workspace.Spec.NetworkIsolation = tenantv1alpha1.NetworkIsolationSpec{}
			Expect(k8sClient.Update(ctx, workspace)).To(Succeed())

			executeReconcile()

			By("Verifying NetworkPolicy deletion")
			Expect(errors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: ws.NetworkPolicyName, Namespace: namespaceName}, &netpol))).To(BeTrue())
		})
	})

	Context("RBAC & Multi-Member Support", func() {
		BeforeEach(func() {
			workspace = makeWorkspace(resourceName, namespaceName, func(w *tenantv1alpha1.Workspace) {
				w.Spec.Members = []tenantv1alpha1.WorkspaceMember{
					{Role: tenantv1alpha1.MemberRoleAdmin, Subject: adminUser},
					{Role: tenantv1alpha1.MemberRoleView, Subject: viewUser},
				}
			})
		})

		It("should sync RoleBindings accurately", func() {
			fullyReconcile()

			By("Checking View RoleBinding")
			var viewBinding rbacv1.RoleBinding
			fetchResource(&viewBinding, ws.WorkspaceRoleBindingName(tenantv1alpha1.MemberRoleView), namespaceName)
			Expect(viewBinding.Subjects).To(ContainElement(WithTransform(func(s rbacv1.Subject) string { return s.Name }, Equal(viewUser))))

			By("Removing View Member")
			fetchResource(workspace, resourceName, "")
			workspace.Spec.Members = []tenantv1alpha1.WorkspaceMember{
				{Role: tenantv1alpha1.MemberRoleAdmin, Subject: adminUser},
			}
			Expect(k8sClient.Update(ctx, workspace)).To(Succeed())

			fullyReconcile()

			By("Verifying View RoleBinding is gone")
			Expect(errors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: ws.WorkspaceRoleBindingName(tenantv1alpha1.MemberRoleView), Namespace: namespaceName}, &viewBinding))).To(BeTrue())
		})
	})

	Context("Workspace Groups", func() {
		userSubject := func(name string) rbacv1.Subject {
			return rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: name}
		}
		groupSubject := func(name string) rbacv1.Subject {
			return rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: name}
		}
		roleBindingSubjects := func(role tenantv1alpha1.MemberRole) []rbacv1.Subject {
			var rb rbacv1.RoleBinding
			fetchResource(&rb, ws.WorkspaceRoleBindingName(role), namespaceName)
			return rb.Subjects
		}
		roleBindingRefs := func(roles ...tenantv1alpha1.MemberRole) []tenantv1alpha1.ResourceReference {
			refs := make([]tenantv1alpha1.ResourceReference, 0, len(roles))
			for _, role := range roles {
				refs = append(refs, tenantv1alpha1.ResourceReference{
					Name: ws.WorkspaceRoleBindingName(role), Namespace: namespaceName,
				})
			}
			return refs
		}

		BeforeEach(func() {
			workspace = makeWorkspace(resourceName, namespaceName, func(w *tenantv1alpha1.Workspace) {
				w.Spec.Groups = []tenantv1alpha1.WorkspaceGroup{
					{Subject: adminGroupID, Role: tenantv1alpha1.MemberRoleAdmin},
					{Subject: editGroupID, Role: tenantv1alpha1.MemberRoleEdit},
					{Subject: viewGroupID, Role: tenantv1alpha1.MemberRoleView},
				}
			})
		})

		It("should bind each group to its role as a Group subject under its id", func() {
			fullyReconcile()

			Expect(roleBindingSubjects(tenantv1alpha1.MemberRoleAdmin)).To(ConsistOf(
				userSubject(adminUser), groupSubject(adminGroupID)))
			Expect(roleBindingSubjects(tenantv1alpha1.MemberRoleEdit)).To(ConsistOf(
				groupSubject(editGroupID)))
			Expect(roleBindingSubjects(tenantv1alpha1.MemberRoleView)).To(ConsistOf(
				groupSubject(viewGroupID)))
		})

		It("should keep a group-only role's RoleBinding until its groups are removed", func() {
			fullyReconcile()

			fetchResource(workspace, resourceName, "")
			Expect(workspace.Status.RoleBindingRefs).To(Equal(roleBindingRefs(
				tenantv1alpha1.MemberRoleAdmin, tenantv1alpha1.MemberRoleEdit, tenantv1alpha1.MemberRoleView)))

			By("Removing every group")
			workspace.Spec.Groups = nil
			Expect(k8sClient.Update(ctx, workspace)).To(Succeed())
			executeReconcile()

			for _, role := range []tenantv1alpha1.MemberRole{tenantv1alpha1.MemberRoleEdit, tenantv1alpha1.MemberRoleView} {
				var rb rbacv1.RoleBinding
				err := k8sClient.Get(ctx, types.NamespacedName{Name: ws.WorkspaceRoleBindingName(role), Namespace: namespaceName}, &rb)
				Expect(errors.IsNotFound(err)).To(BeTrue(), "the %s RoleBinding must go with its last group", role)
			}
			Expect(roleBindingSubjects(tenantv1alpha1.MemberRoleAdmin)).To(ConsistOf(userSubject(adminUser)))

			fetchResource(workspace, resourceName, "")
			Expect(workspace.Status.RoleBindingRefs).To(Equal(roleBindingRefs(tenantv1alpha1.MemberRoleAdmin)))
		})

		Context("without a group list", func() {
			BeforeEach(func() {
				workspace.Spec.Groups = nil
				workspace.Spec.Members = append(workspace.Spec.Members,
					tenantv1alpha1.WorkspaceMember{Role: tenantv1alpha1.MemberRoleView, Subject: viewUser})
			})

			It("should bind only the members, as User subjects", func() {
				fullyReconcile()

				Expect(roleBindingSubjects(tenantv1alpha1.MemberRoleAdmin)).To(ConsistOf(userSubject(adminUser)))
				Expect(roleBindingSubjects(tenantv1alpha1.MemberRoleView)).To(ConsistOf(userSubject(viewUser)))
				var rb rbacv1.RoleBinding
				err := k8sClient.Get(ctx, types.NamespacedName{Name: ws.WorkspaceRoleBindingName(tenantv1alpha1.MemberRoleEdit), Namespace: namespaceName}, &rb)
				Expect(errors.IsNotFound(err)).To(BeTrue(), "a role nobody holds gets no RoleBinding")
			})
		})

		Context("with a ServiceAccount member in a group's role", func() {
			const reporterSA = "ci-reporter"

			BeforeEach(func() {
				workspace.Spec.Members = append(workspace.Spec.Members, tenantv1alpha1.WorkspaceMember{
					Role: tenantv1alpha1.MemberRoleView, Subject: reporterSA, ServiceAccount: true,
				})
			})

			It("should bind both the ServiceAccount member and the group", func() {
				fullyReconcile()

				Expect(roleBindingSubjects(tenantv1alpha1.MemberRoleView)).To(ConsistOf(
					userSubject(reporterSA), groupSubject(viewGroupID)))
			})

			It("should keep the ServiceAccount member out of Harbor", func() {
				fullyReconcile()

				Expect(harborFake.desiredMembers).NotTo(ContainElement(
					HaveField("Name", reporterSA)))
			})
		})

		Context("with a member and a group of the same id", func() {
			const sharedID = "7d5a0f3c-e4b2-4c69-a817-2b9c6d1e0f84"

			BeforeEach(func() {
				workspace.Spec.Members = []tenantv1alpha1.WorkspaceMember{
					{Role: tenantv1alpha1.MemberRoleAdmin, Subject: sharedID},
				}
				workspace.Spec.Groups = []tenantv1alpha1.WorkspaceGroup{
					{Subject: sharedID, Role: tenantv1alpha1.MemberRoleView},
				}
			})

			It("should bind and add each under its own kind and role", func() {
				fullyReconcile()

				Expect(roleBindingSubjects(tenantv1alpha1.MemberRoleAdmin)).To(ConsistOf(
					userSubject(sharedID)))
				Expect(roleBindingSubjects(tenantv1alpha1.MemberRoleView)).To(ConsistOf(
					groupSubject(sharedID)))

				Expect(harborFake.desiredMembers).To(ConsistOf(
					harbor.ProjectMember{Kind: harbor.MemberUser, Name: sharedID, RoleID: harbor.RoleProjectAdmin},
					harbor.ProjectMember{Kind: harbor.MemberGroup, Name: sharedID, RoleID: harbor.RoleGuest},
				))
			})
		})

		Context("with display names", func() {
			BeforeEach(func() {
				workspace.Spec.Groups = []tenantv1alpha1.WorkspaceGroup{
					{Subject: adminGroupID, Role: tenantv1alpha1.MemberRoleAdmin, Name: new("system:authenticated")},
					{Subject: editGroupID, Role: tenantv1alpha1.MemberRoleEdit, Name: new("dev-team")},
					{Subject: viewGroupID, Role: tenantv1alpha1.MemberRoleView, Name: new("dev-team")},
				}
			})

			roleBindings := func() []rbacv1.RoleBinding {
				var list rbacv1.RoleBindingList
				Expect(k8sClient.List(ctx, &list, client.InNamespace(namespaceName))).To(Succeed())
				return list.Items
			}

			It("should give access by id alone, also to two groups that share a name", func() {
				fullyReconcile()

				Expect(roleBindingSubjects(tenantv1alpha1.MemberRoleAdmin)).To(ConsistOf(
					userSubject(adminUser), groupSubject(adminGroupID)))
				Expect(roleBindingSubjects(tenantv1alpha1.MemberRoleEdit)).To(ConsistOf(groupSubject(editGroupID)))
				Expect(roleBindingSubjects(tenantv1alpha1.MemberRoleView)).To(ConsistOf(groupSubject(viewGroupID)))

				Expect(harborFake.desiredMembers).To(ConsistOf(
					harbor.ProjectMember{Kind: harbor.MemberUser, Name: adminUser, RoleID: harbor.RoleProjectAdmin},
					harbor.ProjectMember{Kind: harbor.MemberGroup, Name: adminGroupID, RoleID: harbor.RoleProjectAdmin},
					harbor.ProjectMember{Kind: harbor.MemberGroup, Name: editGroupID, RoleID: harbor.RoleDeveloper},
					harbor.ProjectMember{Kind: harbor.MemberGroup, Name: viewGroupID, RoleID: harbor.RoleGuest},
				))
			})

			It("should leave the cluster and Harbor as they are when a name changes or goes", func() {
				fullyReconcile()
				bindings, members := roleBindings(), harborFake.desiredMembers

				fetchResource(workspace, resourceName, "")
				workspace.Spec.Groups[1].Name = new("platform-team")
				workspace.Spec.Groups[2].Name = nil
				Expect(k8sClient.Update(ctx, workspace)).To(Succeed())
				harborFake.desiredMembers = nil
				executeReconcile()

				Expect(roleBindings()).To(Equal(bindings))
				Expect(harborFake.desiredMembers).To(Equal(members))
			})
		})

		Context("in Harbor", func() {
			It("should add each group as a group member under its id", func() {
				fullyReconcile()

				Expect(harborFake.desiredMembers).To(ConsistOf(
					harbor.ProjectMember{Kind: harbor.MemberUser, Name: adminUser, RoleID: harbor.RoleProjectAdmin},
					harbor.ProjectMember{Kind: harbor.MemberGroup, Name: adminGroupID, RoleID: harbor.RoleProjectAdmin},
					harbor.ProjectMember{Kind: harbor.MemberGroup, Name: editGroupID, RoleID: harbor.RoleDeveloper},
					harbor.ProjectMember{Kind: harbor.MemberGroup, Name: viewGroupID, RoleID: harbor.RoleGuest},
				))
			})

			It("should follow a group's new role and its removal", func() {
				fullyReconcile()

				fetchResource(workspace, resourceName, "")
				workspace.Spec.Groups = []tenantv1alpha1.WorkspaceGroup{
					{Subject: adminGroupID, Role: tenantv1alpha1.MemberRoleAdmin},
					{Subject: editGroupID, Role: tenantv1alpha1.MemberRoleView},
				}
				Expect(k8sClient.Update(ctx, workspace)).To(Succeed())
				executeReconcile()

				Expect(harborFake.desiredMembers).To(ConsistOf(
					harbor.ProjectMember{Kind: harbor.MemberUser, Name: adminUser, RoleID: harbor.RoleProjectAdmin},
					harbor.ProjectMember{Kind: harbor.MemberGroup, Name: adminGroupID, RoleID: harbor.RoleProjectAdmin},
					harbor.ProjectMember{Kind: harbor.MemberGroup, Name: editGroupID, RoleID: harbor.RoleGuest},
				))
			})

			It("should reconcile past a group Harbor rejects, name it on Ready, and recover on retry", func() {
				fetchResource(workspace, resourceName, "")
				workspace.Spec.NetworkIsolation.Enabled = true
				Expect(k8sClient.Update(ctx, workspace)).To(Succeed())

				rejected := harbor.ProjectMember{Kind: harbor.MemberGroup, Name: editGroupID, RoleID: harbor.RoleDeveloper}
				harborFake.failedMembers = []harbor.MemberFailure{{
					Operation: harbor.OperationAdd,
					Member:    rejected,
					Err:       fmt.Errorf("adding group %q: adding project member: unexpected status 500", editGroupID),
				}}

				nsName := types.NamespacedName{Name: resourceName}
				_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nsName})
				Expect(err).To(HaveOccurred(), "the failure goes back to controller-runtime for a retry")

				By("Still binding the groups in the cluster")
				Expect(roleBindingSubjects(tenantv1alpha1.MemberRoleEdit)).To(ConsistOf(
					groupSubject(editGroupID)))

				By("Still creating what is synced after the Harbor members")
				fetchResource(&corev1.Secret{}, ws.ImagePullSecretName, namespaceName)
				fetchResource(&corev1.ServiceAccount{}, ws.ServiceAccountName, namespaceName)
				fetchResource(&networkingv1.NetworkPolicy{}, ws.NetworkPolicyName, namespaceName)

				fetchResource(workspace, resourceName, "")
				readyCond := apimeta.FindStatusCondition(workspace.Status.Conditions, ws.ConditionTypeReady)
				Expect(readyCond).NotTo(BeNil())
				Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
				Expect(readyCond.Reason).To(Equal("HarborMembersFailed"))
				Expect(readyCond.Message).To(ContainSubstring(fmt.Sprintf("group %q", editGroupID)))

				By("Retrying once Harbor accepts the group")
				harborFake.failedMembers = nil
				executeReconcile()

				fetchResource(workspace, resourceName, "")
				readyCond = apimeta.FindStatusCondition(workspace.Status.Conditions, ws.ConditionTypeReady)
				Expect(readyCond).NotTo(BeNil())
				Expect(readyCond.Status).To(Equal(metav1.ConditionTrue))
			})
		})

		Context("when the Harbor member sync fails", func() {
			reconcileExpectingFailure := func() {
				nsName := types.NamespacedName{Name: resourceName}
				_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nsName})
				Expect(err).To(HaveOccurred(), "the failure goes back to controller-runtime for a retry")
			}

			It("should record one Warning carrying every failure, and no Reconciled event", func() {
				recorder := events.NewFakeRecorder(10)
				reconciler.Recorder = recorder
				harborFake.failedMembers = []harbor.MemberFailure{{
					Operation: harbor.OperationAdd,
					Member:    harbor.ProjectMember{Kind: harbor.MemberGroup, Name: editGroupID, RoleID: harbor.RoleDeveloper},
					Err:       fmt.Errorf("adding group %q: adding project member: unexpected status 500", editGroupID),
				}, {
					Operation: harbor.OperationReRole,
					Member:    harbor.ProjectMember{Kind: harbor.MemberGroup, Name: viewGroupID, RoleID: harbor.RoleGuest},
					Err:       fmt.Errorf("updating group %q: updating project member role: unexpected status 403", viewGroupID),
				}}

				reconcileExpectingFailure()

				Expect(recorder.Events).To(HaveLen(1))
				var note string
				Expect(recorder.Events).To(Receive(&note))
				Expect(note).To(HavePrefix("Warning HarborMembersFailed "))
				Expect(note).To(ContainSubstring(fmt.Sprintf("adding group %q: adding project member: unexpected status 500", editGroupID)))
				Expect(note).To(ContainSubstring(fmt.Sprintf("updating group %q: updating project member role: unexpected status 403", viewGroupID)))
			})

			It("should say what access each failed member has, and who is still awaited", func() {
				harborFake.missingUsers = []string{adminUser}
				harborFake.failedMembers = []harbor.MemberFailure{{
					Operation: harbor.OperationAdd,
					Member:    harbor.ProjectMember{Kind: harbor.MemberGroup, Name: editGroupID, RoleID: harbor.RoleDeveloper},
					Err:       fmt.Errorf("adding group %q: adding project member: unexpected status 500", editGroupID),
				}, {
					Operation: harbor.OperationReRole,
					Member:    harbor.ProjectMember{Kind: harbor.MemberGroup, Name: viewGroupID, RoleID: harbor.RoleGuest},
					Err:       fmt.Errorf("updating group %q: updating project member role: unexpected status 500", viewGroupID),
				}, {
					Operation: harbor.OperationRemove,
					Member:    harbor.ProjectMember{Kind: harbor.MemberUser, Name: "left-the-team", RoleID: harbor.RoleDeveloper},
					Err:       goerrors.New(`removing user "left-the-team": removing project member: unexpected status 500`),
				}}

				reconcileExpectingFailure()

				fetchResource(workspace, resourceName, "")
				readyCond := apimeta.FindStatusCondition(workspace.Status.Conditions, ws.ConditionTypeReady)
				Expect(readyCond).NotTo(BeNil())
				Expect(readyCond.Reason).To(Equal("HarborMembersFailed"))
				Expect(readyCond.Message).To(Equal(fmt.Sprintf(
					`Failed to remove these Harbor project members, they may still have access, retrying: user "left-the-team". `+
						`Failed to change the role of these Harbor project members, they may still have the old role, retrying: group %q. `+
						`Failed to add these Harbor project members, retrying: group %q. `+
						`Waiting for Harbor users to be provisioned: admin-user`, viewGroupID, editGroupID)))
			})

			It("should report an operation it has no sentence for after the others", func() {
				harborFake.failedMembers = []harbor.MemberFailure{{
					Operation: "archive",
					Member:    harbor.ProjectMember{Kind: harbor.MemberGroup, Name: editGroupID, RoleID: harbor.RoleDeveloper},
					Err:       fmt.Errorf("archiving group %q: unexpected status 500", editGroupID),
				}, {
					Operation: harbor.OperationAdd,
					Member:    harbor.ProjectMember{Kind: harbor.MemberGroup, Name: viewGroupID, RoleID: harbor.RoleGuest},
					Err:       fmt.Errorf("adding group %q: unexpected status 500", viewGroupID),
				}}

				_, err := reconciler.Reconcile(ctx, reconcile.Request{Name: resourceName})
				Expect(err).To(MatchError(ContainSubstring(fmt.Sprintf("archiving group %q: unexpected status 500", editGroupID))))

				fetchResource(workspace, resourceName, "")
				readyCond := apimeta.FindStatusCondition(workspace.Status.Conditions, ws.ConditionTypeReady)
				Expect(readyCond).NotTo(BeNil())
				Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
				Expect(readyCond.Reason).To(Equal("HarborMembersFailed"))
				Expect(readyCond.Message).To(Equal(fmt.Sprintf(
					`Failed to add these Harbor project members, retrying: group %q. `+
						`Failed to sync these Harbor project members, retrying: group %q`, viewGroupID, editGroupID)))
			})

			manyNames := func() []string {
				names := make([]string, 0, 256)
				for i := range cap(names) {
					names = append(names, fmt.Sprintf("member-%03d-%s", i, strings.Repeat("x", 244)))
				}
				return names
			}
			expectFirstTenNamed := func(reason, messagePrefix string) {
				fetchResource(workspace, resourceName, "")
				readyCond := apimeta.FindStatusCondition(workspace.Status.Conditions, ws.ConditionTypeReady)
				Expect(readyCond).NotTo(BeNil(), "the status patch must go through")
				Expect(readyCond.Reason).To(Equal(reason))
				Expect(readyCond.Message).To(HavePrefix(messagePrefix + "256 in all, the first 10: "))
				Expect(readyCond.Message).To(ContainSubstring("member-009-"))
				Expect(readyCond.Message).NotTo(ContainSubstring("member-010-"))
			}

			DescribeTable("should name only the first few of many failed members",
				func(operation harbor.MemberOperation, messagePrefix string) {
					for _, name := range manyNames() {
						harborFake.failedMembers = append(harborFake.failedMembers, harbor.MemberFailure{
							Operation: operation,
							Member:    harbor.ProjectMember{Kind: harbor.MemberGroup, Name: name, RoleID: harbor.RoleGuest},
							Err:       fmt.Errorf("group %q: unexpected status 500", name),
						})
					}

					reconcileExpectingFailure()

					expectFirstTenNamed("HarborMembersFailed", messagePrefix)
				},
				Entry("adding", harbor.OperationAdd,
					"Failed to add these Harbor project members, retrying: "),
				Entry("changing the role", harbor.OperationReRole,
					"Failed to change the role of these Harbor project members, they may still have the old role, retrying: "),
				Entry("removing", harbor.OperationRemove,
					"Failed to remove these Harbor project members, they may still have access, retrying: "),
			)

			It("should name only the first few of many users Harbor does not know yet", func() {
				harborFake.missingUsers = manyNames()

				executeReconcile()

				expectFirstTenNamed("HarborMembersPending", "Waiting for Harbor users to be provisioned: ")
			})

			It("should keep the Warning within what the API server accepts, and a failed removal in it", func() {
				recorder := events.NewFakeRecorder(10)
				reconciler.Recorder = recorder
				harborAnswer := strings.Repeat("é", 256)
				for _, name := range []string{adminGroupID, editGroupID, viewGroupID} {
					harborFake.failedMembers = append(harborFake.failedMembers, harbor.MemberFailure{
						Operation: harbor.OperationAdd,
						Member:    harbor.ProjectMember{Kind: harbor.MemberGroup, Name: name, RoleID: harbor.RoleGuest},
						Err:       fmt.Errorf("adding group %q: unexpected status 500: %s", name, harborAnswer),
					})
				}
				harborFake.failedMembers = append(harborFake.failedMembers, harbor.MemberFailure{
					Operation: harbor.OperationRemove,
					Member:    harbor.ProjectMember{Kind: harbor.MemberGroup, Name: "ex-team", RoleID: harbor.RoleGuest},
					Err:       fmt.Errorf("removing group %q: unexpected status 403: %s", "ex-team", harborAnswer),
				})

				reconcileExpectingFailure()

				var note string
				Expect(recorder.Events).To(Receive(&note))
				note, found := strings.CutPrefix(note, "Warning HarborMembersFailed ")
				Expect(found).To(BeTrue())
				Expect(len(note)).To(BeNumerically("<=", 1024))
				Expect(utf8.ValidString(note)).To(BeTrue(), "the cut must not split a character")
				Expect(note).To(ContainSubstring(`removing group "ex-team": unexpected status 403`))
				Expect(note).To(ContainSubstring(fmt.Sprintf("adding group %q: unexpected status 500", adminGroupID)))
			})

			Context("and a later step fails too", func() {
				const mayStillHaveAccess = `Failed to remove these Harbor project members, they may still have access, retrying: group "ex-team"`

				BeforeEach(func() {
					harborFake.failedMembers = []harbor.MemberFailure{{
						Operation: harbor.OperationRemove,
						Member:    harbor.ProjectMember{Kind: harbor.MemberGroup, Name: "ex-team", RoleID: harbor.RoleDeveloper},
						Err:       goerrors.New(`removing group "ex-team": removing project member: unexpected status 500`),
					}}
				})

				expectBothReported := func(laterError string) {
					recorder := events.NewFakeRecorder(10)
					reconciler.Recorder = recorder

					reconcileExpectingFailure()

					fetchResource(workspace, resourceName, "")
					readyCond := apimeta.FindStatusCondition(workspace.Status.Conditions, ws.ConditionTypeReady)
					Expect(readyCond).NotTo(BeNil())
					Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
					Expect(readyCond.Reason).To(Equal("ReconcileError"))
					Expect(readyCond.Message).To(HaveSuffix(laterError + ". " + mayStillHaveAccess))
					Expect(recorder.Events).To(HaveLen(1), "one Warning carries both")
					Expect(recorder.Events).To(Receive(Equal("Warning ReconcileError " + readyCond.Message)))
				}

				It("should report both when the robot account cannot be ensured", func() {
					harborFake.robotErr = goerrors.New("connection refused")

					expectBothReported("ensuring Harbor robot account: connection refused")
				})

				It("should report both when the robot's secret cannot be refreshed", func() {
					harborFake.robotExists = true
					harborFake.refreshErr = goerrors.New("connection refused")

					expectBothReported("refreshing Harbor robot secret: connection refused")
				})

				It("should report both when the image pull Secret cannot be read", func() {
					harborFake.robotExists = true
					interceptReconcilerClient(interceptor.Funcs{
						Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							if key.Name == ws.ImagePullSecretName {
								return goerrors.New("the API server is away")
							}
							return c.Get(ctx, key, obj, opts...)
						},
					})

					expectBothReported("checking image pull Secret: the API server is away")
				})

				DescribeTable("should report both when an object cannot be written",
					func(isFailing func(client.Object) bool) {
						refused := goerrors.New("the API server refused the write")
						interceptReconcilerClient(interceptor.Funcs{
							Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
								if isFailing(obj) {
									return refused
								}
								return c.Create(ctx, obj, opts...)
							},
							Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
								if isFailing(obj) {
									return refused
								}
								return c.Delete(ctx, obj, opts...)
							},
						})

						expectBothReported(refused.Error())
					},
					Entry("image pull Secret", isObject[*corev1.Secret]),
					Entry("default ServiceAccount", func(obj client.Object) bool {
						return isObject[*corev1.ServiceAccount](obj) && obj.GetName() == "default"
					}),
					Entry("HelmRepository", isObject[*sourcev1.HelmRepository]),
					Entry("deployer ServiceAccount", func(obj client.Object) bool {
						return isObject[*corev1.ServiceAccount](obj) && obj.GetName() == ws.ServiceAccountName
					}),
					Entry("token reviewer ClusterRoleBinding", isObject[*rbacv1.ClusterRoleBinding]),
					Entry("ResourceQuota", isObject[*corev1.ResourceQuota]),
					Entry("LimitRange", isObject[*corev1.LimitRange]),
					Entry("NetworkPolicy", isObject[*networkingv1.NetworkPolicy]),
				)

				It("should still raise the Warning when the status cannot be written", func() {
					failed := harborFake.failedMembers
					harborFake.failedMembers = nil
					fullyReconcile()

					harborFake.failedMembers = failed
					recorder := events.NewFakeRecorder(10)
					reconciler.Recorder = recorder
					interceptReconcilerClient(interceptor.Funcs{
						SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
							return goerrors.New("the API server refused the status")
						},
					})

					_, err := reconciler.Reconcile(ctx, reconcile.Request{Name: resourceName})
					Expect(err).To(MatchError(And(
						ContainSubstring("the API server refused the status"),
						ContainSubstring(`removing group "ex-team"`),
					)))
					Expect(recorder.Events).To(Receive(And(
						HavePrefix("Warning HarborMembersFailed "), ContainSubstring(`removing group "ex-team"`))))
				})

				It("should log the failed member", func() {
					harborFake.robotErr = goerrors.New("connection refused")
					var logs strings.Builder
					ctx = log.IntoContext(ctx, zap.New(zap.WriteTo(&logs)))

					reconcileExpectingFailure()

					Expect(logs.String()).To(ContainSubstring(
						`removing group \"ex-team\": removing project member: unexpected status 500`))
				})
			})
		})

		Context("when Harbor cannot be used at all", func() {
			keepOnlyTheEditGroup := func() {
				fetchResource(workspace, resourceName, "")
				workspace.Spec.Groups = []tenantv1alpha1.WorkspaceGroup{
					{Subject: editGroupID, Role: tenantv1alpha1.MemberRoleEdit},
				}
				Expect(k8sClient.Update(ctx, workspace)).To(Succeed())
			}
			reconcileError := func() error {
				nsName := types.NamespacedName{Name: resourceName}
				_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nsName})
				return err
			}
			expectReadyFalse := func(messagePart string) {
				fetchResource(workspace, resourceName, "")
				readyCond := apimeta.FindStatusCondition(workspace.Status.Conditions, ws.ConditionTypeReady)
				Expect(readyCond).NotTo(BeNil())
				Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
				Expect(readyCond.Message).To(ContainSubstring(messagePart))
			}

			It("should revoke a removed group in the cluster while Harbor's member list cannot be read", func() {
				fullyReconcile()
				Expect(roleBindingSubjects(tenantv1alpha1.MemberRoleAdmin)).To(ConsistOf(
					userSubject(adminUser), groupSubject(adminGroupID)))

				harborFake.membersErr = goerrors.New("listing project members: unexpected status 503")
				keepOnlyTheEditGroup()

				Expect(reconcileError()).To(MatchError(ContainSubstring("unexpected status 503")))
				Expect(roleBindingSubjects(tenantv1alpha1.MemberRoleAdmin)).To(ConsistOf(userSubject(adminUser)))
				expectReadyFalse("unexpected status 503")
			})

			It("should keep the RoleBinding references in the status in step with the cluster", func() {
				fullyReconcile()
				harborFake.membersErr = goerrors.New("listing project members: unexpected status 503")

				By("Dropping every group")
				fetchResource(workspace, resourceName, "")
				groups := workspace.Spec.Groups
				workspace.Spec.Groups = nil
				Expect(k8sClient.Update(ctx, workspace)).To(Succeed())
				Expect(reconcileError()).To(HaveOccurred())

				fetchResource(workspace, resourceName, "")
				Expect(workspace.Status.RoleBindingRefs).To(Equal(roleBindingRefs(tenantv1alpha1.MemberRoleAdmin)))

				By("Adding the groups again")
				workspace.Spec.Groups = groups
				Expect(k8sClient.Update(ctx, workspace)).To(Succeed())
				Expect(reconcileError()).To(HaveOccurred())

				fetchResource(workspace, resourceName, "")
				Expect(workspace.Status.RoleBindingRefs).To(Equal(roleBindingRefs(
					tenantv1alpha1.MemberRoleAdmin, tenantv1alpha1.MemberRoleEdit, tenantv1alpha1.MemberRoleView)))
			})

			It("should revoke a removed group in the cluster while the Harbor credentials Secret is missing", func() {
				fullyReconcile()
				Expect(roleBindingSubjects(tenantv1alpha1.MemberRoleAdmin)).To(ConsistOf(
					userSubject(adminUser), groupSubject(adminGroupID)))

				By("Taking the operator's Harbor Secret away, for this spec only")
				var secret corev1.Secret
				fetchResource(&secret, ws.OperatorSecretName, ws.OperatorNamespace)
				Expect(k8sClient.Delete(ctx, &secret)).To(Succeed())
				DeferCleanup(func() {
					Expect(k8sClient.Create(ctx, &corev1.Secret{
						Name:      ws.OperatorSecretName,
						Namespace: ws.OperatorNamespace,
						Data:      secret.Data,
					})).To(Succeed())
				})
				keepOnlyTheEditGroup()

				Expect(reconcileError()).To(MatchError(ContainSubstring("reading Harbor credentials")))
				Expect(roleBindingSubjects(tenantv1alpha1.MemberRoleAdmin)).To(ConsistOf(userSubject(adminUser)))
				expectReadyFalse("reading Harbor credentials")
				Expect(workspace.Status.RoleBindingRefs).To(Equal(roleBindingRefs(
					tenantv1alpha1.MemberRoleAdmin, tenantv1alpha1.MemberRoleEdit)))
			})
		})

		Context("when the status changes on the way", func() {
			// The first status patch of a new workspace records the RoleBindings.
			beforeFirstStatusPatch := func(do func() error) {
				first := true
				interceptReconcilerClient(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, c client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						if first {
							first = false
							if err := do(); err != nil {
								return err
							}
						}
						return c.SubResource(subResource).Patch(ctx, obj, patch, opts...)
					},
				})
			}

			It("should retry when the RoleBinding references cannot be written", func() {
				beforeFirstStatusPatch(func() error { return goerrors.New("the API server refused the status") })

				_, err := reconciler.Reconcile(ctx, reconcile.Request{Name: resourceName})
				Expect(err).To(MatchError(ContainSubstring("the API server refused the status")))
			})

			It("should finish with the spec the RoleBindings came from when a newer one arrives", func() {
				fetchResource(workspace, resourceName, "")
				reconciledGeneration := workspace.Generation
				beforeFirstStatusPatch(func() error {
					workspace.Spec.Groups = nil
					return k8sClient.Update(ctx, workspace)
				})

				executeReconcile()

				Expect(harborFake.desiredMembers).To(ContainElement(HaveField("Name", editGroupID)))
				fetchResource(workspace, resourceName, "")
				Expect(workspace.Generation).To(BeNumerically(">", reconciledGeneration))
				Expect(workspace.Status.ObservedGeneration).To(Equal(reconciledGeneration))
			})

			It("should list no RoleBinding that could not be created", func() {
				interceptReconcilerClient(interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if isObject[*rbacv1.RoleBinding](obj) {
							return goerrors.New("the API server refused the write")
						}
						return c.Create(ctx, obj, opts...)
					},
				})

				_, err := reconciler.Reconcile(ctx, reconcile.Request{Name: resourceName})
				Expect(err).To(MatchError(ContainSubstring("the API server refused the write")))

				fetchResource(workspace, resourceName, "")
				Expect(workspace.Status.RoleBindingRefs).To(BeEmpty())
			})
		})
	})

	Context("Validating Admission Policy (Ownership)", func() {
		createImpersonatedClient := func(user string) client.Client {
			cfgCopy := *cfg
			cfgCopy.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: []string{"system:authenticated"}}
			c, err := client.New(&cfgCopy, client.Options{Scheme: k8sClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			return c
		}

		It("should enforce admin-only modifications", func() {
			By("Allowing admin update")
			adminClient := createImpersonatedClient(adminUser)
			var latestWs tenantv1alpha1.Workspace
			fetchResource(&latestWs, resourceName, "")

			latestWs.Spec.NetworkIsolation.Enabled = true
			Expect(adminClient.Update(ctx, &latestWs)).To(Succeed())

			By("Denying non-admin update")
			viewClient := createImpersonatedClient(viewUser)
			fetchResource(&latestWs, resourceName, "")

			latestWs.Spec.NetworkIsolation.Enabled = false
			err := viewClient.Update(ctx, &latestWs)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("only users with the 'admin' role"))
		})
	})

	Context("Domain Helpers", func() {
		It("should generate correct labels", func() {
			wsLabels := ws.LabelsForWorkspace("workspace-name", "v1")
			Expect(wsLabels).To(HaveKeyWithValue(labels.Name, "workspace-name"))
			Expect(wsLabels).To(HaveKeyWithValue(labels.Version, "v1"))
			Expect(wsLabels).To(HaveKeyWithValue(labels.Component, "workspace"))
			Expect(wsLabels).To(HaveKeyWithValue(labels.PartOf, "otterscale-system"))
			Expect(wsLabels).To(HaveKeyWithValue(labels.ManagedBy, "tenant-operator"))
		})

		It("should check ownership correctly", func() {
			uid := types.UID("12345")
			refs := []metav1.OwnerReference{{UID: uid}}
			Expect(ws.IsOwned(refs, uid)).To(BeTrue())
			Expect(ws.IsOwned(refs, "other")).To(BeFalse())
		})

		It("should keep the role RoleBinding names stable", func() {
			Expect(ws.WorkspaceRoleBindingName(tenantv1alpha1.MemberRoleAdmin)).To(Equal("workspace-role-binding-admin"))
			Expect(ws.WorkspaceRoleBindingName(tenantv1alpha1.MemberRoleEdit)).To(Equal("workspace-role-binding-edit"))
			Expect(ws.WorkspaceRoleBindingName(tenantv1alpha1.MemberRoleView)).To(Equal("workspace-role-binding-view"))
		})
	})
})

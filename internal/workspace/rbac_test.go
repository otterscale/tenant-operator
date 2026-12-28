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
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	tenantv1alpha1 "github.com/otterscale/tenant-operator/api/v1alpha1"
)

func TestHeldRolesKeepOneOrder(t *testing.T) {
	t.Parallel()

	w := workspaceForErrorTest()
	w.Spec.Groups = []tenantv1alpha1.WorkspaceGroup{
		{Subject: "auditors", Role: tenantv1alpha1.MemberRoleView},
		{Subject: "dev-team", Role: tenantv1alpha1.MemberRoleEdit},
	}
	// A map's random order comes out sorted often enough to pass a single call.
	for range 100 {
		if got := HeldRoles(w); !slices.Equal(got, tenantv1alpha1.AllMemberRoles()) {
			t.Fatalf("HeldRoles = %v, want %v", got, tenantv1alpha1.AllMemberRoles())
		}
	}
}

func TestGroupPrefixWithSurroundingWhitespace(t *testing.T) {
	t.Parallel()

	for _, prefix := range []string{"oidc:\n", " oidc:", "oidc: ", "  "} {
		t.Run(prefix, func(t *testing.T) {
			t.Parallel()

			scheme := runtime.NewScheme()
			for _, add := range []func(*runtime.Scheme) error{
				corev1.AddToScheme, rbacv1.AddToScheme, tenantv1alpha1.AddToScheme,
			} {
				if err := add(scheme); err != nil {
					t.Fatalf("building scheme: %v", err)
				}
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.ConfigMap{
				Name:      OperatorConfigName,
				Namespace: OperatorNamespace,
				Data:      map[string]string{GroupPrefixKey: prefix},
			}).Build()

			w := workspaceForErrorTest()
			w.Spec.Groups = []tenantv1alpha1.WorkspaceGroup{{Subject: "dev-team", Role: tenantv1alpha1.MemberRoleEdit}}
			err := ReconcileRoleBindings(context.Background(), c, scheme, w, "v0")
			if want := "key GroupPrefix of ConfigMap otterscale-system/tenant-operator-config"; err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("error = %v, want it to name the %s", err, want)
			}

			w.Spec.Groups = nil
			if err := ReconcileRoleBindings(context.Background(), c, scheme, w, "v0"); err != nil {
				t.Errorf("a workspace without groups does not use the prefix, got: %v", err)
			}
			var binding rbacv1.RoleBinding
			key := client.ObjectKey{Name: WorkspaceRoleBindingName(tenantv1alpha1.MemberRoleAdmin), Namespace: w.Spec.Namespace}
			if err := c.Get(context.Background(), key, &binding); err != nil {
				t.Errorf("the members of a workspace without groups are not bound: %v", err)
			}
		})
	}
}

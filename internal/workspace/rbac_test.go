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
	"slices"
	"testing"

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

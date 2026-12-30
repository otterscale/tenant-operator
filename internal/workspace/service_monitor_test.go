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
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	fakediscovery "k8s.io/client-go/discovery/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	tenantv1alpha1 "github.com/otterscale/tenant-operator/api/v1alpha1"
)

// Only OpenShift with prometheus-operator's API needs a ServiceMonitor per workspace.
func TestNeedsModelServiceMonitor(t *testing.T) {
	cases := []struct {
		name   string
		groups []string
		want   bool
	}{
		{"OpenShift", []string{"config.openshift.io", "monitoring.coreos.com"}, true},
		{"prometheus-stack without OpenShift", []string{"monitoring.coreos.com"}, false},
		{"OpenShift without ServiceMonitors", []string{"config.openshift.io"}, false},
		{"neither", nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := &fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{}}
			for _, g := range c.groups {
				d.Resources = append(d.Resources, &metav1.APIResourceList{GroupVersion: g + "/v1"})
			}
			got, err := NeedsModelServiceMonitor(d)
			if err != nil {
				t.Fatalf("NeedsModelServiceMonitor returned error: %v", err)
			}
			if got != c.want {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

// Enabled, the workspace's namespace gets the ServiceMonitor of its models, owned by the Workspace.
func TestReconcileServiceMonitorCreates(t *testing.T) {
	k8sClient, scheme, w := newServiceMonitorTestClient(t)

	if err := ReconcileServiceMonitor(context.Background(), k8sClient, scheme, w, "test-version", true); err != nil {
		t.Fatalf("ReconcileServiceMonitor returned error: %v", err)
	}

	sm := getServiceMonitor(t, k8sClient, w.Spec.Namespace)
	labels, _, _ := unstructured.NestedStringMap(sm.Object, "spec", "selector", "matchLabels")
	if labels["app.kubernetes.io/component"] != "llminferenceservice-workload" || labels["app.kubernetes.io/part-of"] != "llminferenceservice" {
		t.Errorf("unexpected selector %v", labels)
	}
	endpoints, _, _ := unstructured.NestedSlice(sm.Object, "spec", "endpoints")
	if len(endpoints) != 2 {
		t.Fatalf("expected 2 endpoints, got %d", len(endpoints))
	}
	if port := endpoints[0].(map[string]any)["port"]; port != "http" {
		t.Errorf("expected the first endpoint on port http, got %v", port)
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(sm.Object, "spec", "namespaceSelector"); found {
		t.Error("a namespaceSelector would be ignored by OpenShift's user workload monitoring")
	}
	owner := metav1.GetControllerOf(sm)
	if owner == nil || owner.UID != w.UID {
		t.Errorf("expected Workspace owner with UID %q, got %v", w.UID, owner)
	}
}

// A ServiceMonitor of the same name made by hand is taken over and given the Workspace as owner.
func TestReconcileServiceMonitorAdopts(t *testing.T) {
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(ServiceMonitorGVK)
	existing.SetName(ModelServiceMonitorName)
	existing.SetNamespace("test-namespace")
	_ = unstructured.SetNestedField(existing.Object, map[string]any{"endpoints": []any{}}, "spec")
	k8sClient, scheme, w := newServiceMonitorTestClient(t, existing)

	if err := ReconcileServiceMonitor(context.Background(), k8sClient, scheme, w, "test-version", true); err != nil {
		t.Fatalf("ReconcileServiceMonitor returned error: %v", err)
	}

	sm := getServiceMonitor(t, k8sClient, w.Spec.Namespace)
	if endpoints, _, _ := unstructured.NestedSlice(sm.Object, "spec", "endpoints"); len(endpoints) != 2 {
		t.Errorf("expected the spec rewritten with 2 endpoints, got %d", len(endpoints))
	}
	if metav1.GetControllerOf(sm) == nil {
		t.Error("expected the Workspace set as owner")
	}
}

// Disabled, it makes nothing: the cluster may not serve ServiceMonitors.
func TestReconcileServiceMonitorDisabled(t *testing.T) {
	k8sClient, scheme, w := newServiceMonitorTestClient(t)

	if err := ReconcileServiceMonitor(context.Background(), k8sClient, scheme, w, "test-version", false); err != nil {
		t.Fatalf("ReconcileServiceMonitor returned error: %v", err)
	}

	sm := &unstructured.Unstructured{}
	sm.SetGroupVersionKind(ServiceMonitorGVK)
	err := k8sClient.Get(context.Background(), client.ObjectKey{Name: ModelServiceMonitorName, Namespace: w.Spec.Namespace}, sm)
	if !apierrors.IsNotFound(err) {
		t.Errorf("expected no ServiceMonitor, got %v", err)
	}
}

func newServiceMonitorTestClient(t *testing.T, objects ...client.Object) (client.Client, *runtime.Scheme, *tenantv1alpha1.Workspace) {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := tenantv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add Workspace types to scheme: %v", err)
	}
	w := &tenantv1alpha1.Workspace{
		Name: "test-workspace",
		UID:  types.UID("test-workspace-uid"),
		Spec: tenantv1alpha1.WorkspaceSpec{Namespace: "test-namespace"},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	return k8sClient, scheme, w
}

func getServiceMonitor(t *testing.T, k8sClient client.Client, namespace string) *unstructured.Unstructured {
	t.Helper()

	sm := &unstructured.Unstructured{}
	sm.SetGroupVersionKind(ServiceMonitorGVK)
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: ModelServiceMonitorName, Namespace: namespace}, sm); err != nil {
		t.Fatalf("failed to get ServiceMonitor: %v", err)
	}
	return sm
}

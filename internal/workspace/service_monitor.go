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

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlutil "sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	tenantv1alpha1 "github.com/otterscale/tenant-operator/api/v1alpha1"
)

// ModelServiceMonitorName is the ServiceMonitor that scrapes the workspace's
// LLMInferenceService workloads.
const ModelServiceMonitorName = "kserve-llmisvc"

// ServiceMonitorGVK is the prometheus-operator ServiceMonitor kind. It is
// handled as unstructured, so the operator neither imports prometheus-operator
// nor needs its CRD where it creates no ServiceMonitor.
var ServiceMonitorGVK = schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "ServiceMonitor"}

// openShiftConfigGroup is served only by OpenShift.
const openShiftConfigGroup = "config.openshift.io"

// NeedsModelServiceMonitor reports whether workspaces need a ServiceMonitor of
// their own for their models: on OpenShift, whose user workload monitoring
// ignores a ServiceMonitor's namespaceSelector and scrapes only the
// ServiceMonitor's own namespace, so kserve's cluster-wide one never reaches a
// workspace. Elsewhere prometheus-stack scrapes them through kserve's, and a
// second ServiceMonitor would scrape every model twice.
func NeedsModelServiceMonitor(d discovery.DiscoveryInterface) (bool, error) {
	groups, err := d.ServerGroups()
	if err != nil {
		return false, fmt.Errorf("listing API groups: %w", err)
	}
	openShift, monitoring := false, false
	for _, g := range groups.Groups {
		switch g.Name {
		case openShiftConfigGroup:
			openShift = true
		case ServiceMonitorGVK.Group:
			monitoring = true
		}
	}
	return openShift && monitoring, nil
}

// ReconcileServiceMonitor ensures the workspace's namespace has the
// ServiceMonitor of its models when enabled. Disabled, it touches nothing: the
// cluster may not serve ServiceMonitors at all.
func ReconcileServiceMonitor(ctx context.Context, c client.Client, scheme *runtime.Scheme, w *tenantv1alpha1.Workspace, version string, enabled bool) error {
	if !enabled {
		return nil
	}
	sm := &unstructured.Unstructured{}
	sm.SetGroupVersionKind(ServiceMonitorGVK)
	sm.SetName(ModelServiceMonitorName)
	sm.SetNamespace(w.Spec.Namespace)

	op, err := ctrlutil.CreateOrUpdate(ctx, c, sm, func() error {
		sm.SetLabels(LabelsForWorkspace(w.Name, version))
		// The same selector and relabeling as kserve-configs' cluster-wide
		// ServiceMonitor, so the dashboard's queries see the same labels.
		spec := map[string]any{
			"selector": map[string]any{
				"matchLabels": map[string]any{
					"app.kubernetes.io/component": "llminferenceservice-workload",
					"app.kubernetes.io/part-of":   "llminferenceservice",
				},
			},
			"endpoints": []any{
				modelEndpoint("http"),
				modelEndpoint("https"),
			},
		}
		if err := unstructured.SetNestedField(sm.Object, spec, "spec"); err != nil {
			return err
		}
		return ctrlutil.SetControllerReference(w, sm, scheme)
	})
	if err != nil {
		return fmt.Errorf("reconciling ServiceMonitor: %w", err)
	}
	if op != ctrlutil.OperationResultNone {
		log.FromContext(ctx).Info("ServiceMonitor reconciled", "operation", op, "name", sm.GetName())
	}
	return nil
}

func modelEndpoint(port string) map[string]any {
	return map[string]any{
		"port":          port,
		"path":          "/metrics",
		"interval":      "15s",
		"scrapeTimeout": "15s",
		"relabelings": []any{
			map[string]any{
				"action":       "replace",
				"sourceLabels": []any{"__meta_kubernetes_service_label_app_kubernetes_io_name"},
				"targetLabel":  "llm_inference_service",
			},
		},
	}
}

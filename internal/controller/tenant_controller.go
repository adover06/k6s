/*
Copyright 2026.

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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1alpha1 "github.com/adover06/k6s/api/v1alpha1"
)

// defaultWorkspaceImage is used when a Tenant enables a workspace without
// naming an image.
const defaultWorkspaceImage = "quay.io/jupyter/minimal-notebook:latest"

// workspaceAppLabel selects the workspace pods behind the workspace Service.
const workspaceAppLabel = "k6s-workspace"

// gpuResource is the extended resource NVIDIA's device plugin advertises.
const gpuResource corev1.ResourceName = "nvidia.com/gpu"

// tenantLabel links a namespace back to the Tenant that owns it. The namespace
// is tracked by this label rather than an owner reference on purpose; M4
// explains why (so deletion policy can decide the namespace's fate).
const tenantLabel = "platform.k6s.dev/tenant"

// TenantReconciler reconciles a Tenant object
type TenantReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

// +kubebuilder:rbac:groups=platform.k6s.dev,resources=tenants,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=platform.k6s.dev,resources=tenants/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=platform.k6s.dev,resources=tenants/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=resourcequotas,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,verbs=bind,resourceNames=admin
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete

// Reconcile keeps a Tenant's three children in sync: a namespace, a
// ResourceQuota, and an admin RoleBinding. It is deliberately boring — fetch,
// then ensure each child with CreateOrUpdate, which makes the loop idempotent.
func (r *TenantReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var tenant platformv1alpha1.Tenant
	if err := r.Get(ctx, req.NamespacedName, &tenant); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	nsName := tenant.NamespaceName()

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, ns, func() error {
		if ns.Labels == nil {
			ns.Labels = map[string]string{}
		}
		ns.Labels[tenantLabel] = tenant.Name
		return nil
	}); err != nil {
		return ctrl.Result{}, err
	}

	quota := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "tenant-quota", Namespace: nsName}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, quota, func() error {
		quota.Spec.Hard = corev1.ResourceList{
			corev1.ResourceRequestsCPU:    tenant.Spec.Quota.CPU,
			corev1.ResourceRequestsMemory: tenant.Spec.Quota.Memory,
			corev1.ResourcePods:           *resource.NewQuantity(int64(tenant.Spec.Quota.Pods), resource.DecimalSI),
		}
		return controllerutil.SetControllerReference(&tenant, quota, r.Scheme)
	}); err != nil {
		return ctrl.Result{}, err
	}

	rb := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "tenant-admins", Namespace: nsName}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, rb, func() error {
		rb.RoleRef = rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "admin"}
		rb.Subjects = tenant.Spec.Admins
		return controllerutil.SetControllerReference(&tenant, rb, r.Scheme)
	}); err != nil {
		return ctrl.Result{}, err
	}

	if tenant.Spec.Workspace.Enabled {
		if err := r.ensureWorkspace(ctx, &tenant, nsName); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, nil
}

// ensureWorkspace launches (or keeps in sync) a browser-accessible Jupyter
// workspace in the tenant namespace: one Deployment plus a ClusterIP Service on
// port 8888. The workspace is the user's "connect to your resource" entry
// point; reach it with `kubectl port-forward` locally or an Ingress in prod.
func (r *TenantReconciler) ensureWorkspace(ctx context.Context, tenant *platformv1alpha1.Tenant, nsName string) error {
	image := tenant.Spec.Workspace.Image
	if image == "" {
		image = defaultWorkspaceImage
	}
	selector := map[string]string{"app": workspaceAppLabel}
	labels := map[string]string{"app": workspaceAppLabel, tenantLabel: tenant.Name}

	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "workspace", Namespace: nsName}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, dep, func() error {
		replicas := int32(1)
		dep.Labels = labels
		dep.Spec.Replicas = &replicas
		dep.Spec.Selector = &metav1.LabelSelector{MatchLabels: selector}
		dep.Spec.Template.Labels = selector

		container := corev1.Container{
			Name:  "notebook",
			Image: image,
			Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 8888}},
			// A fixed token keeps the MVP simple; the user connects with ?token=k6s.
			Env: []corev1.EnvVar{{Name: "JUPYTER_TOKEN", Value: "k6s"}},
			Resources: corev1.ResourceRequirements{
				// Requests satisfy the namespace ResourceQuota (requests.cpu/memory).
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("250m"),
					corev1.ResourceMemory: resource.MustParse("512Mi"),
				},
				Limits: corev1.ResourceList{},
			},
		}
		if g := tenant.Spec.Workspace.GPUs; g > 0 {
			container.Resources.Limits[gpuResource] = *resource.NewQuantity(int64(g), resource.DecimalSI)
		}
		dep.Spec.Template.Spec.Containers = []corev1.Container{container}
		return controllerutil.SetControllerReference(tenant, dep, r.Scheme)
	}); err != nil {
		return err
	}

	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "workspace", Namespace: nsName}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
		svc.Labels = labels
		svc.Spec.Selector = selector
		svc.Spec.Ports = []corev1.ServicePort{{
			Name:       "http",
			Port:       8888,
			TargetPort: intstr.FromInt(8888),
		}}
		return controllerutil.SetControllerReference(tenant, svc, r.Scheme)
	}); err != nil {
		return err
	}
	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *TenantReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1alpha1.Tenant{}).
		Owns(&corev1.ResourceQuota{}).
		Owns(&rbacv1.RoleBinding{}).
		Named("tenant").
		Complete(r)
}

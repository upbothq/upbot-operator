package controller

import (
	"context"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"

	monitoringv1alpha1 "github.com/upbothq/upbot-operator/api/v1alpha1"
)

// monitorTarget is what a Monitor watches in the cluster: the pods its traffic goes to, the Services
// in front of them and the Deployments that roll them out.
type monitorTarget struct {
	// ExternalID is the ID of the monitor in Upbot, the one events are sent for
	ExternalID  string
	Pods        []labels.Selector
	Services    []string
	Deployments []string
}

func (t monitorTarget) matchesPod(pod *corev1.Pod) bool {
	podLabels := labels.Set(pod.Labels)
	for _, selector := range t.Pods {
		if selector.Matches(podLabels) {
			return true
		}
	}
	return false
}

func contains(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}

// targetResolver finds the Monitors an object is about. Everything it reads comes from the
// manager's cache, so resolving on each change stays cheap.
type targetResolver struct {
	client.Client
}

// targets lists what each synced Monitor of the namespace watches. Monitors not yet in Upbot are
// left out: there is nothing to attach their events to.
func (r targetResolver) targets(ctx context.Context, namespace string) ([]monitorTarget, error) {
	var monitors monitoringv1alpha1.MonitorList
	if err := r.List(ctx, &monitors, client.InNamespace(namespace)); err != nil {
		return nil, err
	}

	var targets []monitorTarget
	for i := range monitors.Items {
		monitor := &monitors.Items[i]
		if monitor.Status.ExternalID == "" || !monitor.DeletionTimestamp.IsZero() {
			continue
		}

		target, err := r.targetOf(ctx, monitor)
		if err != nil {
			return nil, err
		}
		if len(target.Pods) > 0 || len(target.Services) > 0 || len(target.Deployments) > 0 {
			targets = append(targets, target)
		}
	}
	return targets, nil
}

func (r targetResolver) targetOf(ctx context.Context, monitor *monitoringv1alpha1.Monitor) (monitorTarget, error) {
	target := monitorTarget{ExternalID: monitor.Status.ExternalID}

	if ref := monitor.Spec.WorkloadRef; ref != nil {
		selector, podLabels, err := r.workload(ctx, monitor.Namespace, ref)
		if err != nil || selector == nil {
			return target, err
		}
		target.Pods = append(target.Pods, selector)
		if ref.Kind == "Deployment" {
			target.Deployments = append(target.Deployments, ref.Name)
		}

		// The Services in front of the workload: the ones selecting its pods
		var services corev1.ServiceList
		if err := r.List(ctx, &services, client.InNamespace(monitor.Namespace)); err != nil {
			return target, err
		}
		for _, service := range services.Items {
			if len(service.Spec.Selector) > 0 && labels.SelectorFromSet(service.Spec.Selector).Matches(podLabels) {
				target.Services = append(target.Services, service.Name)
			}
		}
		return target, nil
	}

	// A monitor of the Ingress watcher: the Services behind the Ingress, the pods they select
	source := monitor.Annotations[sourceIngressAnnotation]
	if monitor.Labels[sourceLabel] != sourceIngressWatcher || source == "" {
		return target, nil
	}
	namespace, name, found := strings.Cut(source, "/")
	if !found || namespace != monitor.Namespace {
		return target, nil
	}

	var ingress networkingv1.Ingress
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &ingress); err != nil {
		return target, client.IgnoreNotFound(err)
	}

	for _, serviceName := range ingressServices(&ingress) {
		var service corev1.Service
		if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: serviceName}, &service); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return target, err
		}
		target.Services = append(target.Services, serviceName)

		// A Service without selector (ExternalName, manual endpoints) has no pods here
		if len(service.Spec.Selector) == 0 {
			continue
		}
		selector := labels.SelectorFromSet(service.Spec.Selector)
		target.Pods = append(target.Pods, selector)

		deployments, err := r.deploymentsSelectedBy(ctx, namespace, selector)
		if err != nil {
			return target, err
		}
		for _, deployment := range deployments {
			if !contains(target.Deployments, deployment) {
				target.Deployments = append(target.Deployments, deployment)
			}
		}
	}
	return target, nil
}

// workload is the pod selector and the pod labels of a Deployment, StatefulSet or DaemonSet, a nil
// selector when it does not exist (yet).
func (r targetResolver) workload(ctx context.Context, namespace string, ref *monitoringv1alpha1.WorkloadRef) (labels.Selector, labels.Set, error) {
	key := client.ObjectKey{Namespace: namespace, Name: ref.Name}
	var selector *metav1.LabelSelector
	var template corev1.PodTemplateSpec

	switch ref.Kind {
	case "Deployment":
		var workload appsv1.Deployment
		if err := r.Get(ctx, key, &workload); err != nil {
			return nil, nil, client.IgnoreNotFound(err)
		}
		selector, template = workload.Spec.Selector, workload.Spec.Template
	case "StatefulSet":
		var workload appsv1.StatefulSet
		if err := r.Get(ctx, key, &workload); err != nil {
			return nil, nil, client.IgnoreNotFound(err)
		}
		selector, template = workload.Spec.Selector, workload.Spec.Template
	case "DaemonSet":
		var workload appsv1.DaemonSet
		if err := r.Get(ctx, key, &workload); err != nil {
			return nil, nil, client.IgnoreNotFound(err)
		}
		selector, template = workload.Spec.Selector, workload.Spec.Template
	default:
		return nil, nil, nil
	}

	if selector == nil {
		return nil, nil, nil
	}
	podSelector, err := metav1.LabelSelectorAsSelector(selector)
	return podSelector, labels.Set(template.Labels), err
}

// deploymentsSelectedBy lists the Deployments whose pods a Service selector matches.
func (r targetResolver) deploymentsSelectedBy(ctx context.Context, namespace string, selector labels.Selector) ([]string, error) {
	var deployments appsv1.DeploymentList
	if err := r.List(ctx, &deployments, client.InNamespace(namespace)); err != nil {
		return nil, err
	}

	var names []string
	for _, deployment := range deployments.Items {
		if selector.Matches(labels.Set(deployment.Spec.Template.Labels)) {
			names = append(names, deployment.Name)
		}
	}
	return names, nil
}

// ingressServices lists the Services the rules and the default backend of an Ingress send to.
func ingressServices(ingress *networkingv1.Ingress) []string {
	var names []string
	add := func(backend *networkingv1.IngressBackend) {
		if backend != nil && backend.Service != nil && backend.Service.Name != "" && !contains(names, backend.Service.Name) {
			names = append(names, backend.Service.Name)
		}
	}

	add(ingress.Spec.DefaultBackend)
	for _, rule := range ingress.Spec.Rules {
		if rule.HTTP == nil {
			continue
		}
		for i := range rule.HTTP.Paths {
			add(&rule.HTTP.Paths[i].Backend)
		}
	}
	return names
}

// monitorsForPod lists the Upbot IDs of the monitors watching a pod.
func (r targetResolver) monitorsForPod(ctx context.Context, pod *corev1.Pod) ([]string, error) {
	targets, err := r.targets(ctx, pod.Namespace)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, target := range targets {
		if target.matchesPod(pod) {
			ids = append(ids, target.ExternalID)
		}
	}
	return ids, nil
}

// monitorsForService lists the Upbot IDs of the monitors whose traffic goes through a Service.
func (r targetResolver) monitorsForService(ctx context.Context, namespace, name string) ([]string, error) {
	targets, err := r.targets(ctx, namespace)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, target := range targets {
		if contains(target.Services, name) {
			ids = append(ids, target.ExternalID)
		}
	}
	return ids, nil
}

// monitorsForDeployment lists the Upbot IDs of the monitors a Deployment rolls out pods for.
func (r targetResolver) monitorsForDeployment(ctx context.Context, namespace, name string) ([]string, error) {
	targets, err := r.targets(ctx, namespace)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, target := range targets {
		if contains(target.Deployments, name) {
			ids = append(ids, target.ExternalID)
		}
	}
	return ids, nil
}

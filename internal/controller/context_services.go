package controller

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// ServiceContextReconciler reports a Service in front of a monitor losing its last ready endpoint,
// and getting them back.
type ServiceContextReconciler struct {
	client.Client
	Sink *EventSink

	mu sync.Mutex
	// Ready endpoints of each Service ("namespace/name") at the last reconcile
	ready map[string]int
}

// +kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=get;list;watch

func (r *ServiceContextReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var service corev1.Service
	if err := r.Get(ctx, req.NamespacedName, &service); err != nil {
		if apierrors.IsNotFound(err) {
			r.mu.Lock()
			delete(r.ready, req.String())
			r.mu.Unlock()
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	// Without a selector the endpoints are managed by hand: nothing to tell from them
	if len(service.Spec.Selector) == 0 {
		return ctrl.Result{}, nil
	}

	var slices discoveryv1.EndpointSliceList
	if err := r.List(ctx, &slices, client.InNamespace(service.Namespace),
		client.MatchingLabels{discoveryv1.LabelServiceName: service.Name}); err != nil {
		return ctrl.Result{}, err
	}
	ready := readyEndpoints(slices.Items)

	r.mu.Lock()
	if r.ready == nil {
		r.ready = map[string]int{}
	}
	previous, seen := r.ready[req.String()]
	r.ready[req.String()] = ready
	r.mu.Unlock()

	// The first look only sets the baseline: a Service scaled to zero is not an outage
	if !seen || (previous > 0) == (ready > 0) {
		return ctrl.Result{}, nil
	}

	monitors, err := targetResolver{r.Client}.monitorsForService(ctx, service.Namespace, service.Name)
	if err != nil || len(monitors) == 0 {
		return ctrl.Result{}, err
	}

	now := time.Now()
	minute := strconv.FormatInt(now.Unix()/60, 10)
	details := map[string]any{"service": service.Name, "ready_endpoints": ready}
	if ready == 0 {
		r.Sink.Event(monitors, now, "service_no_endpoints", "critical",
			fmt.Sprintf("Service %s has no ready endpoint", service.Name),
			"service/"+string(service.UID)+"/down/"+minute, details)
	} else {
		r.Sink.Event(monitors, now, "service_endpoints_ready", "info",
			fmt.Sprintf("Service %s has ready endpoints again (%d)", service.Name, ready),
			"service/"+string(service.UID)+"/up/"+minute, details)
	}
	return ctrl.Result{}, nil
}

// readyEndpoints counts the ready addresses of a Service's slices. An endpoint without the ready
// condition counts as ready, as the EndpointSlice API says.
func readyEndpoints(slices []discoveryv1.EndpointSlice) int {
	count := 0
	for _, slice := range slices {
		for _, endpoint := range slice.Endpoints {
			if endpoint.Conditions.Ready == nil || *endpoint.Conditions.Ready {
				count += len(endpoint.Addresses)
			}
		}
	}
	return count
}

func (r *ServiceContextReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&corev1.Service{}).
		Watches(&discoveryv1.EndpointSlice{}, handler.EnqueueRequestsFromMapFunc(
			func(_ context.Context, object client.Object) []reconcile.Request {
				name := object.GetLabels()[discoveryv1.LabelServiceName]
				if name == "" {
					return nil
				}
				return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: object.GetNamespace(), Name: name}}}
			})).
		Named("context-services").
		Complete(r)
}

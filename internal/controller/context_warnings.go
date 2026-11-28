package controller

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// warningReasons are the Warning events of a pod that explain an outage. The others (BackOff,
// Killing...) repeat what the pod's status already tells.
var warningReasons = map[string]string{
	"Unhealthy":              "pod_probe_failed",
	"FailedScheduling":       "pod_failed_scheduling",
	"FailedMount":            "pod_failed_mount",
	"FailedAttachVolume":     "pod_failed_mount",
	"FailedCreatePodSandBox": "pod_failed_sandbox",
}

// WarningContextReconciler reports the Warning events of the pods of monitored workloads: failing
// probes, pods that can't be scheduled or mount their volumes.
type WarningContextReconciler struct {
	client.Client
	Sink *EventSink
}

// +kubebuilder:rbac:groups="",resources=events,verbs=get;list;watch

func (r *WarningContextReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var event corev1.Event
	if err := r.Get(ctx, req.NamespacedName, &event); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	eventType, wanted := warningReasons[event.Reason]
	if !wanted || event.Type != corev1.EventTypeWarning || event.InvolvedObject.Kind != "Pod" {
		return ctrl.Result{}, nil
	}

	var pod corev1.Pod
	if err := r.Get(ctx, client.ObjectKey{Namespace: event.Namespace, Name: event.InvolvedObject.Name}, &pod); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	monitors, err := targetResolver{r.Client}.monitorsForPod(ctx, &pod)
	if err != nil || len(monitors) == 0 {
		return ctrl.Result{}, err
	}

	r.Sink.Event(monitors, eventTime(&event), eventType, "warning",
		fmt.Sprintf("Pod %s: %s", pod.Name, event.Message),
		"k8s-event/"+string(event.UID),
		map[string]any{"pod": pod.Name, "reason": event.Reason, "count": event.Count})
	return ctrl.Result{}, nil
}

// eventTime is the latest time an event carries.
func eventTime(event *corev1.Event) time.Time {
	switch {
	case !event.EventTime.IsZero():
		return event.EventTime.Time
	case !event.LastTimestamp.IsZero():
		return event.LastTimestamp.Time
	case !event.FirstTimestamp.IsZero():
		return event.FirstTimestamp.Time
	default:
		return event.CreationTimestamp.Time
	}
}

func (r *WarningContextReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&corev1.Event{}, builder.WithPredicates(predicate.NewPredicateFuncs(func(object client.Object) bool {
			event, ok := object.(*corev1.Event)
			if !ok {
				return false
			}
			_, wanted := warningReasons[event.Reason]
			return wanted && event.Type == corev1.EventTypeWarning && event.InvolvedObject.Kind == "Pod"
		}))).
		Named("context-warnings").
		Complete(r)
}

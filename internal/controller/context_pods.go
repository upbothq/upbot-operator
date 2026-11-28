package controller

import (
	"context"
	"fmt"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// PodContextReconciler reports the pods of monitored workloads that get killed, crash, can't pull
// their image or are evicted.
type PodContextReconciler struct {
	client.Client
	Sink *EventSink
}

// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=deployments;statefulsets;daemonsets,verbs=get;list;watch

func (r *PodContextReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var pod corev1.Pod
	if err := r.Get(ctx, req.NamespacedName, &pod); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	events := podEvents(&pod)
	if len(events) == 0 {
		return ctrl.Result{}, nil
	}

	monitors, err := targetResolver{r.Client}.monitorsForPod(ctx, &pod)
	if err != nil || len(monitors) == 0 {
		return ctrl.Result{}, err
	}

	for _, event := range events {
		r.Sink.Event(monitors, event.at, event.kind, event.severity, event.title, event.dedupeKey, event.details)
	}
	return ctrl.Result{}, nil
}

type podEvent struct {
	at        time.Time
	kind      string
	severity  string
	title     string
	dedupeKey string
	details   map[string]any
}

// podEvents lists what went wrong with a pod, each event keyed so it is sent once: a container's
// last termination by its restart count, a crash loop and a failing pull by their restart count and
// image, an eviction once.
func podEvents(pod *corev1.Pod) []podEvent {
	var events []podEvent
	key := func(parts ...string) string {
		out := "pod/" + string(pod.UID)
		for _, part := range parts {
			out += "/" + part
		}
		return out
	}

	if pod.Status.Reason == "Evicted" {
		events = append(events, podEvent{
			at:        podTime(pod),
			kind:      "pod_evicted",
			severity:  "warning",
			title:     fmt.Sprintf("Pod %s evicted: %s", pod.Name, pod.Status.Message),
			dedupeKey: key("evicted"),
			details:   map[string]any{"pod": pod.Name, "node": pod.Spec.NodeName},
		})
	}

	for _, status := range pod.Status.ContainerStatuses {
		restarts := strconv.Itoa(int(status.RestartCount))
		details := map[string]any{"pod": pod.Name, "container": status.Name, "restarts": status.RestartCount, "node": pod.Spec.NodeName}

		if last := status.LastTerminationState.Terminated; last != nil && status.RestartCount > 0 {
			switch {
			case last.Reason == "OOMKilled":
				events = append(events, podEvent{
					at:        last.FinishedAt.Time,
					kind:      "pod_oom_killed",
					severity:  "warning",
					title:     fmt.Sprintf("Pod %s restarted: container %s OOMKilled", pod.Name, status.Name),
					dedupeKey: key(status.Name, restarts, "OOMKilled"),
					details:   details,
				})
			case last.ExitCode != 0:
				withExit := copyDetails(details)
				withExit["exit_code"] = last.ExitCode
				withExit["reason"] = last.Reason
				events = append(events, podEvent{
					at:        last.FinishedAt.Time,
					kind:      "pod_container_failed",
					severity:  "warning",
					title:     fmt.Sprintf("Pod %s restarted: container %s exited with code %d (%s)", pod.Name, status.Name, last.ExitCode, last.Reason),
					dedupeKey: key(status.Name, restarts, "exit"),
					details:   withExit,
				})
			}
		}

		if waiting := status.State.Waiting; waiting != nil {
			switch waiting.Reason {
			case "CrashLoopBackOff":
				events = append(events, podEvent{
					kind:      "pod_crash_loop",
					severity:  "warning",
					title:     fmt.Sprintf("Pod %s is crash looping: container %s restarted %d times", pod.Name, status.Name, status.RestartCount),
					dedupeKey: key(status.Name, restarts, "CrashLoopBackOff"),
					details:   details,
				})
			case "ImagePullBackOff", "ErrImagePull", "InvalidImageName":
				withImage := copyDetails(details)
				withImage["image"] = status.Image
				events = append(events, podEvent{
					kind:      "pod_image_pull_failed",
					severity:  "warning",
					title:     fmt.Sprintf("Pod %s can't pull %s", pod.Name, status.Image),
					dedupeKey: key(status.Name, status.Image, "pull"),
					details:   withImage,
				})
			}
		}
	}
	return events
}

func copyDetails(details map[string]any) map[string]any {
	out := make(map[string]any, len(details)+2)
	for key, value := range details {
		out[key] = value
	}
	return out
}

// podTime is when the pod last changed status, its creation when it never did.
func podTime(pod *corev1.Pod) time.Time {
	latest := pod.CreationTimestamp.Time
	for _, condition := range pod.Status.Conditions {
		if condition.LastTransitionTime.After(latest) {
			latest = condition.LastTransitionTime.Time
		}
	}
	return latest
}

func (r *PodContextReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&corev1.Pod{}).
		Named("context-pods").
		Complete(r)
}

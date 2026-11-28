package controller

import (
	"context"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	revisionAnnotation = "deployment.kubernetes.io/revision"
	// Rollouts older than this when the operator first sees them are history, not news
	recentRollout = 30 * time.Minute
)

// RolloutContextReconciler sends each revision of a monitored Deployment to Upbot as a deployment,
// and reports its rollouts starting, finishing and failing.
type RolloutContextReconciler struct {
	client.Client
	Sink *EventSink
}

// +kubebuilder:rbac:groups=apps,resources=replicasets,verbs=get;list;watch

func (r *RolloutContextReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var deployment appsv1.Deployment
	if err := r.Get(ctx, req.NamespacedName, &deployment); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	revision := deployment.Annotations[revisionAnnotation]
	if revision == "" {
		return ctrl.Result{}, nil
	}

	monitors, err := targetResolver{r.Client}.monitorsForDeployment(ctx, deployment.Namespace, deployment.Name)
	if err != nil || len(monitors) == 0 {
		return ctrl.Result{}, err
	}

	startedAt, err := r.revisionStart(ctx, &deployment, revision)
	if err != nil {
		return ctrl.Result{}, err
	}

	image := primaryImage(&deployment)
	r.Sink.Deployment(monitors, fmt.Sprintf("%s r%s", image, revision), startedAt)

	key := "deployment/" + string(deployment.UID) + "/" + revision
	details := map[string]any{"deployment": deployment.Name, "revision": revision, "image": image}

	if time.Since(startedAt) < recentRollout {
		r.Sink.Event(monitors, startedAt, "rollout_started", "info",
			fmt.Sprintf("Rollout of %s to %s started", deployment.Name, image), key+"/started", details)
	}

	progressing := deploymentCondition(&deployment, appsv1.DeploymentProgressing)
	switch {
	case progressing != nil && progressing.Reason == "ProgressDeadlineExceeded" && recent(progressing.LastUpdateTime):
		r.Sink.Event(monitors, progressing.LastUpdateTime.Time, "rollout_failed", "warning",
			fmt.Sprintf("Rollout of %s to %s is stuck: %s", deployment.Name, image, progressing.Message), key+"/failed", details)
	case progressing != nil && progressing.Reason == "NewReplicaSetAvailable" && rolledOut(&deployment) && recent(progressing.LastUpdateTime):
		r.Sink.Event(monitors, progressing.LastUpdateTime.Time, "rollout_complete", "info",
			fmt.Sprintf("Rollout of %s to %s complete", deployment.Name, image), key+"/complete", details)
	}
	return ctrl.Result{}, nil
}

// revisionStart is when the ReplicaSet of a revision was created, now when it can't be found.
func (r *RolloutContextReconciler) revisionStart(ctx context.Context, deployment *appsv1.Deployment, revision string) (time.Time, error) {
	// Only their metadata: the cache would otherwise hold the pod template of every old ReplicaSet
	var replicaSets metav1.PartialObjectMetadataList
	replicaSets.SetGroupVersionKind(appsv1.SchemeGroupVersion.WithKind("ReplicaSetList"))
	if err := r.List(ctx, &replicaSets, client.InNamespace(deployment.Namespace)); err != nil {
		return time.Time{}, err
	}
	for _, replicaSet := range replicaSets.Items {
		if replicaSet.Annotations[revisionAnnotation] != revision {
			continue
		}
		for _, owner := range replicaSet.OwnerReferences {
			if owner.UID == deployment.UID {
				return replicaSet.CreationTimestamp.Time, nil
			}
		}
	}
	return time.Now(), nil
}

// primaryImage is the image of the container named like the Deployment, else of its first container.
func primaryImage(deployment *appsv1.Deployment) string {
	containers := deployment.Spec.Template.Spec.Containers
	for _, container := range containers {
		if container.Name == deployment.Name {
			return container.Image
		}
	}
	if len(containers) > 0 {
		return containers[0].Image
	}
	return "unknown"
}

func deploymentCondition(deployment *appsv1.Deployment, conditionType appsv1.DeploymentConditionType) *appsv1.DeploymentCondition {
	for i := range deployment.Status.Conditions {
		if deployment.Status.Conditions[i].Type == conditionType {
			return &deployment.Status.Conditions[i]
		}
	}
	return nil
}

// rolledOut says every replica runs the latest revision and is available.
func rolledOut(deployment *appsv1.Deployment) bool {
	replicas := int32(1)
	if deployment.Spec.Replicas != nil {
		replicas = *deployment.Spec.Replicas
	}
	status := deployment.Status
	return status.ObservedGeneration >= deployment.Generation &&
		status.UpdatedReplicas == replicas &&
		status.AvailableReplicas >= replicas &&
		status.Replicas == replicas
}

func recent(at metav1.Time) bool {
	return time.Since(at.Time) < recentRollout
}

func (r *RolloutContextReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&appsv1.Deployment{}).
		Named("context-rollouts").
		Complete(r)
}

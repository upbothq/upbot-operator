package controller

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// podNodeField indexes the pods by node, to find the ones a node problem hits.
const podNodeField = "spec.nodeName"

// NodeContextReconciler reports the nodes running pods of monitored workloads going NotReady or
// under memory, disk or PID pressure, and coming back.
type NodeContextReconciler struct {
	client.Client
	Sink *EventSink

	mu sync.Mutex
	// Problems of each node at the last reconcile, "" when it had none
	problems map[string]string
}

// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch

func (r *NodeContextReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var node corev1.Node
	if err := r.Get(ctx, req.NamespacedName, &node); err != nil {
		if apierrors.IsNotFound(err) {
			r.mu.Lock()
			delete(r.problems, req.Name)
			r.mu.Unlock()
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	current := nodeProblems(&node)

	r.mu.Lock()
	if r.problems == nil {
		r.problems = map[string]string{}
	}
	previous, seen := r.problems[node.Name]
	r.problems[node.Name] = current
	r.mu.Unlock()

	// The first look only sets the baseline, and nothing changed since the last one
	if !seen || previous == current {
		return ctrl.Result{}, nil
	}

	monitors, err := r.monitorsOnNode(ctx, node.Name)
	if err != nil || len(monitors) == 0 {
		return ctrl.Result{}, err
	}

	now := time.Now()
	key := "node/" + string(node.UID) + "/" + strconv.FormatInt(now.Unix()/60, 10) + "/"
	details := map[string]any{"node": node.Name}

	switch {
	case current == "":
		r.Sink.Event(monitors, now, "node_ready", "info", fmt.Sprintf("Node %s is healthy again", node.Name), key+"ready", details)
	case strings.Contains(current, "NotReady"):
		r.Sink.Event(monitors, now, "node_not_ready", "critical", fmt.Sprintf("Node %s is NotReady", node.Name), key+current, details)
	default:
		details["conditions"] = current
		r.Sink.Event(monitors, now, "node_pressure", "warning", fmt.Sprintf("Node %s is under %s", node.Name, current), key+current, details)
	}
	return ctrl.Result{}, nil
}

// nodeProblems lists what is wrong with a node, sorted so it compares between reconciles:
// "NotReady", "MemoryPressure, DiskPressure"... or "".
func nodeProblems(node *corev1.Node) string {
	var problems []string
	for _, condition := range node.Status.Conditions {
		switch condition.Type {
		case corev1.NodeReady:
			if condition.Status != corev1.ConditionTrue {
				problems = append(problems, "NotReady")
			}
		case corev1.NodeMemoryPressure, corev1.NodeDiskPressure, corev1.NodePIDPressure:
			if condition.Status == corev1.ConditionTrue {
				problems = append(problems, string(condition.Type))
			}
		}
	}
	sort.Strings(problems)
	return strings.Join(problems, ", ")
}

// monitorsOnNode lists the Upbot IDs of the monitors with a pod on the node.
func (r *NodeContextReconciler) monitorsOnNode(ctx context.Context, nodeName string) ([]string, error) {
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.MatchingFields{podNodeField: nodeName}); err != nil {
		return nil, err
	}

	resolver := targetResolver{r.Client}
	targets := map[string][]monitorTarget{}
	var ids []string
	for i := range pods.Items {
		pod := &pods.Items[i]
		namespaceTargets, found := targets[pod.Namespace]
		if !found {
			var err error
			if namespaceTargets, err = resolver.targets(ctx, pod.Namespace); err != nil {
				return nil, err
			}
			targets[pod.Namespace] = namespaceTargets
		}
		for _, target := range namespaceTargets {
			if target.matchesPod(pod) && !contains(ids, target.ExternalID) {
				ids = append(ids, target.ExternalID)
			}
		}
	}
	return ids, nil
}

func (r *NodeContextReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &corev1.Pod{}, podNodeField,
		func(object client.Object) []string {
			pod, ok := object.(*corev1.Pod)
			if !ok || pod.Spec.NodeName == "" {
				return nil
			}
			return []string{pod.Spec.NodeName}
		}); err != nil {
		return err
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&corev1.Node{}).
		Named("context-nodes").
		Complete(r)
}

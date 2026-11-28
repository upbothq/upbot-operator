package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	monitoringv1alpha1 "github.com/upbothq/upbot-operator/api/v1alpha1"
)

var _ = Describe("Incident context", func() {
	var (
		ctx       context.Context
		api       *fakeUpbot
		sink      *EventSink
		namespace string
	)

	apiLabels := map[string]string{"app": "api"}

	createMonitor := func(name, externalID string, mutate func(*monitoringv1alpha1.Monitor)) {
		GinkgoHelper()
		monitor := &monitoringv1alpha1.Monitor{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec:       monitoringv1alpha1.MonitorSpec{Type: "http", Target: "https://api.example.com", Interval: "60"},
		}
		if mutate != nil {
			mutate(monitor)
		}
		Expect(k8sClient.Create(ctx, monitor)).To(Succeed())
		monitor.Status.ExternalID = externalID
		Expect(k8sClient.Status().Update(ctx, monitor)).To(Succeed())
	}

	createDeployment := func(name string) *appsv1.Deployment {
		GinkgoHelper()
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Annotations: map[string]string{revisionAnnotation: "3"}},
			Spec: appsv1.DeploymentSpec{
				Replicas: ptr.To(int32(1)),
				Selector: &metav1.LabelSelector{MatchLabels: apiLabels},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: apiLabels},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: name, Image: "ghcr.io/shop/api:v1.4.2"}}},
				},
			},
		}
		Expect(k8sClient.Create(ctx, deployment)).To(Succeed())
		return deployment
	}

	createPod := func(name string, podLabels map[string]string) *corev1.Pod {
		GinkgoHelper()
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: podLabels},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "api", Image: "ghcr.io/shop/api:v1.4.2"}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		return pod
	}

	oomKill := func(pod *corev1.Pod, restarts int32) {
		GinkgoHelper()
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name:         "api",
			Image:        "ghcr.io/shop/api:v1.4.2",
			RestartCount: restarts,
			LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				Reason:     "OOMKilled",
				ExitCode:   137,
				FinishedAt: metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second)),
			}},
		}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	}

	reconcileOnce := func(r reconcile.Reconciler, name string) {
		GinkgoHelper()
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: namespace, Name: name}})
		Expect(err).NotTo(HaveOccurred())
	}

	sentEvents := func() []map[string]any {
		GinkgoHelper()
		sink.Flush(ctx)
		var events []map[string]any
		for _, call := range api.takeCalls() {
			if call.Path != "/api/events" {
				continue
			}
			for _, event := range call.Body["events"].([]any) {
				events = append(events, event.(map[string]any))
			}
		}
		return events
	}

	BeforeEach(func() {
		ctx = context.Background()
		api = newFakeUpbot()
		api.respond(http.MethodPost, http.StatusAccepted, `{"accepted":1}`)
		sink = &EventSink{ApiClient: api.client()}

		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "context-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		namespace = ns.Name
	})

	AfterEach(func() {
		var monitors monitoringv1alpha1.MonitorList
		Expect(k8sClient.List(ctx, &monitors, client.InNamespace(namespace))).To(Succeed())
		for i := range monitors.Items {
			Expect(k8sClient.Delete(ctx, &monitors.Items[i])).To(Succeed())
		}
		api.server.Close()
	})

	It("sends an OOMKilled container of a workload's pod once, for the monitor of the workload", func() {
		createDeployment("api")
		createMonitor("api", "ext-api", func(m *monitoringv1alpha1.Monitor) {
			m.Spec.WorkloadRef = &monitoringv1alpha1.WorkloadRef{Kind: "Deployment", Name: "api"}
		})
		createMonitor("other", "ext-other", nil)
		pod := createPod("api-7f9c", apiLabels)
		oomKill(pod, 3)

		reconciler := &PodContextReconciler{Client: k8sClient, Sink: sink}
		reconcileOnce(reconciler, pod.Name)
		reconcileOnce(reconciler, pod.Name)

		events := sentEvents()
		Expect(events).To(HaveLen(1))
		Expect(events[0]).To(HaveKeyWithValue("monitor_id", "ext-api"))
		Expect(events[0]).To(HaveKeyWithValue("type", "pod_oom_killed"))
		Expect(events[0]).To(HaveKeyWithValue("severity", "warning"))
		Expect(events[0]).To(HaveKeyWithValue("source", "kubernetes"))
		Expect(events[0]["title"]).To(Equal("Pod api-7f9c restarted: container api OOMKilled"))
		Expect(events[0]["dedupe_key"]).To(Equal("pod/" + string(pod.UID) + "/api/3/OOMKilled"))

		// The next restart is a new event
		oomKill(pod, 4)
		reconcileOnce(reconciler, pod.Name)
		Expect(sentEvents()).To(HaveLen(1))
	})

	It("ignores the pods no monitor watches", func() {
		createMonitor("api", "ext-api", func(m *monitoringv1alpha1.Monitor) {
			m.Spec.WorkloadRef = &monitoringv1alpha1.WorkloadRef{Kind: "Deployment", Name: "missing"}
		})
		pod := createPod("api-7f9c", apiLabels)
		oomKill(pod, 1)

		reconcileOnce(&PodContextReconciler{Client: k8sClient, Sink: sink}, pod.Name)
		Expect(sentEvents()).To(BeEmpty())
	})

	It("follows a monitor of the Ingress watcher to the pods and Deployments behind its Services", func() {
		createDeployment("api")
		Expect(k8sClient.Create(ctx, &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: namespace},
			Spec:       corev1.ServiceSpec{Selector: apiLabels, Ports: []corev1.ServicePort{{Port: 80}}},
		})).To(Succeed())
		pathType := networkingv1.PathTypePrefix
		Expect(k8sClient.Create(ctx, &networkingv1.Ingress{
			ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: namespace},
			Spec: networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{{
				Host: "api.example.com",
				IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{Paths: []networkingv1.HTTPIngressPath{{
					Path: "/", PathType: &pathType,
					Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{Name: "api", Port: networkingv1.ServiceBackendPort{Number: 80}}},
				}}}},
			}}},
		})).To(Succeed())
		createMonitor("shop-api", "ext-shop", func(m *monitoringv1alpha1.Monitor) {
			m.Labels = map[string]string{sourceLabel: sourceIngressWatcher}
			m.Annotations = map[string]string{sourceIngressAnnotation: namespace + "/shop"}
		})

		resolver := targetResolver{k8sClient}
		pod := createPod("api-7f9c", apiLabels)
		Expect(resolver.monitorsForPod(ctx, pod)).To(Equal([]string{"ext-shop"}))
		Expect(resolver.monitorsForService(ctx, namespace, "api")).To(Equal([]string{"ext-shop"}))
		Expect(resolver.monitorsForDeployment(ctx, namespace, "api")).To(Equal([]string{"ext-shop"}))

		other := createPod("worker-1", map[string]string{"app": "worker"})
		Expect(resolver.monitorsForPod(ctx, other)).To(BeEmpty())
	})

	It("reports a Service losing its last ready endpoint, and getting them back", func() {
		createDeployment("api")
		Expect(k8sClient.Create(ctx, &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: namespace},
			Spec:       corev1.ServiceSpec{Selector: apiLabels, Ports: []corev1.ServicePort{{Port: 80}}},
		})).To(Succeed())
		createMonitor("api", "ext-api", func(m *monitoringv1alpha1.Monitor) {
			m.Spec.WorkloadRef = &monitoringv1alpha1.WorkloadRef{Kind: "Deployment", Name: "api"}
		})
		// One monitor finds the Service through its workload, the other through its Ingress
		createMonitor("shop", "ext-shop", func(m *monitoringv1alpha1.Monitor) {
			m.Labels = map[string]string{sourceLabel: sourceIngressWatcher}
			m.Annotations = map[string]string{sourceIngressAnnotation: namespace + "/shop"}
		})
		pathType := networkingv1.PathTypePrefix
		Expect(k8sClient.Create(ctx, &networkingv1.Ingress{
			ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: namespace},
			Spec: networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{{
				Host: "shop.example.com",
				IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{Paths: []networkingv1.HTTPIngressPath{{
					Path: "/", PathType: &pathType,
					Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{Name: "api", Port: networkingv1.ServiceBackendPort{Number: 80}}},
				}}}},
			}}},
		})).To(Succeed())

		slice := &discoveryv1.EndpointSlice{
			ObjectMeta:  metav1.ObjectMeta{Name: "api-abc", Namespace: namespace, Labels: map[string]string{discoveryv1.LabelServiceName: "api"}},
			AddressType: discoveryv1.AddressTypeIPv4,
			Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{"10.0.0.1"}, Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)}}},
		}
		Expect(k8sClient.Create(ctx, slice)).To(Succeed())

		reconciler := &ServiceContextReconciler{Client: k8sClient, Sink: sink}
		reconcileOnce(reconciler, "api")
		Expect(sentEvents()).To(BeEmpty())

		slice.Endpoints[0].Conditions.Ready = ptr.To(false)
		Expect(k8sClient.Update(ctx, slice)).To(Succeed())
		reconcileOnce(reconciler, "api")

		events := sentEvents()
		Expect(events).To(HaveLen(2))
		Expect([]any{events[0]["monitor_id"], events[1]["monitor_id"]}).To(ConsistOf("ext-api", "ext-shop"))
		Expect(events[0]).To(HaveKeyWithValue("type", "service_no_endpoints"))
		Expect(events[0]).To(HaveKeyWithValue("severity", "critical"))

		slice.Endpoints[0].Conditions.Ready = ptr.To(true)
		Expect(k8sClient.Update(ctx, slice)).To(Succeed())
		reconcileOnce(reconciler, "api")
		Expect(sentEvents()).To(ContainElement(HaveKeyWithValue("type", "service_endpoints_ready")))
	})

	It("sends each revision of a monitored Deployment as a deployment, with its rollout", func() {
		deployment := createDeployment("api")
		createMonitor("api", "ext-api", func(m *monitoringv1alpha1.Monitor) {
			m.Spec.WorkloadRef = &monitoringv1alpha1.WorkloadRef{Kind: "Deployment", Name: "api"}
		})
		replicaSet := &appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "api-5d8f", Namespace: namespace,
				Annotations:     map[string]string{revisionAnnotation: "3"},
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: "api", UID: deployment.UID}},
			},
			Spec: appsv1.ReplicaSetSpec{
				Selector: &metav1.LabelSelector{MatchLabels: apiLabels},
				Template: deployment.Spec.Template,
			},
		}
		Expect(k8sClient.Create(ctx, replicaSet)).To(Succeed())

		reconciler := &RolloutContextReconciler{Client: k8sClient, Sink: sink}
		reconcileOnce(reconciler, "api")
		reconcileOnce(reconciler, "api")

		sink.Flush(ctx)
		var deployments, events []any
		for _, call := range api.takeCalls() {
			switch call.Path {
			case "/api/deployments":
				deployments = append(deployments, call.Body["deployments"].([]any)...)
			case "/api/events":
				events = append(events, call.Body["events"].([]any)...)
			}
		}

		Expect(deployments).To(HaveLen(1))
		Expect(deployments[0]).To(HaveKeyWithValue("release", "ghcr.io/shop/api:v1.4.2 r3"))
		Expect(deployments[0]).To(HaveKeyWithValue("monitor_id", "ext-api"))
		Expect(events).To(HaveLen(1))
		Expect(events[0]).To(HaveKeyWithValue("type", "rollout_started"))
	})
})

var _ = Describe("Incident context sink", func() {
	var (
		ctx  context.Context
		api  *fakeUpbot
		sink *EventSink
	)

	BeforeEach(func() {
		ctx = context.Background()
		api = newFakeUpbot()
		sink = &EventSink{ApiClient: api.client()}
	})

	AfterEach(func() {
		api.server.Close()
	})

	It("sends the events in batches of 100", func() {
		api.respond(http.MethodPost, http.StatusAccepted, `{}`)
		for i := range 150 {
			sink.Event([]string{"ext-1"}, time.Now(), "custom", "info", "Something", "key-"+string(rune('a'+i%26))+string(rune('a'+i/26)), nil)
		}

		sink.Flush(ctx)
		calls := api.takeCalls()
		Expect(calls).To(HaveLen(2))
		Expect(calls[0].Body["events"]).To(HaveLen(100))
		Expect(calls[1].Body["events"]).To(HaveLen(50))
	})

	It("keeps what the API could not take for the next flush, and drops what it refuses", func() {
		sink.Event([]string{"ext-1"}, time.Now(), "custom", "info", "Rate limited", "a", nil)
		api.respond(http.MethodPost, http.StatusTooManyRequests, `{}`)
		sink.Flush(ctx)
		Expect(api.takeCalls()).To(HaveLen(1))

		api.respond(http.MethodPost, http.StatusUnprocessableEntity, `{"message":"invalid"}`)
		sink.Flush(ctx)
		Expect(api.takeCalls()).To(HaveLen(1))

		sink.Flush(ctx)
		Expect(api.takeCalls()).To(BeEmpty())
	})

	It("sends a batch again without the items Upbot refused", func() {
		var mu sync.Mutex
		var bodies []map[string]any
		api.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(req.Body).Decode(&body)
			mu.Lock()
			bodies = append(bodies, body)
			first := len(bodies) == 1
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if first {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"message":"invalid","errors":{"events.1.monitor_id":["The selected monitor is invalid."]}}`))
				return
			}
			w.WriteHeader(http.StatusAccepted)
		})
		sink.Event([]string{"ext-1", "ext-deleted", "ext-2"}, time.Now(), "custom", "warning", "Something", "a", nil)

		sink.Flush(ctx)
		Expect(bodies).To(HaveLen(2))
		var monitors []any
		for _, event := range bodies[1]["events"].([]any) {
			monitors = append(monitors, event.(map[string]any)["monitor_id"])
		}
		Expect(monitors).To(Equal([]any{"ext-1", "ext-2"}))
	})

	It("pauses after Upbot refused the API key", func() {
		api.respond(http.MethodPost, http.StatusPaymentRequired, `{"message":"Upgrade"}`)
		sink.Event([]string{"ext-1"}, time.Now(), "custom", "info", "First", "a", nil)
		sink.Flush(ctx)
		Expect(api.takeCalls()).To(HaveLen(1))

		api.respond(http.MethodPost, http.StatusAccepted, `{}`)
		sink.Event([]string{"ext-1"}, time.Now(), "custom", "info", "Second", "b", nil)
		sink.Flush(ctx)
		Expect(api.takeCalls()).To(BeEmpty())
	})

	It("sends a critical event right away", func() {
		api.respond(http.MethodPost, http.StatusAccepted, `{}`)
		sink.FlushInterval = time.Hour
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() { _ = sink.Start(runCtx) }()

		sink.Event([]string{"ext-1"}, time.Now(), "service_no_endpoints", "critical", "Service api has no ready endpoint", "a", nil)
		Eventually(func() int { return len(api.takeCalls()) }).WithTimeout(3 * time.Second).Should(Equal(1))
	})

	It("leaves out events too old for Upbot and cuts long titles", func() {
		api.respond(http.MethodPost, http.StatusAccepted, `{}`)
		sink.Event([]string{"ext-1"}, time.Now().Add(-48*time.Hour), "custom", "info", "Old", "old", nil)
		long := make([]byte, 300)
		for i := range long {
			long[i] = 'a'
		}
		sink.Event([]string{"ext-1"}, time.Now().Add(time.Hour), "custom", "info", string(long), "long", nil)

		sink.Flush(ctx)
		calls := api.takeCalls()
		Expect(calls).To(HaveLen(1))
		events := calls[0].Body["events"].([]any)
		Expect(events).To(HaveLen(1))
		event := events[0].(map[string]any)
		Expect(len([]rune(event["title"].(string)))).To(BeNumerically("<=", maxTitle))
		occurredAt, err := time.Parse(time.RFC3339Nano, event["occurred_at"].(string))
		Expect(err).NotTo(HaveOccurred())
		Expect(occurredAt).To(BeTemporally("<=", time.Now()))
	})
})

var _ = Describe("Pod and node problems", func() {
	It("reads the crash loops, failed pulls and evictions of a pod", func() {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "api-1", UID: "u1"},
			Status: corev1.PodStatus{
				Reason:  "Evicted",
				Message: "The node was low on resource: memory.",
				ContainerStatuses: []corev1.ContainerStatus{
					{Name: "api", RestartCount: 5, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
						LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 1}}},
					{Name: "sidecar", Image: "busybox:nope", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}},
				},
			},
		}

		var kinds []string
		for _, event := range podEvents(pod) {
			kinds = append(kinds, event.kind)
		}
		Expect(kinds).To(Equal([]string{"pod_evicted", "pod_container_failed", "pod_crash_loop", "pod_image_pull_failed"}))
	})

	It("lists the problems of a node in a stable order", func() {
		node := &corev1.Node{Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{
			{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
			{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionTrue},
			{Type: corev1.NodeDiskPressure, Status: corev1.ConditionTrue},
		}}}
		Expect(nodeProblems(node)).To(Equal("DiskPressure, MemoryPressure"))

		node.Status.Conditions[0].Status = corev1.ConditionUnknown
		Expect(nodeProblems(node)).To(Equal("DiskPressure, MemoryPressure, NotReady"))
	})
})

var _ = Describe("Incident context cache", func() {
	It("keeps only what the incident context reads of a pod", func() {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "api-1", Labels: map[string]string{"app": "api"},
				Annotations:   map[string]string{"big": "annotation"},
				ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kubectl"}},
			},
			Spec: corev1.PodSpec{
				NodeName:   "node-1",
				Volumes:    []corev1.Volume{{Name: "data"}},
				Containers: []corev1.Container{{Name: "api", Image: "api:v1", Env: []corev1.EnvVar{{Name: "A", Value: "b"}}}},
			},
			Status: corev1.PodStatus{Reason: "Evicted", ContainerStatuses: []corev1.ContainerStatus{{Name: "api", RestartCount: 2}}},
		}

		trimmed, err := trimPod(pod)
		Expect(err).NotTo(HaveOccurred())
		kept := trimmed.(*corev1.Pod)
		Expect(kept.Labels).To(HaveKeyWithValue("app", "api"))
		Expect(kept.Annotations).To(BeNil())
		Expect(kept.ManagedFields).To(BeNil())
		Expect(kept.Spec).To(Equal(corev1.PodSpec{NodeName: "node-1", Containers: []corev1.Container{{Name: "api", Image: "api:v1"}}}))
		Expect(kept.Status.Reason).To(Equal("Evicted"))
		Expect(kept.Status.ContainerStatuses).To(HaveLen(1))
	})

	It("keeps the selector, pod labels and images of a workload", func() {
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "api", Annotations: map[string]string{revisionAnnotation: "4"}},
			Spec: appsv1.DeploymentSpec{
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "api"}, Annotations: map[string]string{"x": "y"}},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "api", Image: "api:v1", Args: []string{"--big"}}}},
				},
			},
		}

		trimmed, err := trimWorkload(deployment)
		Expect(err).NotTo(HaveOccurred())
		kept := trimmed.(*appsv1.Deployment)
		Expect(kept.Annotations).To(HaveKeyWithValue(revisionAnnotation, "4"))
		Expect(kept.Spec.Selector.MatchLabels).To(HaveKeyWithValue("app", "api"))
		Expect(kept.Spec.Template.Labels).To(HaveKeyWithValue("app", "api"))
		Expect(kept.Spec.Template.Annotations).To(BeNil())
		Expect(kept.Spec.Template.Spec.Containers).To(Equal([]corev1.Container{{Name: "api", Image: "api:v1"}}))
	})

	It("only reconciles a pod when what podEvents reads changes", func() {
		pod := &corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "api", RestartCount: 1}}}}
		before := podProblemsKey(pod)

		pod.Status.PodIP = "10.0.0.2"
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
		Expect(podProblemsKey(pod)).To(Equal(before))

		pod.Status.ContainerStatuses[0].RestartCount = 2
		Expect(podProblemsKey(pod)).NotTo(Equal(before))
	})
})

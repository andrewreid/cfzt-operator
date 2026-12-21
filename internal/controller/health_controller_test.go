package controller

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/health"
	"github.com/andrewreid/cfzt-operator/internal/naming"
	"github.com/andrewreid/cfzt-operator/internal/tunnelconfig"
	"github.com/andrewreid/cfzt-operator/internal/workload"
)

var _ = Describe("Origin health scheduler", func() {
	BeforeEach(func() {
		ensureNamespace(ctx, testCredsNamespace)
		ensureNamespace(ctx, exposureTestNamespace)
	})

	It("waits for the accepted UID and owned credentials and counts missing connector evidence", func() {
		const name = "health-scheduler"
		tunnel := createTunnel(ctx, name, name)
		exposure := schedulerExposure(ctx, name, exposureTestNamespace, tunnel.Name)
		setHealthTestRoute(ctx, tunnel, exposure)
		ds, secret := createHealthTestWorkload(ctx, tunnel)
		createHealthTestPod(ctx, ds, "current", "10.0.0.10", true)
		createHealthTestPod(ctx, ds, "previous-template", "10.0.0.11", false)
		foreignSet := ds.DeepCopy()
		foreignSet.UID = "previous-daemonset-uid"
		createHealthTestPod(ctx, foreignSet, "previous-owner", "10.0.0.12", true)

		var calls atomic.Int32
		now := time.Now().UTC().Truncate(time.Second)
		r := &HealthReconciler{Client: k8sClient, clock: func() time.Time { return now }}
		r.Query = func(_ context.Context, ip string, _ map[string][]byte, request health.Request) (health.Result, error) {
			calls.Add(1)
			if ip != "10.0.0.10" || request.Hostname != exposure.Spec.Hostname || request.Check.HTTPGet.Path != "/ready" {
				return health.Result{}, errors.New("unexpected connector or probe request")
			}
			return healthySchedulerResult(), nil
		}
		key := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(exposure)}

		current := fetchTunnel(ctx, tunnel.Name)
		current.Status.Routes[0].ExposureUid = "previous-exposure-uid"
		Expect(k8sClient.Status().Update(ctx, current)).To(Succeed())
		result, err := r.Reconcile(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(healthPrerequisiteDelay))
		Expect(calls.Load()).To(BeZero())
		Expect(fetchExposure(ctx, name).Status.HealthCheck.LastProbeTime).To(BeNil())

		setHealthTestRoute(ctx, current, exposure)
		secret.OwnerReferences[0].UID = "previous-tunnel-uid"
		Expect(k8sClient.Update(ctx, secret)).To(Succeed())
		_, err = r.Reconcile(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(calls.Load()).To(BeZero())
		Expect(fetchExposure(ctx, name).Status.HealthCheck.LastProbeTime).To(BeNil())

		secret.OwnerReferences[0].UID = tunnel.UID
		Expect(k8sClient.Update(ctx, secret)).To(Succeed())
		result, err = r.Reconcile(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(time.Hour))
		Expect(calls.Load()).To(Equal(int32(1)))
		observed := fetchExposure(ctx, name)
		Expect(observed.Status.HealthCheck.ReadyConnectors).To(Equal(int32(2)))
		Expect(observed.Status.HealthCheck.RespondingConnectors).To(Equal(int32(1)))
		Expect(observed.Status.HealthCheck.ConsecutiveSuccesses).To(BeZero())
		Expect(meta.IsStatusConditionPresentAndEqual(observed.Status.Conditions, ConditionOriginHealthy, metav1.ConditionUnknown)).To(BeTrue())
		Expect(meta.IsStatusConditionTrue(observed.Status.Conditions, ConditionTunnelReady)).To(BeTrue())

		// Restarting the scheduler must keep the original interval and counters.
		now = now.Add(time.Minute)
		restarted := &HealthReconciler{Client: k8sClient, Query: r.Query, clock: r.clock}
		result, err = restarted.Reconcile(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(59 * time.Minute))
		Expect(calls.Load()).To(Equal(int32(1)))
		Expect(fetchExposure(ctx, name).Status).To(Equal(observed.Status))
	})

	It("discards results if the accepted ingress becomes pending during collection", func() {
		const name = "health-pending-race"
		tunnel := createTunnel(ctx, name, name)
		exposure := schedulerExposure(ctx, name, exposureTestNamespace, tunnel.Name)
		setHealthTestRoute(ctx, tunnel, exposure)
		ds, _ := createHealthTestWorkload(ctx, tunnel)
		createHealthTestPod(ctx, ds, "current", "10.0.0.20", true)

		var calls atomic.Int32
		r := &HealthReconciler{Client: k8sClient, Query: func(queryCtx context.Context, _ string, _ map[string][]byte, _ health.Request) (health.Result, error) {
			if calls.Add(1) == 1 {
				tunnel.Status.PendingIngressDocHash = "pending"
				if err := k8sClient.Status().Update(queryCtx, tunnel); err != nil {
					return health.Result{}, err
				}
			}
			return healthySchedulerResult(), nil
		}}
		key := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(exposure)}
		result, err := r.Reconcile(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(healthPrerequisiteDelay))
		Expect(calls.Load()).To(Equal(int32(1)))
		observed := fetchExposure(ctx, name)
		Expect(observed.Status.HealthCheck.LastProbeTime).To(BeNil())
		Expect(observed.Status.HealthCheck.RouteHash).To(BeEmpty())
		Expect(observed.Status.HealthCheck.RespondingConnectors).To(BeZero())
		Expect(meta.IsStatusConditionPresentAndEqual(observed.Status.Conditions, ConditionOriginHealthy, metav1.ConditionUnknown)).To(BeTrue())

		setHealthTestRoute(ctx, tunnel, exposure)
		_, err = r.Reconcile(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(calls.Load()).To(Equal(int32(2)))
		observed = fetchExposure(ctx, name)
		Expect(observed.Status.HealthCheck.LastProbeTime).NotTo(BeNil())
		Expect(meta.IsStatusConditionTrue(observed.Status.Conditions, ConditionOriginHealthy)).To(BeTrue())

		observed.Spec.HealthCheck = nil
		Expect(k8sClient.Update(ctx, observed)).To(Succeed())
		_, err = r.Reconcile(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		observed = fetchExposure(ctx, name)
		Expect(observed.Status.HealthCheck).To(BeNil())
		Expect(meta.FindStatusCondition(observed.Status.Conditions, ConditionOriginHealthy)).To(BeNil())
	})

	It("discards first-round results if publication rejects the route during collection", func() {
		const name = "health-publication-race"
		tunnel := createTunnel(ctx, name, name)
		exposure := schedulerExposure(ctx, name, exposureTestNamespace, tunnel.Name)
		setHealthTestRoute(ctx, tunnel, exposure)
		ds, _ := createHealthTestWorkload(ctx, tunnel)
		createHealthTestPod(ctx, ds, "current", "10.0.0.25", true)
		key := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(exposure)}

		r := &HealthReconciler{Client: k8sClient, Query: func(queryCtx context.Context, _ string, _ map[string][]byte, _ health.Request) (health.Result, error) {
			setExposureCondition(exposure, ConditionPublicationReady, metav1.ConditionFalse, ReasonOriginInvalid, "Origin source became invalid")
			if err := k8sClient.Status().Update(queryCtx, exposure); err != nil {
				return health.Result{}, err
			}
			return healthySchedulerResult(), nil
		}}
		result, err := r.Reconcile(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(healthPrerequisiteDelay))
		observed := fetchExposure(ctx, name)
		Expect(observed.Status.HealthCheck.LastProbeTime).To(BeNil())
		Expect(observed.Status.HealthCheck.RespondingConnectors).To(BeZero())
		Expect(meta.IsStatusConditionPresentAndEqual(observed.Status.Conditions, ConditionOriginHealthy, metav1.ConditionUnknown)).To(BeTrue())
	})

	It("does not wake the publication controller when probe status changes", func() {
		const name = "health-publication-watch"
		ensureNamespace(ctx, name)
		fakeCF := cloudflare.NewFake()
		fakeCF.AddZone("zone-health-publication", testZoneName)
		tunnelReconciler := &CloudflareTunnelReconciler{
			Client: indexedClient, Scheme: k8sClient.Scheme(), Recorder: newTestRecorder(),
			NewCloudflareClient: newFakeCloudflareClient(indexedClient, fakeCF),
		}
		tunnel := readyTunnel(ctx, tunnelReconciler, name, name)
		exposure := schedulerExposure(ctx, name, name, tunnel.Name)
		setHealthTestRoute(ctx, tunnel, exposure)
		probe := &workload.OriginProbe{Image: "probe:test", SecretName: probeSecretName(tunnel.Name), Checksum: "current-credentials"}
		ds := &appsv1.DaemonSet{}
		dsKey := client.ObjectKey{Namespace: testCredsNamespace, Name: naming.DaemonSetName(tunnel.Name)}
		Expect(k8sClient.Get(ctx, dsKey, ds)).To(Succeed())
		workload.ApplyOriginProbe(ds, probe)
		Expect(k8sClient.Update(ctx, ds)).To(Succeed())
		createHealthTestSecret(ctx, tunnel)
		createHealthTestPod(ctx, ds, "current", "10.0.0.30", true)

		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme:  k8sClient.Scheme(),
			Metrics: metricsserver.Options{BindAddress: "0"},
			Cache:   cache.Options{DefaultNamespaces: map[string]cache.Config{name: {}}},
		})
		Expect(err).NotTo(HaveOccurred())
		var calls atomic.Int32
		publication := &CloudflareExposureReconciler{
			Client: mgr.GetClient(), Scheme: mgr.GetScheme(), Recorder: newTestRecorder(),
			NewCloudflareClient: func(context.Context, CredentialsRef) (cloudflare.Client, error) {
				calls.Add(1)
				return fakeCF, nil
			},
		}
		Expect(publication.SetupWithManager(mgr)).To(Succeed())
		mgrCtx, cancel := context.WithCancel(ctx)
		stopped := make(chan error, 1)
		go func() { stopped <- mgr.Start(mgrCtx) }()
		DeferCleanup(func() {
			cancel()
			Eventually(stopped, 5*time.Second).Should(Receive(Succeed()))
		})

		key := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(exposure)}
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, key.NamespacedName, exposure)).To(Succeed())
			g.Expect(meta.IsStatusConditionTrue(exposure.Status.Conditions, ConditionPublicationReady)).To(BeTrue())
		}, 5*time.Second, 10*time.Millisecond).Should(Succeed())
		baseline := calls.Load()
		writes := fakeCF.DNSWriteCalls()
		r := &HealthReconciler{Client: k8sClient, Query: func(context.Context, string, map[string][]byte, health.Request) (health.Result, error) {
			return healthySchedulerResult(), nil
		}}
		_, err = r.Reconcile(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key.NamespacedName, exposure)).To(Succeed())
		Expect(meta.IsStatusConditionTrue(exposure.Status.Conditions, ConditionReady)).To(BeTrue())
		Consistently(calls.Load, 200*time.Millisecond, 10*time.Millisecond).Should(Equal(baseline))
		Expect(fakeCF.DNSWriteCalls()).To(Equal(writes))
	})

	It("collects more than one batch without exceeding the per-round worker limit", func() {
		count := healthConnectorWorkers + 1
		targets := make([]connectorTarget, count)
		for i := range targets {
			targets[i] = connectorTarget{uid: types.UID(rune('a' + i))}
		}
		var active atomic.Int32
		var overLimit atomic.Bool
		var firstBatchReady atomic.Bool
		firstBatchStarted := make(chan struct{})
		r := &HealthReconciler{Query: func(queryCtx context.Context, _ string, _ map[string][]byte, _ health.Request) (health.Result, error) {
			defer active.Add(-1)
			switch n := active.Add(1); {
			case n > healthConnectorWorkers:
				overLimit.Store(true)
			case n == healthConnectorWorkers && firstBatchReady.CompareAndSwap(false, true):
				close(firstBatchStarted)
			}
			select {
			case <-firstBatchStarted:
				return healthySchedulerResult(), nil
			case <-queryCtx.Done():
				return health.Result{}, queryCtx.Err()
			}
		}}
		inputs := healthInputs{targets: targets, request: health.Request{Check: (cfztv1alpha1.HealthCheckSpec{}).Effective()}}
		Expect(r.collectConnectorHealth(ctx, inputs, time.Second)).To(HaveLen(count))
		Expect(overLimit.Load()).To(BeFalse())
	})
})

func schedulerExposure(ctx context.Context, name, namespace, tunnel string) *cfztv1alpha1.CloudflareExposure {
	exposure := &cfztv1alpha1.CloudflareExposure{
		Name: name, Namespace: namespace,
		Spec: cfztv1alpha1.CloudflareExposureSpec{
			Hostname: name + ".example.com", TunnelRef: cfztv1alpha1.TunnelRef{Name: tunnel},
			Origin: &cfztv1alpha1.OriginSpec{Protocol: testProtocolHTTP, Host: "scheduler-origin.example.com", Port: 80},
			HealthCheck: &cfztv1alpha1.HealthCheckSpec{
				HTTPGet:  cfztv1alpha1.HTTPGetHealthCheck{Path: "/ready"},
				Interval: metav1.Duration{Duration: time.Hour}, SuccessThreshold: 1,
			},
		},
	}
	Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
	return exposure
}

func setHealthTestRoute(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, exposure *cfztv1alpha1.CloudflareExposure) {
	rule, err := tunnelconfig.Rule(exposure.Spec.Hostname, exposure.Spec.Origin, "")
	Expect(err).NotTo(HaveOccurred())
	if tunnel.Status.TunnelId == "" {
		tunnel.Status.TunnelId = testUUID1
	}
	tunnel.Status.IngressDocHash = "accepted"
	tunnel.Status.PendingIngressDocHash = ""
	tunnel.Status.Routes = []cfztv1alpha1.RouteStatus{{
		ExposureUid: exposure.UID, Namespace: exposure.Namespace, Name: exposure.Name,
		Hostname: exposure.Spec.Hostname, Hash: tunnelconfig.HashRule(rule), LastWrittenAt: metav1.Now(),
	}}
	Expect(k8sClient.Status().Update(ctx, tunnel)).To(Succeed())
}

func createHealthTestWorkload(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel) (*appsv1.DaemonSet, *corev1.Secret) {
	secret := createHealthTestSecret(ctx, tunnel)
	ds := workload.DaemonSet(tunnel, "test-token")
	ds.OwnerReferences = secret.OwnerReferences
	workload.ApplyOriginProbe(ds, &workload.OriginProbe{Image: "probe:test", SecretName: secret.Name, Checksum: "current-credentials"})
	Expect(k8sClient.Create(ctx, ds)).To(Succeed())
	return ds, secret
}

func createHealthTestSecret(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel) *corev1.Secret {
	data, err := health.NewCredentials(time.Now())
	Expect(err).NotTo(HaveOccurred())
	secret := &corev1.Secret{
		Name: probeSecretName(tunnel.Name), Namespace: tunnel.Spec.Cloudflared.Namespace, Data: data,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(tunnel, cfztv1alpha1.GroupVersion.WithKind("CloudflareTunnel"))},
	}
	Expect(k8sClient.Create(ctx, secret)).To(Succeed())
	return secret
}

func createHealthTestPod(ctx context.Context, ds *appsv1.DaemonSet, suffix, ip string, current bool) {
	template := ds.Spec.Template.DeepCopy()
	if !current {
		delete(template.Annotations, workload.ProbeChecksumAnnotation)
		template.Spec.Containers = template.Spec.Containers[:1]
	}
	pod := &corev1.Pod{
		Name: ds.Name + "-" + suffix, Namespace: ds.Namespace, Labels: template.Labels, Annotations: template.Annotations,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(ds, appsv1.SchemeGroupVersion.WithKind("DaemonSet"))},
		Spec:            template.Spec,
	}
	Expect(k8sClient.Create(ctx, pod)).To(Succeed())
	pod.Status.PodIP = ip
	pod.Status.PodIPs = []corev1.PodIP{{IP: ip}}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
}

func healthySchedulerResult() health.Result {
	return health.Result{Resolved: metav1.ConditionTrue, Reachable: metav1.ConditionTrue,
		TLSValid: metav1.ConditionUnknown, Healthy: metav1.ConditionTrue, StatusCode: 200, Reason: health.ReasonExpectedStatusCode}
}

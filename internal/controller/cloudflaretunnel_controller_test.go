package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/naming"
	"github.com/andrewreid/cfzt-operator/internal/workload"
)

var _ = Describe("CloudflareTunnel Controller", func() {
	const namespace = "cfzt-system"

	var (
		ctx        context.Context
		fakeCF     *cloudflare.FakeClient
		reconciler *CloudflareTunnelReconciler
		recorder   *record.FakeRecorder
	)

	BeforeEach(func() {
		ctx = context.Background()
		ensureNamespace(ctx, namespace)
		fakeCF = cloudflare.NewFake()
		recorder = record.NewFakeRecorder(1024)
		reconciler = &CloudflareTunnelReconciler{
			Client:              indexedClient,
			Scheme:              indexedClient.Scheme(),
			NewCloudflareClient: newFakeCloudflareClient(indexedClient, fakeCF),
			Recorder:            recorder,
		}
	})

	It("TestTunnelCreate", func() {
		tunnel := createTunnel(ctx, "create-tunnel", "homelab-rke2")
		createCredentials(ctx)

		reconcileTunnel(ctx, reconciler, tunnel.Name)

		created := fetchTunnel(ctx, tunnel.Name)
		Expect(created.Status.TunnelId).NotTo(BeEmpty())
		cfTunnel, err := fakeCF.Tunnels().Get(ctx, created.Status.TunnelId)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfTunnel.Name).To(Equal(desiredCloudflareTunnelName(created)))
		Expect(created.Status.TokenSecretRef.Name).To(Equal(naming.TokenSecretName(tunnel.Name)))
		Expect(meta.FindStatusCondition(created.Status.Conditions, ConditionReady).Status).To(Equal(metav1.ConditionFalse))
		Expect(meta.FindStatusCondition(created.Status.Conditions, ConditionReady).Reason).To(Equal(ReasonWorkloadNotReady))

		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: naming.TokenSecretName(tunnel.Name)}, secret)).To(Succeed())
		Expect(secret.Data).To(HaveKey(naming.TokenSecretKey))

		ds := &appsv1.DaemonSet{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: naming.DaemonSetName(tunnel.Name)}, ds)).To(Succeed())
		Expect(ds.Spec.Template.Spec.Containers[0].Image).To(Equal(workload.DefaultCloudflaredImage))
		Expect(ds.Spec.Template.Annotations).To(HaveKey(workload.TokenChecksumAnnotation))

		markDaemonSetReady(ctx, ds)
		reconcileTunnel(ctx, reconciler, tunnel.Name)

		ready := fetchTunnel(ctx, tunnel.Name)
		Expect(meta.FindStatusCondition(ready.Status.Conditions, ConditionReady).Status).To(Equal(metav1.ConditionTrue))
		Expect(meta.FindStatusCondition(ready.Status.Conditions, ConditionReady).Reason).To(Equal(ReasonReconciled))
	})

	It("TestTunnelStatusfulLegacyRenamed", func() {
		cfTunnel, err := fakeCF.Tunnels().Create(ctx, cloudflare.CreateTunnelInput{Name: "adopt-me", ConfigSrc: testConfigSrcCloudflare})
		Expect(err).NotTo(HaveOccurred())
		tunnel := createTunnel(ctx, "adopt-tunnel", "adopt-me")
		createCredentials(ctx)
		tunnel.Status.TunnelId = cfTunnel.ID
		Expect(k8sClient.Status().Update(ctx, tunnel)).To(Succeed())

		reconcileTunnel(ctx, reconciler, tunnel.Name)

		adopted := fetchTunnel(ctx, tunnel.Name)
		Expect(adopted.Status.TunnelId).To(Equal(cfTunnel.ID))
		renamed, err := fakeCF.Tunnels().Get(ctx, cfTunnel.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(renamed.Name).To(Equal(desiredCloudflareTunnelName(adopted)))
		expectRecordedEvent(recorder, EventRenamedTunnel)
	})

	It("TestTunnelGeneratedNameOrphanRecovery", func() {
		tunnel := createTunnel(ctx, "recover-tunnel", "recover-me")
		createCredentials(ctx)
		desiredName := desiredCloudflareTunnelName(tunnel)
		cfTunnel, err := fakeCF.Tunnels().Create(ctx, cloudflare.CreateTunnelInput{Name: desiredName, ConfigSrc: testConfigSrcCloudflare})
		Expect(err).NotTo(HaveOccurred())

		reconcileTunnel(ctx, reconciler, tunnel.Name)

		recovered := fetchTunnel(ctx, tunnel.Name)
		Expect(recovered.Status.TunnelId).To(Equal(cfTunnel.ID))
		expectRecordedEvent(recorder, EventRecoveredTunnel)
	})

	It("TestTunnelForeignTunnelRefuses", func() {
		_, err := fakeCF.Tunnels().Create(ctx, cloudflare.CreateTunnelInput{Name: "occupied-name", ConfigSrc: testConfigSrcCloudflare})
		Expect(err).NotTo(HaveOccurred())
		tunnel := createTunnel(ctx, "foreign-tunnel", "occupied-name")
		createCredentials(ctx)

		reconcileTunnel(ctx, reconciler, tunnel.Name)

		foreign := fetchTunnel(ctx, tunnel.Name)
		Expect(foreign.Status.TunnelId).To(BeEmpty())
		ready := meta.FindStatusCondition(foreign.Status.Conditions, ConditionReady)
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(ReasonForeignTunnel))
	})

	It("TestTunnelFinalizerAddedBeforeCloudflareCreate", func() {
		tunnel := createTunnel(ctx, "finalizer-first-tunnel", "finalizer-first")
		createCredentials(ctx)

		_, err := reconciler.Reconcile(ctx, reconcile.Request{Name: tunnel.Name})
		Expect(err).NotTo(HaveOccurred())

		current := fetchTunnel(ctx, tunnel.Name)
		Expect(current.Finalizers).To(ContainElement(naming.Finalizer))
		tunnels, err := fakeCF.Tunnels().List(ctx, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(tunnels).To(BeEmpty())
	})

	It("cleans up a tunnel whose create response never reached status", func() {
		tunnel := createTunnel(ctx, "pending-tunnel-delete", "pending-delete")
		createCredentials(ctx)
		request := reconcile.Request{Name: tunnel.Name}
		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		reconciler.NewCloudflareClient = func(context.Context, CredentialsRef) (cloudflare.Client, error) {
			return ambiguousTunnelClient{Client: fakeCF}, nil
		}
		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).To(MatchError(cloudflare.ErrUnavailable))
		current := fetchTunnel(ctx, tunnel.Name)
		Expect(current.Status.TunnelId).To(BeEmpty())
		Expect(current.Finalizers).To(ContainElement(coordinatorCleanupFinalizer))
		tunnels, err := fakeCF.Tunnels().List(ctx, desiredCloudflareTunnelName(current))
		Expect(err).NotTo(HaveOccurred())
		Expect(tunnels).To(HaveLen(1))

		reconciler.NewCloudflareClient = newFakeCloudflareClient(indexedClient, fakeCF)
		Expect(k8sClient.Delete(ctx, &corev1.Secret{Name: testCredsSecretName, Namespace: namespace})).To(Succeed())
		Expect(k8sClient.Delete(ctx, current)).To(Succeed())
		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).NotTo(BeZero())
		Expect(fetchTunnel(ctx, tunnel.Name).Finalizers).To(ContainElement(coordinatorCleanupFinalizer))

		createCredentials(ctx)
		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		_, err = fakeCF.Tunnels().Get(ctx, tunnels[0].ID)
		Expect(err).To(MatchError(cloudflare.ErrNotFound))
		Expect(k8sClient.Get(ctx, request.NamespacedName, &cfztv1alpha1.CloudflareTunnel{})).To(MatchError(apierrors.IsNotFound, "IsNotFound"))
	})

	It("removes the finalizer from a tunnel that never had valid credentials", func() {
		tunnel := createTunnel(ctx, "unstarted-tunnel-delete", "unstarted-delete")
		tunnel.Spec.CredentialsSecretRef.Name = "unconfigured-tunnel-secret"
		Expect(k8sClient.Update(ctx, tunnel)).To(Succeed())
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		current := fetchTunnel(ctx, tunnel.Name)
		Expect(current.Finalizers).To(ConsistOf(naming.Finalizer))
		Expect(meta.FindStatusCondition(current.Status.Conditions, ConditionReady).Reason).To(Equal(ReasonCredentialsMissing))
		Expect(k8sClient.Delete(ctx, current)).To(Succeed())
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		key := types.NamespacedName{Name: tunnel.Name}
		Expect(k8sClient.Get(ctx, key, &cfztv1alpha1.CloudflareTunnel{})).To(MatchError(apierrors.IsNotFound, "IsNotFound"))
	})

	It("TestTunnelNameLengthValidation", func() {
		tunnel := &cfztv1alpha1.CloudflareTunnel{
			Name: "too-long-tunnel-name",
			Spec: cfztv1alpha1.CloudflareTunnelSpec{
				CredentialsSecretRef: cfztv1alpha1.CredentialsSecretRef{Name: testCredsSecretName},
				TunnelName:           strings.Repeat("a", 107),
				Cloudflared:          cfztv1alpha1.CloudflaredSpec{Namespace: testCredsNamespace},
			},
		}

		err := k8sClient.Create(ctx, tunnel)
		Expect(apierrors.IsInvalid(err)).To(BeTrue())
	})

	It("TestTunnelStaleStatusIDRecreates", func() {
		tunnel := createTunnel(ctx, "stale-id-tunnel", "stale-id")
		createCredentials(ctx)
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		previous := fetchTunnel(ctx, tunnel.Name)
		Expect(previous.Status.IngressDocHash).NotTo(BeEmpty())
		Expect(fakeCF.Tunnels().Delete(ctx, previous.Status.TunnelId)).To(Succeed())

		reconcileTunnel(ctx, reconciler, tunnel.Name)

		current := fetchTunnel(ctx, tunnel.Name)
		Expect(current.Status.TunnelId).NotTo(BeEmpty())
		Expect(current.Status.TunnelId).NotTo(Equal(previous.Status.TunnelId))
		cfTunnel, err := fakeCF.Tunnels().Get(ctx, current.Status.TunnelId)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfTunnel.Name).To(Equal(desiredCloudflareTunnelName(current)))
		Expect(fakeCF.ConfigurationUpdateCalls(current.Status.TunnelId)).To(Equal(1))
	})

	It("TestTunnelFinalizerBlocksForeignStatusID", func() {
		cfTunnel, err := fakeCF.Tunnels().Create(ctx, cloudflare.CreateTunnelInput{Name: "actual-foreign", ConfigSrc: testConfigSrcCloudflare})
		Expect(err).NotTo(HaveOccurred())
		tunnel := createTunnel(ctx, "foreign-delete", "wanted-name")
		createCredentials(ctx)
		tunnel.Finalizers = []string{naming.Finalizer}
		Expect(k8sClient.Update(ctx, tunnel)).To(Succeed())
		tunnel.Status.TunnelId = cfTunnel.ID
		Expect(k8sClient.Status().Update(ctx, tunnel)).To(Succeed())

		Expect(k8sClient.Delete(ctx, tunnel)).To(Succeed())
		reconcileTunnel(ctx, reconciler, tunnel.Name)

		blocked := fetchTunnel(ctx, tunnel.Name)
		Expect(blocked.Finalizers).To(ContainElement(naming.Finalizer))
		Expect(meta.FindStatusCondition(blocked.Status.Conditions, ConditionReady).Reason).To(Equal(ReasonForeignTunnel))
		_, err = fakeCF.Tunnels().Get(ctx, cfTunnel.ID)
		Expect(err).NotTo(HaveOccurred())
	})

	It("TestTunnelTokenRotation", func() {
		now := time.Now()
		reconciler.tunnelClock = func() time.Time { return now }
		tunnel := createTunnel(ctx, "rotate-tunnel", "rotate-me")
		createCredentials(ctx)
		reconcileTunnel(ctx, reconciler, tunnel.Name)

		current := fetchTunnel(ctx, tunnel.Name)
		ds := &appsv1.DaemonSet{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: naming.DaemonSetName(tunnel.Name)}, ds)).To(Succeed())
		markDaemonSetReady(ctx, ds)
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		oldChecksum := ds.Spec.Template.Annotations[workload.TokenChecksumAnnotation]
		fakeCF.SetTunnelToken(current.Status.TunnelId, "rotated-token")
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: naming.DaemonSetName(tunnel.Name)}, ds)).To(Succeed())
		Expect(ds.Spec.Template.Annotations[workload.TokenChecksumAnnotation]).To(Equal(oldChecksum))
		now = now.Add(publicationRefreshInterval)

		reconcileTunnel(ctx, reconciler, tunnel.Name)

		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: naming.DaemonSetName(tunnel.Name)}, ds)).To(Succeed())
		Expect(ds.Spec.Template.Annotations[workload.TokenChecksumAnnotation]).NotTo(Equal(oldChecksum))
		Expect(ds.Spec.Template.Annotations[workload.TokenChecksumAnnotation]).To(Equal(workload.TokenChecksum("rotated-token")))

		secret := &corev1.Secret{}
		key := types.NamespacedName{Namespace: namespace, Name: naming.TokenSecretName(tunnel.Name)}
		Expect(k8sClient.Get(ctx, key, secret)).To(Succeed())
		secret.Data[naming.TokenSecretKey] = []byte("different-local-token")
		Expect(k8sClient.Update(ctx, secret)).To(Succeed())
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		Expect(k8sClient.Get(ctx, key, secret)).To(Succeed())
		Expect(secret.Data[naming.TokenSecretKey]).To(Equal([]byte("rotated-token")))
	})

	It("TestTunnelFinalizerNoop", func() {
		tunnel := createTunnel(ctx, "delete-tunnel", "delete-me")
		createCredentials(ctx)
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		current := fetchTunnel(ctx, tunnel.Name)
		Expect(current.Finalizers).To(ContainElement(naming.Finalizer))
		Expect(current.Status.TunnelId).NotTo(BeEmpty())
		tunnelID := current.Status.TunnelId
		drainRecordedEvents(recorder)

		Expect(k8sClient.Delete(ctx, current)).To(Succeed())
		result, err := reconciler.Reconcile(ctx, reconcile.Request{Name: tunnel.Name})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).NotTo(BeZero())
		draining := fetchTunnel(ctx, tunnel.Name)
		Expect(draining.Finalizers).To(ContainElement(naming.Finalizer))
		Expect(meta.FindStatusCondition(draining.Status.Conditions, ConditionReady).Reason).To(Equal(ReasonWorkloadNotReady))

		reconcileTunnel(ctx, reconciler, tunnel.Name)
		expectRecordedEvent(recorder, EventDeletedTunnel)

		Eventually(func(g Gomega) {
			err := k8sClient.Get(ctx, types.NamespacedName{Name: tunnel.Name}, &cfztv1alpha1.CloudflareTunnel{})
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
		}).Should(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: naming.TokenSecretName(tunnel.Name)}, &corev1.Secret{})).To(MatchError(ContainSubstring("not found")))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: naming.DaemonSetName(tunnel.Name)}, &appsv1.DaemonSet{})).To(MatchError(ContainSubstring("not found")))
		_, err = fakeCF.Tunnels().Get(ctx, tunnelID)
		Expect(err).To(MatchError(cloudflare.ErrNotFound))
	})

	It("TestTunnelFinalizerMissingCredentialsRequeues", func() {
		tunnel := createTunnel(ctx, "delete-tunnel-missing-creds", "delete-missing-creds")
		createCredentials(ctx)
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		current := fetchTunnel(ctx, tunnel.Name)
		tunnelID := current.Status.TunnelId
		Expect(tunnelID).NotTo(BeEmpty())
		Expect(k8sClient.Delete(ctx, &corev1.Secret{Name: testCredsSecretName, Namespace: namespace})).To(Succeed())

		Expect(k8sClient.Delete(ctx, current)).To(Succeed())
		result, err := reconciler.Reconcile(ctx, reconcile.Request{Name: tunnel.Name})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).NotTo(BeZero())
		blocked := fetchTunnel(ctx, tunnel.Name)
		Expect(blocked.Finalizers).To(ContainElement(naming.Finalizer))
		Expect(meta.FindStatusCondition(blocked.Status.Conditions, ConditionReady).Reason).To(Equal(ReasonWorkloadNotReady))

		result, err = reconciler.Reconcile(ctx, reconcile.Request{Name: tunnel.Name})

		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).NotTo(BeZero())
		blocked = fetchTunnel(ctx, tunnel.Name)
		Expect(blocked.Finalizers).To(ContainElement(naming.Finalizer))
		Expect(meta.FindStatusCondition(blocked.Status.Conditions, ConditionReady).Reason).To(Equal(ReasonCredentialsMissing))
		_, err = fakeCF.Tunnels().Get(ctx, tunnelID)
		Expect(err).NotTo(HaveOccurred())

		createCredentials(ctx)
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		Eventually(func(g Gomega) {
			err := k8sClient.Get(ctx, types.NamespacedName{Name: tunnel.Name}, &cfztv1alpha1.CloudflareTunnel{})
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
		}).Should(Succeed())
	})

	It("TestTunnelBlockedByRoutes", func() {
		tunnel := createTunnel(ctx, "route-blocked-tunnel", "route-blocked")
		createCredentials(ctx)
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		_ = createTunnelRoute(ctx, "route-blocking-delete", tunnel.Name, "172.16.200.0/24")
		current := fetchTunnel(ctx, tunnel.Name)

		Expect(k8sClient.Delete(ctx, current)).To(Succeed())
		reconcileTunnel(ctx, reconciler, tunnel.Name)

		blocked := fetchTunnel(ctx, tunnel.Name)
		Expect(blocked.Finalizers).To(ContainElement(naming.Finalizer))
		Expect(meta.FindStatusCondition(blocked.Status.Conditions, ConditionReady).Reason).To(Equal(ReasonBlockedByRoutes))
		_, err := fakeCF.Tunnels().Get(ctx, blocked.Status.TunnelId)
		Expect(err).NotTo(HaveOccurred())
	})

	It("TestTunnelConditionsTransition", func() {
		tunnel := createTunnel(ctx, "condition-tunnel", "condition-me")
		_ = k8sClient.Delete(ctx, &corev1.Secret{Name: testCredsSecretName, Namespace: namespace})

		reconcileTunnel(ctx, reconciler, tunnel.Name)

		missing := fetchTunnel(ctx, tunnel.Name)
		ready := meta.FindStatusCondition(missing.Status.Conditions, ConditionReady)
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(ReasonCredentialsMissing))

		createCredentials(ctx)
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		ds := &appsv1.DaemonSet{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: naming.DaemonSetName(tunnel.Name)}, ds)).To(Succeed())
		markDaemonSetReady(ctx, ds)
		reconcileTunnel(ctx, reconciler, tunnel.Name)

		reconciled := fetchTunnel(ctx, tunnel.Name)
		Expect(meta.FindStatusCondition(reconciled.Status.Conditions, ConditionReady).Status).To(Equal(metav1.ConditionTrue))
		Expect(meta.FindStatusCondition(reconciled.Status.Conditions, ConditionProgressing).Status).To(Equal(metav1.ConditionFalse))
	})
})

type ambiguousTunnelClient struct {
	cloudflare.Client
}

func (c ambiguousTunnelClient) Tunnels() cloudflare.Tunnels {
	return ambiguousTunnelCreate{Tunnels: c.Client.Tunnels()}
}

type ambiguousTunnelCreate struct {
	cloudflare.Tunnels
}

func (c ambiguousTunnelCreate) Create(ctx context.Context, input cloudflare.CreateTunnelInput) (*cloudflare.Tunnel, error) {
	if _, err := c.Tunnels.Create(ctx, input); err != nil {
		return nil, err
	}
	return nil, cloudflare.ErrUnavailable
}

func ensureNamespace(ctx context.Context, name string) {
	ns := &corev1.Namespace{Name: name}
	err := k8sClient.Create(ctx, ns)
	if err != nil && !apierrors.IsAlreadyExists(err) {
		Expect(err).NotTo(HaveOccurred())
	}
}

func createCredentials(ctx context.Context) {
	const namespace = "cfzt-system"
	const name = "cloudflare-credentials"
	secret := &corev1.Secret{
		Name: name, Namespace: namespace,
		Data: map[string][]byte{
			testAccountIDKey:        []byte("account-1"),
			testCoordinatorTokenKey: []byte("token-1"),
		},
	}
	err := k8sClient.Create(ctx, secret)
	if apierrors.IsAlreadyExists(err) {
		current := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, current)).To(Succeed())
		current.Data = secret.Data
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		return
	}
	Expect(err).NotTo(HaveOccurred())
}

func createTunnel(ctx context.Context, name, tunnelName string) *cfztv1alpha1.CloudflareTunnel {
	tunnel := &cfztv1alpha1.CloudflareTunnel{
		Name: name,
		Spec: cfztv1alpha1.CloudflareTunnelSpec{
			CredentialsSecretRef: cfztv1alpha1.CredentialsSecretRef{Name: testCredsSecretName},
			TunnelName:           tunnelName,
			Dns:                  cfztv1alpha1.DnsSpec{Manage: true},
			Cloudflared: cfztv1alpha1.CloudflaredSpec{
				Namespace: testCredsNamespace,
			},
		},
	}
	Expect(k8sClient.Create(ctx, tunnel)).To(Succeed())
	return tunnel
}

func fetchTunnel(ctx context.Context, name string) *cfztv1alpha1.CloudflareTunnel {
	tunnel := &cfztv1alpha1.CloudflareTunnel{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, tunnel)).To(Succeed())
	return tunnel
}

func reconcileTunnel(ctx context.Context, reconciler *CloudflareTunnelReconciler, name string) {
	_, err := reconciler.Reconcile(ctx, reconcile.Request{Name: name})
	Expect(err).NotTo(HaveOccurred())
	current := &cfztv1alpha1.CloudflareTunnel{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: name}, current); err != nil {
		return
	}
	if current.DeletionTimestamp.IsZero() && len(current.Status.Conditions) == 0 {
		_, err = reconciler.Reconcile(ctx, reconcile.Request{Name: name})
		Expect(err).NotTo(HaveOccurred())
	}
}

func markDaemonSetReady(ctx context.Context, ds *appsv1.DaemonSet) {
	latest := &appsv1.DaemonSet{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ds.Namespace, Name: ds.Name}, latest)).To(Succeed())
	latest.Status.NumberReady = 1
	latest.Status.DesiredNumberScheduled = 1
	err := k8sClient.Status().Update(ctx, latest)
	if apierrors.IsNotFound(err) {
		Fail(fmt.Sprintf("DaemonSet %s/%s not found", ds.Namespace, ds.Name))
	}
	Expect(err).NotTo(HaveOccurred())
}

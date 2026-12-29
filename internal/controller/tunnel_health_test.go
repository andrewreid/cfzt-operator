package controller

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/health"
	"github.com/andrewreid/cfzt-operator/internal/naming"
	"github.com/andrewreid/cfzt-operator/internal/workload"
)

var _ = Describe("Tunnel probe workload", func() {
	const image = "ghcr.io/andrewreid/cfzt-operator:testing"
	var (
		ctx        context.Context
		fakeCF     *cloudflare.FakeClient
		reconciler *CloudflareTunnelReconciler
		recorder   *record.FakeRecorder
	)
	BeforeEach(func() {
		ctx = context.Background()
		ensureNamespace(ctx, testCredsNamespace)
		ensureNamespace(ctx, exposureTestNamespace)
		fakeCF = cloudflare.NewFake()
		recorder = newTestFakeRecorder()
		reconciler = &CloudflareTunnelReconciler{
			Client:              indexedClient,
			Scheme:              indexedClient.Scheme(),
			Recorder:            recorder,
			NewCloudflareClient: newFakeCloudflareClient(indexedClient, fakeCF),
			APIReader:           k8sClient,
		}
	})

	It("adds, renews and removes the probe without rewriting ingress", func() {
		now := time.Now()
		reconciler.tunnelClock = func() time.Time { return now }
		tunnel := readyTunnel(ctx, reconciler, "probe-lifecycle", "probe-lifecycle")
		exposure := createExposure(ctx, "probe-lifecycle", tunnel.Name, "probe.example.com", false)
		waitForIndexedTunnelExposures(ctx, reconciler, tunnel.Name, exposure)
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		accepted := fetchTunnel(ctx, tunnel.Name).Status.Routes
		calls := fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)
		secretKey := probeSecretKey(tunnel)
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, secretKey, &corev1.Secret{}))).To(BeTrue())

		reconciler.ProbeImage = image
		exposure.Spec.HealthCheck = &cfztv1alpha1.HealthCheckSpec{}
		Expect(k8sClient.Update(ctx, exposure)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, reconciler, tunnel.Name, exposure)
		request := reconcile.Request{Name: tunnel.Name}
		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(publicationRefreshInterval))
		var secret corev1.Secret
		Expect(k8sClient.Get(ctx, secretKey, &secret)).To(Succeed())
		Expect(isTunnelWorkloadOwned(&secret, tunnel)).To(BeTrue())
		Expect(secret.Type).To(Equal(corev1.SecretTypeOpaque))
		Expect(secret.Data).To(HaveLen(5))
		Expect(health.CredentialsValid(secret.Data, time.Now())).To(BeTrue())
		ds := fetchCATestDaemonSet(ctx, reconciler, tunnel)
		Expect(ds.Spec.Template.Spec.Containers).To(HaveLen(2))
		Expect(ds.Spec.Template.Spec.Containers[1].Image).To(Equal(image))
		checksum := ds.Spec.Template.Annotations[workload.ProbeChecksumAnnotation]
		Expect(checksum).To(MatchRegexp("^[a-f0-9]{64}$"))

		exposure.Spec.HealthCheck.HTTPGet.Path = "/healthz"
		Expect(k8sClient.Update(ctx, exposure)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, reconciler, tunnel.Name, exposure)
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		Expect(fetchCATestDaemonSet(ctx, reconciler, tunnel).ResourceVersion).To(Equal(ds.ResourceVersion))
		var unchanged corev1.Secret
		Expect(k8sClient.Get(ctx, secretKey, &unchanged)).To(Succeed())
		Expect(unchanged.ResourceVersion).To(Equal(secret.ResourceVersion))

		secret.Data, err = health.NewCredentials(time.Now().AddDate(0, 0, -350))
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Update(ctx, &secret)).To(Succeed())
		nearExpiryChecksum := reconciler.tunnelProbeSpec(&secret).Checksum
		reconciler.Client = probeSecretFailureClient{Client: indexedClient, key: secretKey, failUpdate: true}
		result, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(probeWorkloadRetryInterval))
		expectRecordedEvent(recorder, reasonProbeSecretUnavailable)
		Expect(k8sClient.Get(ctx, secretKey, &unchanged)).To(Succeed())
		Expect(unchanged.ResourceVersion).To(Equal(secret.ResourceVersion))
		Expect(fetchCATestDaemonSet(ctx, reconciler, tunnel).Spec.Template.Annotations[workload.ProbeChecksumAnnotation]).To(Equal(nearExpiryChecksum))
		reconciler.Client = indexedClient
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		var renewed corev1.Secret
		Expect(k8sClient.Get(ctx, secretKey, &renewed)).To(Succeed())
		Expect(renewed.UID).To(Equal(secret.UID))
		Expect(health.CredentialsValid(renewed.Data, time.Now())).To(BeTrue())
		renewedChecksum := fetchCATestDaemonSet(ctx, reconciler, tunnel).Spec.Template.Annotations[workload.ProbeChecksumAnnotation]
		Expect(renewedChecksum).To(Equal(reconciler.tunnelProbeSpec(&renewed).Checksum))
		Expect(renewedChecksum).NotTo(Equal(nearExpiryChecksum))

		exposure.Spec.HealthCheck = nil
		Expect(k8sClient.Update(ctx, exposure)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, reconciler, tunnel.Name, exposure)
		reconciler.Client = probeSecretFailureClient{Client: indexedClient, key: secretKey, failDelete: true}
		result, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(probeWorkloadRetryInterval))
		expectRecordedEvent(recorder, reasonProbeSecretCleanup)
		Expect(k8sClient.Get(ctx, secretKey, &corev1.Secret{})).To(Succeed())
		removed := fetchCATestDaemonSet(ctx, reconciler, tunnel)
		Expect(removed.Spec.Template.Spec.Containers).To(HaveLen(1))
		Expect(removed.Spec.Template.Spec.Volumes).To(BeEmpty())
		Expect(removed.Spec.Template.Annotations).NotTo(HaveKey(workload.ProbeChecksumAnnotation))
		reconciler.Client = indexedClient
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, secretKey, &corev1.Secret{}))).To(BeTrue())
		key := types.NamespacedName{Namespace: secretKey.Namespace, Name: naming.TokenSecretName(tunnel.Name)}
		Expect(k8sClient.Get(ctx, key, &corev1.Secret{})).To(Succeed())
		Expect(fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)).To(Equal(calls))
		Expect(fetchTunnel(ctx, tunnel.Name).Status.Routes).To(Equal(accepted))
	})

	It("publishes sibling ingress despite a missing image or foreign probe Secret", func() {
		tunnel := readyTunnel(ctx, reconciler, "probe-ownership", "probe-ownership")
		exposure := createExposure(ctx, "probe-ownership", tunnel.Name, "probe-ownership.example.com", false)
		sibling := createExposure(ctx, "probe-sibling", tunnel.Name, "probe-sibling.example.com", false)
		exposure.Spec.HealthCheck = &cfztv1alpha1.HealthCheckSpec{}
		Expect(k8sClient.Update(ctx, exposure)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, reconciler, tunnel.Name, exposure, sibling)
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		expectRecordedEvent(recorder, reasonProbeImageMissing)
		Expect(fetchTunnel(ctx, tunnel.Name).Status.Routes).To(HaveLen(2))
		key := probeSecretKey(tunnel)
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.Secret{}))).To(BeTrue())

		foreign := &corev1.Secret{
			Name: key.Name, Namespace: key.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: cfztv1alpha1.GroupVersion.String(), Kind: "CloudflareTunnel",
				Name: tunnel.Name, UID: "previous-tunnel-uid", Controller: new(true),
			}},
			Data: map[string][]byte{"foreign": []byte("foreign")},
		}
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		calls := fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)
		sibling.Spec.Origin.Port++
		Expect(k8sClient.Update(ctx, sibling)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, reconciler, tunnel.Name, sibling)
		reconciler.ProbeImage = image
		result, err := reconciler.Reconcile(ctx, reconcile.Request{Name: tunnel.Name})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(probeWorkloadRetryInterval))
		expectRecordedEvent(recorder, reasonProbeSecretConflict)
		Expect(fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)).To(Equal(calls + 1))
		Expect(fetchTunnel(ctx, tunnel.Name).Status.Routes[1].LastAppliedOrigin).To(Equal(sibling.Spec.Origin))
		Expect(fetchCATestDaemonSet(ctx, reconciler, tunnel).Spec.Template.Spec.Containers).To(HaveLen(1))

		exposure.Spec.HealthCheck = nil
		Expect(k8sClient.Update(ctx, exposure)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, reconciler, tunnel.Name, exposure)
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		var unchanged corev1.Secret
		Expect(k8sClient.Get(ctx, key, &unchanged)).To(Succeed())
		Expect(unchanged.ResourceVersion).To(Equal(foreign.ResourceVersion))
	})
})

type probeSecretFailureClient struct {
	client.Client
	key                    types.NamespacedName
	failUpdate, failDelete bool
}

func (c probeSecretFailureClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if c.failUpdate && client.ObjectKeyFromObject(obj) == c.key {
		return apierrors.NewServiceUnavailable("probe credential renewal test")
	}
	return c.Client.Update(ctx, obj, opts...)
}

func (c probeSecretFailureClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if c.failDelete && client.ObjectKeyFromObject(obj) == c.key {
		return apierrors.NewServiceUnavailable("probe credential cleanup test")
	}
	return c.Client.Delete(ctx, obj, opts...)
}

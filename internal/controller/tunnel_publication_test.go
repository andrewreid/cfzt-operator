package controller

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/origin"
	"github.com/andrewreid/cfzt-operator/internal/tunnelconfig"
	"github.com/andrewreid/cfzt-operator/internal/workload"
)

var _ = Describe("Tunnel ingress publication", func() {
	var (
		ctx        context.Context
		fakeCF     *cloudflare.FakeClient
		reconciler *CloudflareTunnelReconciler
	)
	BeforeEach(func() {
		ctx = context.Background()
		ensureNamespace(ctx, testCredsNamespace)
		ensureNamespace(ctx, exposureTestNamespace)
		fakeCF = cloudflare.NewFake()
		reconciler = &CloudflareTunnelReconciler{
			Client:              indexedClient,
			Scheme:              indexedClient.Scheme(),
			Recorder:            newTestRecorder(),
			NewCloudflareClient: newFakeCloudflareClient(indexedClient, fakeCF),
			APIReader:           k8sClient,
		}
	})

	It("rejects a staged ingress change when its profile is deleted before publication", func() {
		const name = "publication-profile-revoked"
		tunnel := readyTunnel(ctx, reconciler, name, name)
		profile := &cfztv1alpha1.CloudflareExposureProfile{
			Name: name, Namespace: exposureTestNamespace,
			Spec: cfztv1alpha1.CloudflareExposureProfileSpec{Origin: &cfztv1alpha1.ExposureProfileOrigin{
				Timeouts: &cfztv1alpha1.OriginTimeouts{Connect: &metav1.Duration{Duration: 3 * time.Second}},
			}},
		}
		Expect(k8sClient.Create(ctx, profile)).To(Succeed())
		exposure := createExposure(ctx, name, tunnel.Name, "profile-revoked.example.com", false)
		exposure.Spec.ProfileRef = &cfztv1alpha1.ExposureProfileRef{Name: profile.Name}
		Expect(k8sClient.Update(ctx, exposure)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, reconciler, tunnel.Name, exposure)
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		accepted := fetchTunnel(ctx, tunnel.Name).Status.Routes
		Expect(accepted).To(HaveLen(1))
		calls := fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)

		profile.Spec.Origin.Timeouts.Connect.Duration = 7 * time.Second
		Expect(k8sClient.Update(ctx, profile)).To(Succeed())
		revoked := false
		reconciler.APIReader = publicationReadHook{Reader: k8sClient, before: func(object client.Object) {
			if _, isProfile := object.(*cfztv1alpha1.CloudflareExposureProfile); isProfile && !revoked && fetchTunnel(ctx, tunnel.Name).Status.PendingIngressDocHash != "" {
				Expect(k8sClient.Delete(ctx, profile)).To(Succeed())
				revoked = true
			}
		}}
		result, err := reconciler.Reconcile(ctx, reconcile.Request{Name: tunnel.Name})
		Expect(err).NotTo(HaveOccurred())
		Expect(revoked).To(BeTrue())
		Expect(result.RequeueAfter).To(Equal(immediateRequeueDelay))
		Expect(fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)).To(Equal(calls + 1))
		document, err := fakeCF.Configuration(tunnel.Status.TunnelId)
		Expect(err).NotTo(HaveOccurred())
		Expect(document.Ingress).To(Equal([]cloudflare.IngressRule{{Service: tunnelconfig.CatchAllService}}))
		current := fetchTunnel(ctx, tunnel.Name)
		Expect(current.Status.Routes).To(BeEmpty())
		Expect(current.Status.PendingIngressDocHash).To(BeEmpty())
	})

	It("checks for profile opt-in before publishing an indexed legacy exposure", func() {
		const name = "publication-profile-opt-in"
		tunnel := readyTunnel(ctx, reconciler, name, name)
		exposure := createExposure(ctx, name, tunnel.Name, "profile-opt-in.example.com", false)
		waitForIndexedTunnelExposures(ctx, reconciler, tunnel.Name, exposure)
		calls := fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)
		changed := false
		reconciler.APIReader = publicationReadHook{Reader: k8sClient, before: func(object client.Object) {
			if _, isExposure := object.(*cfztv1alpha1.CloudflareExposure); isExposure && !changed {
				exposure.Spec.ProfileRef = &cfztv1alpha1.ExposureProfileRef{Name: "unavailable"}
				Expect(k8sClient.Update(ctx, exposure)).To(Succeed())
				changed = true
			}
		}}
		result, err := reconciler.Reconcile(ctx, reconcile.Request{Name: tunnel.Name})
		Expect(err).NotTo(HaveOccurred())
		Expect(changed).To(BeTrue())
		Expect(result.RequeueAfter).To(Equal(immediateRequeueDelay))
		Expect(fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)).To(Equal(calls))
		Expect(fetchTunnel(ctx, tunnel.Name).Status.Routes).To(BeEmpty())
	})

	It("keeps inherited probe credentials and ingress during transient profile reads", func() {
		const name = "publication-profile-pending"
		tunnel := readyTunnel(ctx, reconciler, name, name)
		reconciler.ProbeImage = "operator:test"
		profile := &cfztv1alpha1.CloudflareExposureProfile{
			Name: name, Namespace: exposureTestNamespace,
			Spec: cfztv1alpha1.CloudflareExposureProfileSpec{
				HealthCheck: &cfztv1alpha1.ExposureProfileHealthCheck{},
			},
		}
		Expect(k8sClient.Create(ctx, profile)).To(Succeed())
		exposure := createExposure(ctx, name, tunnel.Name, "profile-pending.example.com", false)
		exposure.Spec.ProfileRef = &cfztv1alpha1.ExposureProfileRef{Name: profile.Name}
		Expect(k8sClient.Update(ctx, exposure)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, reconciler, tunnel.Name, exposure)

		probeKey := probeSecretKey(tunnel)
		unavailable := unavailableProfileReader{Reader: k8sClient}
		reconciler.APIReader = unavailable
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		Expect(fetchTunnel(ctx, tunnel.Name).Status.Routes).To(BeEmpty())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, probeKey, &corev1.Secret{}))).To(BeTrue())
		Expect(fetchCATestDaemonSet(ctx, reconciler, tunnel).Spec.Template.Annotations).NotTo(HaveKey(workload.ProbeChecksumAnnotation))

		reconciler.APIReader = k8sClient
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		accepted := fetchTunnel(ctx, tunnel.Name).Status.Routes
		Expect(accepted).To(HaveLen(1))
		ds := fetchCATestDaemonSet(ctx, reconciler, tunnel)
		Expect(ds.Spec.Template.Annotations).To(HaveKey(workload.ProbeChecksumAnnotation))
		var secret corev1.Secret
		Expect(k8sClient.Get(ctx, probeKey, &secret)).To(Succeed())
		calls := fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)

		reconciler.APIReader = unavailable
		result, err := reconciler.Reconcile(ctx, reconcile.Request{Name: tunnel.Name})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(30 * time.Second))
		Expect(fetchTunnel(ctx, tunnel.Name).Status.Routes).To(Equal(accepted))
		Expect(fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)).To(Equal(calls))
		Expect(fetchCATestDaemonSet(ctx, reconciler, tunnel).Generation).To(Equal(ds.Generation))
		var retainedSecret corev1.Secret
		Expect(k8sClient.Get(ctx, probeKey, &retainedSecret)).To(Succeed())
		Expect(retainedSecret.UID).To(Equal(secret.UID))
	})

	It("retries a missing source and keeps its accepted route while updating siblings", func() {
		tunnel := readyTunnel(ctx, reconciler, "publication-source", "publication-source")
		service := &corev1.Service{Name: "publication-source", Namespace: exposureTestNamespace}
		service.Spec.Ports = []corev1.ServicePort{{Port: 80}}

		sourced := createSourceRefExposure(ctx, "publication-source", tunnel.Name, "source.example.com", service.Name, false)
		sourced.Spec.Origin = &cfztv1alpha1.OriginSpec{Protocol: "http", Host: "source.media.svc.cluster.local", Port: 80}
		Expect(k8sClient.Update(ctx, sourced)).To(Succeed())
		sibling := createExposure(ctx, "publication-source-sibling", tunnel.Name, "sibling.example.com", false)
		waitForIndexedTunnelExposures(ctx, reconciler, tunnel.Name, sourced, sibling)
		request := reconcile.Request{Name: tunnel.Name}
		result, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(30 * time.Second))
		blocked := fetchTunnel(ctx, tunnel.Name)
		Expect(blocked.Status.Routes).To(HaveLen(1))
		Expect(blocked.Status.Routes[0].ExposureUid).To(Equal(sibling.UID))

		Expect(k8sClient.Create(ctx, service)).To(Succeed())
		result, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeZero())
		Expect(fetchExposure(ctx, sourced.Name).ResourceVersion).To(Equal(sourced.ResourceVersion))

		before := fetchTunnel(ctx, tunnel.Name)
		Expect(before.Status.Routes).To(HaveLen(2))
		accepted := before.Status.Routes[1]
		Expect(accepted.ExposureUid).To(Equal(sourced.UID))

		Expect(k8sClient.Delete(ctx, service)).To(Succeed())
		sourced.Spec.Origin.Port = 8080
		Expect(k8sClient.Update(ctx, sourced)).To(Succeed())
		sibling.Spec.Origin.Port = 8081
		Expect(k8sClient.Update(ctx, sibling)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, reconciler, tunnel.Name, sourced, sibling)
		reconcileTunnel(ctx, reconciler, tunnel.Name)

		doc, err := fakeCF.Configuration(tunnel.Status.TunnelId)
		Expect(err).NotTo(HaveOccurred())
		Expect(doc.Ingress).To(Equal([]cloudflare.IngressRule{
			{Hostname: sibling.Spec.Hostname, Service: "http://publication-source-sibling.media.svc.cluster.local:8081"},
			{Hostname: sourced.Spec.Hostname, Service: "http://source.media.svc.cluster.local:80"},
			{Service: tunnelconfig.CatchAllService},
		}))
		Expect(fetchTunnel(ctx, tunnel.Name).Status.Routes[1]).To(Equal(accepted))
	})

	It("preserves the accepted duplicate-host owner and drops its route on deletion", func() {
		tunnel := readyTunnel(ctx, reconciler, "publication-conflict", "publication-conflict")
		original := createExposure(ctx, "publication-original", tunnel.Name, "conflict.example.com", false)
		original.Finalizers = []string{"cfzt.reid.ee/test-hold"}
		Expect(k8sClient.Update(ctx, original)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, reconciler, tunnel.Name, original)
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		before := fetchTunnel(ctx, tunnel.Name)
		Expect(before.Status.Routes).To(HaveLen(1))
		accepted := before.Status.Routes[0]

		duplicate := createSourceRefExposure(ctx, "publication-duplicate", tunnel.Name, original.Spec.Hostname, "unavailable-source", false)
		duplicate.Spec.Origin = &cfztv1alpha1.OriginSpec{Protocol: "http", Host: "duplicate.media.svc.cluster.local", Port: 80}
		Expect(k8sClient.Update(ctx, duplicate)).To(Succeed())
		conflicting := fetchExposure(ctx, original.Name)
		conflicting.Spec.Origin.Port = 8082
		Expect(k8sClient.Update(ctx, conflicting)).To(Succeed())
		sibling := createExposure(ctx, "publication-conflict-sibling", tunnel.Name, "unrelated.example.com", false)
		waitForIndexedTunnelExposures(ctx, reconciler, tunnel.Name, conflicting, duplicate, sibling)

		reconcileTunnel(ctx, reconciler, tunnel.Name)

		current := fetchTunnel(ctx, tunnel.Name)
		Expect(meta.FindStatusCondition(current.Status.Conditions, ConditionReady).Reason).To(Equal(ReasonHostnameConflict))
		Expect(current.Status.Routes).To(HaveLen(2))
		Expect(current.Status.Routes[0]).To(Equal(accepted))
		Expect(current.Status.Routes[1].ExposureUid).To(Equal(sibling.UID))

		Expect(k8sClient.Delete(ctx, conflicting)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, reconciler, tunnel.Name, fetchExposure(ctx, original.Name))
		reconcileTunnel(ctx, reconciler, tunnel.Name)

		current = fetchTunnel(ctx, tunnel.Name)
		Expect(current.Status.Routes).To(HaveLen(1))
		Expect(current.Status.Routes[0].ExposureUid).To(Equal(sibling.UID))
		doc, err := fakeCF.Configuration(tunnel.Status.TunnelId)
		Expect(err).NotTo(HaveOccurred())
		Expect(doc.Ingress).To(HaveLen(2))
		Expect(doc.Ingress[0].Hostname).To(Equal(sibling.Spec.Hostname))
	})

	It("backfills accepted origin status without replacing an unchanged ingress document", func() {
		tunnel := readyTunnel(ctx, reconciler, "publication-backfill", "publication-backfill")
		exposure := createExposure(ctx, "publication-backfill", tunnel.Name, "backfill.example.com", false)
		waitForIndexedTunnelExposures(ctx, reconciler, tunnel.Name, exposure)
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		current := fetchTunnel(ctx, tunnel.Name)
		Expect(current.Status.Routes).To(HaveLen(1))
		writtenAt := current.Status.Routes[0].LastWrittenAt
		current.Status.Routes[0].LastAppliedOrigin = nil
		Expect(k8sClient.Status().Update(ctx, current)).To(Succeed())
		calls := fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)

		reconcileTunnel(ctx, reconciler, tunnel.Name)

		current = fetchTunnel(ctx, tunnel.Name)
		Expect(current.Status.Routes[0].LastAppliedOrigin).To(Equal(exposure.Spec.Origin))
		Expect(current.Status.Routes[0].LastWrittenAt).To(Equal(writtenAt))
		Expect(fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)).To(Equal(calls))
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		Expect(fetchTunnel(ctx, tunnel.Name).ResourceVersion).To(Equal(current.ResourceVersion))
	})

	It("withdraws a Gateway API route while a sibling CA rollout is pending", func() {
		const name = "publication-withdrawal"
		tunnel := readyTunnel(ctx, reconciler, name, name)
		wildcard := createExposure(ctx, name+"-wildcard", tunnel.Name, testWildcardHostname, false)
		waitForIndexedTunnelExposures(ctx, reconciler, tunnel.Name, wildcard)
		reconcileTunnel(ctx, reconciler, tunnel.Name)

		native := &cfztv1alpha1.CloudflareExposure{Name: name, Namespace: wildcard.Namespace}
		native.Spec.TunnelRef.Name = tunnel.Name
		native.Spec.Hostname = name + ".example.com"
		native.Spec.SourceRef = &cfztv1alpha1.SourceRef{ApiVersion: origin.HTTPRouteAPIVersion, Kind: origin.GatewayKind, Name: name}
		native.Spec.Origin = &cfztv1alpha1.OriginSpec{RoutingMode: cfztv1alpha1.RoutingModeGateway, Protocol: testProtocolHTTP}
		Expect(k8sClient.Create(ctx, native)).To(Succeed())

		// Seed the accepted ingress and snapshot from before Gateway API
		// became unavailable. This fixture runs without those optional CRDs.
		current := fetchTunnel(ctx, tunnel.Name)
		Expect(current.Status.Routes).To(HaveLen(1))
		previousWildcard := current.Status.Routes[0]
		destination := &cfztv1alpha1.OriginSpec{Protocol: testProtocolHTTP, Host: "gateway.svc", Port: 80}
		nativeRule, err := tunnelconfig.Rule(native.Spec.Hostname, destination, "")
		Expect(err).NotTo(HaveOccurred())
		current.Status.Routes = append(current.Status.Routes, cfztv1alpha1.RouteStatus{
			ExposureUid: native.UID, Namespace: native.Namespace, Name: native.Name, Hostname: native.Spec.Hostname,
			Hash: tunnelconfig.HashRule(nativeRule), LastWrittenAt: metav1.Now(), LastAppliedOrigin: destination,
		})
		previousDocument, err := fakeCF.Configuration(tunnel.Status.TunnelId)
		Expect(err).NotTo(HaveOccurred())
		previousDocument.Ingress = append([]cloudflare.IngressRule{nativeRule}, previousDocument.Ingress...)
		Expect(fakeCF.Configurations().Update(ctx, tunnel.Status.TunnelId, *previousDocument)).To(Succeed())
		current.Status.IngressDocHash, err = tunnelConfigurationHash(*previousDocument)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Status().Update(ctx, current)).To(Succeed())
		calls := fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)

		digest, bundle := testTunnelCABundle()
		const caKey = "trust.pem"
		ca := &corev1.ConfigMap{Name: name, Namespace: wildcard.Namespace, BinaryData: map[string][]byte{caKey: bundle}}
		Expect(k8sClient.Create(ctx, ca)).To(Succeed())
		wildcard.Spec.Origin.Protocol = testHTTPSProtocol
		wildcard.Spec.Origin.TLS = &cfztv1alpha1.OriginTLS{CABundleRef: &cfztv1alpha1.CABundleRef{Name: ca.Name, Key: caKey}}
		Expect(k8sClient.Update(ctx, wildcard)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, reconciler, tunnel.Name, wildcard, native)
		reconcileTunnel(ctx, reconciler, tunnel.Name)

		current = fetchTunnel(ctx, tunnel.Name)
		Expect(projectedTunnelCAs(fetchCATestDaemonSet(ctx, reconciler, tunnel), tunnel)).To(ConsistOf(digest))
		Expect(meta.FindStatusCondition(current.Status.Conditions, ConditionReady).Reason).To(Equal(ReasonWorkloadNotReady))
		Expect(current.Status.PendingIngressDocHash).To(BeEmpty())
		Expect(current.Status.Routes).To(Equal([]cfztv1alpha1.RouteStatus{previousWildcard}))
		Expect(fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)).To(Equal(calls + 1))
		doc, err := fakeCF.Configuration(tunnel.Status.TunnelId)
		Expect(err).NotTo(HaveOccurred())
		Expect(doc.Ingress).To(Equal([]cloudflare.IngressRule{
			{Hostname: native.Spec.Hostname, Service: cloudflare.UnavailableService},
			previousDocument.Ingress[1],
			{Service: tunnelconfig.CatchAllService},
		}))
	})

	It("replays the accepted document after a successful PUT and a status conflict", func() {
		tunnel := readyTunnel(ctx, reconciler, "publication-replay", "publication-replay")
		exposure := createExposure(ctx, "publication-replay", tunnel.Name, "replay.example.com", false)
		waitForIndexedTunnelExposures(ctx, reconciler, tunnel.Name, exposure)
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		before := fetchTunnel(ctx, tunnel.Name)
		docBefore, err := fakeCF.Configuration(tunnel.Status.TunnelId)
		Expect(err).NotTo(HaveOccurred())
		calls := fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)

		originalPort := exposure.Spec.Origin.Port
		exposure.Spec.Origin.Port = originalPort + 1
		Expect(k8sClient.Update(ctx, exposure)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, reconciler, tunnel.Name, exposure)
		reconciler.NewCloudflareClient = publicationTestCloudflareClient(fakeCF, func(ctx context.Context, id string, config cloudflare.TunnelConfiguration) error {
			if err := fakeCF.Configurations().Update(ctx, id, config); err != nil {
				return err
			}
			current := fetchTunnel(ctx, tunnel.Name)
			current.Annotations = map[string]string{"cfzt.reid.ee/test-status-conflict": "true"}
			return k8sClient.Update(ctx, current)
		})

		_, err = reconciler.Reconcile(ctx, reconcile.Request{Name: tunnel.Name})
		Expect(apierrors.IsConflict(err)).To(BeTrue(), "%v", err)
		conflicted := fetchTunnel(ctx, tunnel.Name)
		Expect(conflicted.Status.PendingIngressDocHash).NotTo(BeEmpty())
		ready := meta.FindStatusCondition(conflicted.Status.Conditions, ConditionReady)
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(ReasonIngressWritePending))
		Expect(conflicted.Status.IngressDocHash).To(Equal(before.Status.IngressDocHash))
		Expect(conflicted.Status.Routes).To(Equal(before.Status.Routes))
		Expect(fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)).To(Equal(calls + 1))

		exposure.Spec.Origin.Port = originalPort
		Expect(k8sClient.Update(ctx, exposure)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, reconciler, tunnel.Name, exposure)
		reconciler.NewCloudflareClient = newFakeCloudflareClient(indexedClient, fakeCF)
		reconcileTunnel(ctx, reconciler, tunnel.Name)

		current := fetchTunnel(ctx, tunnel.Name)
		Expect(current.Status.PendingIngressDocHash).To(BeEmpty())
		Expect(meta.FindStatusCondition(current.Status.Conditions, ConditionReady).Status).To(Equal(metav1.ConditionTrue))
		Expect(current.Status.IngressDocHash).To(Equal(before.Status.IngressDocHash))
		doc, err := fakeCF.Configuration(tunnel.Status.TunnelId)
		Expect(err).NotTo(HaveOccurred())
		Expect(doc).To(Equal(docBefore))
		Expect(fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)).To(Equal(calls + 2))
	})

	It("stages both CA versions through a failed PUT and prunes after the successful rollout", func() {
		tunnel := readyTunnel(ctx, reconciler, "publication-ca", "publication-ca")
		oldDigest, oldCA := testTunnelCABundle()
		newDigest, newCA := testTunnelCABundle()
		ca := &corev1.ConfigMap{
			Name: "publication-ca", Namespace: exposureTestNamespace,
			Data: map[string]string{"ca.crt": string(oldCA)},
		}
		Expect(k8sClient.Create(ctx, ca)).To(Succeed())
		exposure := createExposure(ctx, "publication-ca", tunnel.Name, "ca.example.com", false)
		exposure.Spec.Origin.Protocol = testHTTPSProtocol
		exposure.Spec.Origin.TLS = &cfztv1alpha1.OriginTLS{CABundleRef: &cfztv1alpha1.CABundleRef{Name: ca.Name}}
		Expect(k8sClient.Update(ctx, exposure)).To(Succeed())
		waitForIndexedTunnelExposures(ctx, reconciler, tunnel.Name, exposure)

		reconcileTunnel(ctx, reconciler, tunnel.Name)
		Expect(fetchTunnel(ctx, tunnel.Name).Status.Routes).To(BeEmpty())
		ds := fetchCATestDaemonSet(ctx, reconciler, tunnel)
		Expect(projectedTunnelCAs(ds, tunnel)).To(ConsistOf(oldDigest))
		oldPod := createCATestPod(ctx, ds, "old")
		setCATestDaemonSetReady(ctx, ds)
		reconcileTunnel(ctx, reconciler, tunnel.Name)

		applied := fetchTunnel(ctx, tunnel.Name)
		Expect(applied.Status.Routes).To(HaveLen(1))
		Expect(applied.Status.Routes[0].CAHash).To(Equal(oldDigest))
		calls := fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)
		ca.Data["ca.crt"] = string(newCA)
		Expect(k8sClient.Update(ctx, ca)).To(Succeed())
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		Expect(fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)).To(Equal(calls))
		Expect(fetchTunnel(ctx, tunnel.Name).Status.IngressDocHash).To(Equal(applied.Status.IngressDocHash))
		ds = fetchCATestDaemonSet(ctx, reconciler, tunnel)
		Expect(projectedTunnelCAs(ds, tunnel)).To(ConsistOf(oldDigest, newDigest))

		Expect(k8sClient.Delete(ctx, oldPod)).To(Succeed())
		stagedPod := createCATestPod(ctx, ds, "staged")
		setCATestDaemonSetReady(ctx, ds)
		reconciler.NewCloudflareClient = publicationTestCloudflareClient(fakeCF, func(context.Context, string, cloudflare.TunnelConfiguration) error {
			return cloudflare.ErrUnavailable
		})
		_, err := reconciler.Reconcile(ctx, reconcile.Request{Name: tunnel.Name})
		Expect(err).To(MatchError(cloudflare.ErrUnavailable))
		failed := fetchTunnel(ctx, tunnel.Name)
		Expect(failed.Status.PendingIngressDocHash).NotTo(BeEmpty())
		ready := meta.FindStatusCondition(failed.Status.Conditions, ConditionReady)
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(ReasonIngressWritePending))
		Expect(failed.Status.IngressDocHash).To(Equal(applied.Status.IngressDocHash))
		Expect(failed.Status.Routes).To(Equal(applied.Status.Routes))
		checkTunnelCATestReplica(ctx, tunnel, oldDigest, oldCA)
		checkTunnelCATestReplica(ctx, tunnel, newDigest, newCA)
		Expect(projectedTunnelCAs(fetchCATestDaemonSet(ctx, reconciler, tunnel), tunnel)).To(ConsistOf(oldDigest, newDigest))

		reconciler.NewCloudflareClient = newFakeCloudflareClient(indexedClient, fakeCF)
		reconcileTunnel(ctx, reconciler, tunnel.Name)

		current := fetchTunnel(ctx, tunnel.Name)
		Expect(current.Status.PendingIngressDocHash).To(BeEmpty())
		Expect(current.Status.Routes[0].CAHash).To(Equal(newDigest))
		Expect(current.Status.Routes[0].Hash).NotTo(Equal(applied.Status.Routes[0].Hash))
		Expect(fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)).To(Equal(calls + 1))
		doc, err := fakeCF.Configuration(tunnel.Status.TunnelId)
		Expect(err).NotTo(HaveOccurred())
		Expect(doc.Ingress[0].OriginRequest.CAPool).To(Equal(workload.CAMountPath + "/" + newDigest + ".pem"))
		ds = fetchCATestDaemonSet(ctx, reconciler, tunnel)
		Expect(projectedTunnelCAs(ds, tunnel)).To(ConsistOf(newDigest))
		checkTunnelCATestReplica(ctx, tunnel, oldDigest, oldCA)

		Expect(k8sClient.Delete(ctx, stagedPod)).To(Succeed())
		createCATestPod(ctx, ds, "current")
		setCATestDaemonSetReady(ctx, ds)
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		oldKey := types.NamespacedName{Namespace: ds.Namespace, Name: tunnelCAReplicaName(tunnel, oldDigest)}
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, oldKey, &corev1.ConfigMap{}))).To(BeTrue())
		Expect(fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)).To(Equal(calls + 1))

		Expect(k8sClient.Delete(ctx, ca)).To(Succeed())
		reconcileTunnel(ctx, reconciler, tunnel.Name)
		Expect(fetchTunnel(ctx, tunnel.Name).Status.Routes).To(Equal(current.Status.Routes))
		Expect(fakeCF.ConfigurationUpdateCalls(tunnel.Status.TunnelId)).To(Equal(calls + 1))
		checkTunnelCATestReplica(ctx, tunnel, newDigest, newCA)
	})
})

type publicationReadHook struct {
	client.Reader
	before func(client.Object)
}

func (r publicationReadHook) Get(ctx context.Context, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
	r.before(object)
	return r.Reader.Get(ctx, key, object, options...)
}

type unavailableProfileReader struct {
	client.Reader
}

func (r unavailableProfileReader) Get(ctx context.Context, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
	if _, profile := object.(*cfztv1alpha1.CloudflareExposureProfile); profile {
		return apierrors.NewServiceUnavailable("profile read temporarily unavailable")
	}
	return r.Reader.Get(ctx, key, object, options...)
}

func waitForIndexedTunnelExposures(ctx context.Context, reconciler *CloudflareTunnelReconciler, tunnelName string, wanted ...*cfztv1alpha1.CloudflareExposure) {
	Eventually(func(g Gomega) {
		exposures, err := reconciler.referencingExposures(ctx, tunnelName)
		g.Expect(err).NotTo(HaveOccurred())
		versions := make(map[types.UID]string, len(exposures))
		for _, exposure := range exposures {
			versions[exposure.UID] = exposure.ResourceVersion
		}
		for _, exposure := range wanted {
			g.Expect(versions[exposure.UID]).To(Equal(exposure.ResourceVersion))
		}
	}).Should(Succeed())
}

type tunnelPublicationTestClient struct {
	cloudflare.Client
	update tunnelConfigurationUpdateFunc
}

type tunnelConfigurationUpdateFunc func(context.Context, string, cloudflare.TunnelConfiguration) error

func (f tunnelConfigurationUpdateFunc) Update(ctx context.Context, id string, config cloudflare.TunnelConfiguration) error {
	return f(ctx, id, config)
}

func (c tunnelPublicationTestClient) Configurations() cloudflare.Configurations {
	return c.update
}

func publicationTestCloudflareClient(fake *cloudflare.FakeClient, update tunnelConfigurationUpdateFunc) func(context.Context, CredentialsRef) (cloudflare.Client, error) {
	return func(context.Context, CredentialsRef) (cloudflare.Client, error) {
		return tunnelPublicationTestClient{Client: fake, update: update}, nil
	}
}

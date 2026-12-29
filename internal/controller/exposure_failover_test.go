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
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/origin"
	"github.com/andrewreid/cfzt-operator/internal/ownership"
	"github.com/andrewreid/cfzt-operator/internal/tunnelconfig"
)

var _ = Describe("CloudflareExposure failover role gate", func() {
	const (
		namespace = exposureTestNamespace
		siteSelf  = "site-self"
		sitePeer  = "site-peer"
		zoneName  = "example.com"
		zoneID    = "zone-example"
	)

	var (
		ctx              context.Context
		fakeCF           *cloudflare.FakeClient
		tunnelReconciler *CloudflareTunnelReconciler
		exposureRec      *CloudflareExposureReconciler
		exposureRecorder *record.FakeRecorder
		testNow          time.Time
	)

	BeforeEach(func() {
		ctx = context.Background()
		ensureNamespace(ctx, testCredsNamespace)
		ensureNamespace(ctx, namespace)
		fakeCF = cloudflare.NewFake()
		fakeCF.AddZone(zoneID, zoneName)
		exposureRecorder = record.NewFakeRecorder(1024)
		tunnelReconciler = &CloudflareTunnelReconciler{
			Client:              indexedClient,
			Scheme:              indexedClient.Scheme(),
			NewCloudflareClient: newFakeCloudflareClient(indexedClient, fakeCF),
			Recorder:            record.NewFakeRecorder(1024),
		}
		testNow = time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
		fakeCF.SetFailoverClock(func() time.Time { return testNow })
		exposureRec = &CloudflareExposureReconciler{
			Client:              indexedClient,
			Scheme:              indexedClient.Scheme(),
			NewCloudflareClient: newFakeCloudflareClient(indexedClient, fakeCF),
			Recorder:            exposureRecorder,
			SiteID:              siteSelf,
		}
	})

	peerContext := func(exposure *cfztv1alpha1.CloudflareExposure) context.Context {
		scope := exposureScope(exposure, "peer-tunnel")
		scope.UID = "peer-" + scope.UID
		return cloudflare.WithScope(ctx, scope)
	}

	promotePeer := func(exposure *cfztv1alpha1.CloudflareExposure, forceToken string) {
		state, err := fakeCF.Failover().Decide(peerContext(exposure), cloudflare.FailoverInput{
			SiteID: sitePeer, Policy: "Automatic", LeaseSeconds: 60, ForceToken: forceToken,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(state.Owner).To(Equal(sitePeer))
	}

	expirePeer := func(exposure *cfztv1alpha1.CloudflareExposure) {
		promotePeer(exposure, "")
		testNow = testNow.Add(61 * time.Second)
	}

	readLease := func(exposure *cfztv1alpha1.CloudflareExposure) *cloudflare.FailoverState {
		state, err := fakeCF.Failover().Inspect(peerContext(exposure), cloudflare.FailoverInput{SiteID: sitePeer})
		Expect(err).NotTo(HaveOccurred())
		return state
	}

	It("TestFailoverGroupConflict", func() {
		tunnel := readyTunnel(ctx, tunnelReconciler, "fo-grp", "fo-grp")
		a := createFailoverExposure(ctx, "fo-grp-a", tunnel.Name, "fo-grp-a.example.com", "dup-group")
		b := createFailoverExposure(ctx, "fo-grp-b", tunnel.Name, "fo-grp-b.example.com", "dup-group")

		reconcileExposureExpectRequeueAfter30(ctx, exposureRec, a)
		reconcileExposureExpectRequeueAfter30(ctx, exposureRec, b)

		for _, name := range []string{a.Name, b.Name} {
			cur := fetchExposure(ctx, name)
			ready := meta.FindStatusCondition(cur.Status.Conditions, ConditionReady)
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Reason).To(Equal(ReasonFailoverGroupConflict))
		}
		// No lease written for the contended group.
		Expect(readLease(a).Owner).To(BeEmpty())
	})

	It("TestFailoverGroupConflictCrossNamespace", func() {
		// Same group in two different namespaces of one cluster must still
		// conflict — the guard is cluster-wide, not per-namespace. This case
		// would have passed under the previous namespace-scoped bug.
		const otherNamespace = exposureTestNamespace + "-b"
		ensureNamespace(ctx, otherNamespace)
		tunnel := readyTunnel(ctx, tunnelReconciler, "fo-xns", "fo-xns")
		a := createFailoverExposure(ctx, "fo-xns-a", tunnel.Name, "fo-xns-a.example.com", "xns-group")
		b := createFailoverExposureInNamespace(ctx, otherNamespace, "fo-xns-b", tunnel.Name, "fo-xns-b.example.com", "xns-group")

		reconcileExposureExpectRequeueAfter30(ctx, exposureRec, a)
		reconcileExposureExpectRequeueAfter30(ctx, exposureRec, b)

		for _, e := range []*cfztv1alpha1.CloudflareExposure{a, b} {
			cur := &cfztv1alpha1.CloudflareExposure{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: e.Namespace, Name: e.Name}, cur)).To(Succeed())
			ready := meta.FindStatusCondition(cur.Status.Conditions, ConditionReady)
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Reason).To(Equal(ReasonFailoverGroupConflict))
		}
		// No owner was elected for the contended group.
		Expect(readLease(a).Owner).To(BeEmpty())
	})

	It("TestFailoverRequiresDistinctSiteID", func() {
		exposureRec.SiteID = ""
		tunnel := readyTunnel(ctx, tunnelReconciler, "fo-defsite", "fo-defsite")
		exposure := createFailoverExposure(ctx, "fo-defsite-app", tunnel.Name, "fo-defsite.example.com", "fo-defsite-grp")

		reconcileExposureExpectRequeueAfter30(ctx, exposureRec, exposure)

		cur := fetchExposure(ctx, exposure.Name)
		ready := meta.FindStatusCondition(cur.Status.Conditions, ConditionReady)
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(ReasonFailoverRequiresDistinctSiteID))
		Expect(readLease(exposure).Owner).To(BeEmpty())
	})

	It("keeps peer DNS and the lease while the desired HTTPS route is invalid or unpublished", func() {
		tunnel := readyTunnel(ctx, tunnelReconciler, "fo-origin-tls", "fo-origin-tls")
		exposure := createFailoverExposure(ctx, "fo-origin-tls", tunnel.Name, "fo-origin-tls.example.com", "fo-origin-tls-grp")
		peerRecord, err := fakeCF.DNSRecords().Create(ctx, cloudflare.DNSRecordInput{
			ZoneID:  zoneID,
			Name:    exposure.Spec.Hostname,
			Type:    testCNAMERecordType,
			Content: "peer-tunnel.cfargotunnel.com",
			Proxied: true,
			Comment: exposureOwner(exposure).Comment(),
		})
		Expect(err).NotTo(HaveOccurred())
		promotePeer(exposure, "")
		reconcileTunnel(ctx, tunnelReconciler, tunnel.Name)
		reconcileExposure(ctx, exposureRec, exposure)
		current := fetchExposure(ctx, exposure.Name)
		ready := meta.FindStatusCondition(current.Status.Conditions, ConditionReady)
		Expect(ready.Status).To(Equal(metav1.ConditionTrue))
		Expect(ready.Reason).To(Equal(ReasonStandby))
		oldRouteHash := current.Status.Cloudflare.PublicHostnameRouteHash
		Expect(oldRouteHash).NotTo(BeEmpty())

		const caName = "fo-origin-ca"
		current.Spec.Origin.Protocol = testHTTPSProtocol
		current.Spec.Origin.TLS = &cfztv1alpha1.OriginTLS{
			ServerName:  "origin.example.com",
			CABundleRef: &cfztv1alpha1.CABundleRef{Name: caName},
		}
		current.Annotations = map[string]string{annotationForcePromote: "promote-with-tls"}
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		dnsWrites := fakeCF.DNSWriteCalls()

		assertBlocked := func(reason, message string) {
			GinkgoHelper()
			reconcileExposureExpectRequeueAfter30(ctx, exposureRec, exposure)
			refreshed := fetchExposure(ctx, exposure.Name)
			condition := meta.FindStatusCondition(refreshed.Status.Conditions, ConditionReady)
			Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			Expect(condition.Reason).To(Equal(reason))
			Expect(condition.Message).To(ContainSubstring(message))
			Expect(readLease(exposure).Owner).To(Equal(sitePeer))
			Expect(fakeCF.DNSWriteCalls()).To(Equal(dnsWrites))
		}

		assertBlocked(ReasonOriginInvalid, caName)
		expectRecordedEvent(exposureRecorder, EventOriginInvalid)
		cm := &corev1.ConfigMap{Name: caName, Namespace: exposure.Namespace, Data: map[string]string{"ca.crt": "invalid PEM"}}
		Expect(k8sClient.Create(ctx, cm)).To(Succeed())
		assertBlocked(ReasonOriginInvalid, "PEM")

		_, bundle := testTunnelCABundle()
		cm.Data["ca.crt"] = string(bundle)
		Expect(k8sClient.Update(ctx, cm)).To(Succeed())
		assertBlocked(ReasonTunnelNotReady, waitingForIngressRoute)
		Expect(fetchTunnel(ctx, tunnel.Name).Status.Routes[0].Hash).To(Equal(oldRouteHash))

		// Record the accepted route directly to isolate exposure gating from
		// the CA distribution and connector rollout exercised in tunnel tests.
		caHash, _, err := origin.ResolveCA(ctx, k8sClient, current)
		Expect(err).NotTo(HaveOccurred())
		rule, err := tunnelconfig.Rule(current.Spec.Hostname, current.Spec.Origin, caHash)
		Expect(err).NotTo(HaveOccurred())
		published := fetchTunnel(ctx, tunnel.Name)
		published.Status.Routes[0].Hash = tunnelconfig.HashRule(rule)
		published.Status.PendingIngressDocHash = "pending-write"
		Expect(k8sClient.Status().Update(ctx, published)).To(Succeed())
		assertBlocked(ReasonTunnelNotReady, "confirm the ingress configuration")

		published.Status.PendingIngressDocHash = ""
		Expect(k8sClient.Status().Update(ctx, published)).To(Succeed())
		reconcileExposure(ctx, exposureRec, exposure)
		current = fetchExposure(ctx, exposure.Name)
		Expect(current.Status.Failover.Role).To(Equal(rolePrimary))
		Expect(current.Status.Cloudflare.PublicHostnameRouteHash).To(Equal(tunnelconfig.HashRule(rule)))
		Expect(meta.FindStatusCondition(current.Status.Conditions, ConditionReady).Status).To(Equal(metav1.ConditionTrue))
		Expect(fakeCF.DNSWriteCalls()).To(Equal(dnsWrites + 1))
		records, err := fakeCF.DNSRecords().List(ctx, zoneID, exposure.Spec.Hostname, testCNAMERecordType)
		Expect(err).NotTo(HaveOccurred())
		Expect(records).To(HaveLen(1))
		Expect(records[0].ID).To(Equal(peerRecord.ID))
		Expect(records[0].Content).To(Equal(tunnel.Status.TunnelId + ".cfargotunnel.com"))
	})

	It("renews at the coordinator's half-life and holds the same epoch", func() {
		tunnel := readyTunnel(ctx, tunnelReconciler, "fo-renew", "fo-renew")
		exposure := createFailoverExposure(ctx, "fo-renew-app", tunnel.Name, "fo-renew.example.com", "fo-renew-grp")
		reconcileExposure(ctx, exposureRec, exposure)
		first := readLease(exposure)
		Expect(first.Owner).To(Equal(siteSelf))
		Expect(first.Generation).To(BeNumerically(">", 0))

		testNow = testNow.Add(29 * time.Second)
		reconcileExposure(ctx, exposureRec, exposure)
		Expect(readLease(exposure).RenewedAt).To(Equal(first.RenewedAt))

		testNow = testNow.Add(time.Second)
		reconcileExposure(ctx, exposureRec, exposure)
		renewed := readLease(exposure)
		Expect(renewed.RenewedAt).To(Equal(testNow.Unix()))
		Expect(renewed.Generation).To(Equal(first.Generation))
	})

	It("observes a forced peer takeover before renewal when annotations change", func() {
		const refreshAnnotation = "example.com/refresh-lease"
		const decideCall = "Failover.DecideV2"
		calls := budgetOperationCounts{}
		endpoint := budgetCoordinator{Client: fakeCF, backend: fakeCF, calls: calls}
		exposureRec.NewCloudflareClient = func(context.Context, CredentialsRef) (cloudflare.Client, error) {
			return endpoint, nil
		}
		exposureRec.geoClock = func() time.Time { return testNow }
		tunnel := readyTunnel(ctx, tunnelReconciler, "fo-refresh", "fo-refresh")
		exposure := createFailoverExposure(ctx, "fo-refresh", tunnel.Name, "fo-refresh.example.com", "fo-refresh-grp")
		reconcileTunnel(ctx, tunnelReconciler, tunnel.Name)
		reconcileExposure(ctx, exposureRec, exposure)
		Expect(fetchExposure(ctx, exposure.Name).Status.Failover.Role).To(Equal(rolePrimary))

		forceShortPeerLease := func(token string) {
			GinkgoHelper()
			testNow = testNow.Add(time.Second)
			peer, err := fakeCF.Failover().Decide(peerContext(exposure), cloudflare.FailoverInput{
				SiteID: sitePeer, Policy: "Automatic", LeaseSeconds: 30, ForceToken: token,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(peer.Action).To(Equal(cloudflare.FailoverAcquire))
			Expect(peer.Owner).To(Equal(sitePeer))
		}
		forceShortPeerLease("automatic-takeover")
		before := calls.total()
		reconcileExposure(ctx, exposureRec, exposure)
		Expect(calls.total()).To(Equal(before))
		Expect(fetchExposure(ctx, exposure.Name).Status.Failover.Role).To(Equal(rolePrimary))

		// Add, change, and remove an annotation without changing the generation.
		for _, annotations := range []map[string]string{
			{refreshAnnotation: "first"}, {refreshAnnotation: "second"}, nil,
		} {
			current := fetchExposure(ctx, exposure.Name)
			current.Annotations = annotations
			Expect(k8sClient.Update(ctx, current)).To(Succeed())
			Expect(current.Generation).To(Equal(exposure.Generation))
			decisions := calls[decideCall]
			reconcileExposure(ctx, exposureRec, exposure)
			Expect(calls[decideCall]).To(Equal(decisions + 1))
			status := fetchExposure(ctx, exposure.Name).Status.Failover
			Expect(status.Role).To(Equal(roleStandby))
			Expect(status.LeaseOwner).To(Equal(sitePeer))
			before = calls.total()
			reconcileExposure(ctx, exposureRec, exposure)
			Expect(calls.total()).To(Equal(before))
		}

		testNow = testNow.Add(30 * time.Second)
		reconcileExposure(ctx, exposureRec, exposure)
		current := fetchExposure(ctx, exposure.Name)
		Expect(current.Status.Failover.Role).To(Equal(rolePrimary))
		current.Spec.Failover.PromotionPolicy = cfztv1alpha1.PromotionManual
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		reconcileExposure(ctx, exposureRec, exposure)

		forceShortPeerLease("manual-takeover")
		current = fetchExposure(ctx, exposure.Name)
		current.Annotations = map[string]string{refreshAnnotation: "manual-peer-observation"}
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		reconcileExposure(ctx, exposureRec, exposure)
		Expect(fetchExposure(ctx, exposure.Name).Status.Failover.Role).To(Equal(roleStandby))
		Expect(readLease(exposure).Owner).To(Equal(sitePeer))

		testNow = testNow.Add(30 * time.Second)
		reconcileExposure(ctx, exposureRec, exposure)
		current = fetchExposure(ctx, exposure.Name)
		Expect(meta.FindStatusCondition(current.Status.Conditions, ConditionReady).Reason).To(Equal(ReasonAwaitingPromotion))
		current.Annotations[annotationForcePromote] = "manual-recovery"
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		reconcileExposure(ctx, exposureRec, exposure)
		Expect(fetchExposure(ctx, exposure.Name).Status.Failover.Role).To(Equal(rolePrimary))
		Expect(readLease(exposure).Owner).To(Equal(siteSelf))
	})

	It("renews a live primary lease during an ingress rollout without republishing or reacquiring", func() {
		tunnel := readyTunnel(ctx, tunnelReconciler, "fo-origin-renew", "fo-origin-renew")
		exposure := createFailoverExposure(ctx, "fo-origin-renew", tunnel.Name, "fo-origin-renew.example.com", "fo-origin-renew-grp")
		reconcileTunnel(ctx, tunnelReconciler, tunnel.Name)
		reconcileExposure(ctx, exposureRec, exposure)
		first := readLease(exposure)
		Expect(first.Owner).To(Equal(siteSelf))
		dnsWrites := fakeCF.DNSWriteCalls()

		current := fetchExposure(ctx, exposure.Name)
		current.Spec.Origin.Protocol = testHTTPSProtocol
		current.Spec.Access.Enabled = true
		current.Spec.Access.Applications = defaultAccessApplications(current.Spec.Hostname)
		current.Annotations = map[string]string{annotationForcePromote: "after-ingress-rollout"}
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		testNow = testNow.Add(30 * time.Second)
		reconcileExposure(ctx, exposureRec, exposure)

		renewed := readLease(exposure)
		Expect(renewed.Owner).To(Equal(siteSelf))
		Expect(renewed.Generation).To(Equal(first.Generation))
		Expect(renewed.RenewedAt).To(Equal(testNow.Unix()))
		current = fetchExposure(ctx, exposure.Name)
		Expect(current.Status.Failover.Role).To(Equal(rolePrimary))
		Expect(current.Status.Failover.LastForcePromoteToken).To(BeEmpty())
		condition := meta.FindStatusCondition(current.Status.Conditions, ConditionReady)
		Expect(condition.Status).To(Equal(metav1.ConditionFalse))
		Expect(condition.Reason).To(Equal(ReasonTunnelNotReady))
		expectRecordedEvent(exposureRecorder, EventLeaseRenewed)

		published := fetchTunnel(ctx, tunnel.Name)
		published.Status.PendingIngressDocHash = published.Status.IngressDocHash
		Expect(k8sClient.Status().Update(ctx, published)).To(Succeed())
		testNow = testNow.Add(61 * time.Second)
		reconcileExposure(ctx, exposureRec, exposure)
		stillExpired := readLease(exposure)
		Expect(stillExpired.Generation).To(Equal(renewed.Generation))
		Expect(stillExpired.ExpiresAt).To(Equal(renewed.ExpiresAt))
		Expect(fetchExposure(ctx, exposure.Name).Status.Failover.Role).To(Equal(roleUnknown))

		promotePeer(exposure, "")
		reconcileExposure(ctx, exposureRec, exposure)
		Expect(readLease(exposure).Owner).To(Equal(sitePeer))
		current = fetchExposure(ctx, exposure.Name)
		Expect(current.Status.Failover.Role).To(Equal(roleStandby))
		Expect(current.Status.Failover.LeaseOwner).To(Equal(sitePeer))
		Expect(current.Status.Failover.LastForcePromoteToken).To(BeEmpty())
		Expect(meta.FindStatusCondition(current.Status.Conditions, ConditionReady).Status).To(Equal(metav1.ConditionFalse))
		Expect(fakeCF.DNSWriteCalls()).To(Equal(dnsWrites))
		apps, err := fakeCF.AccessApplications().List(ctx, exposure.Spec.Hostname)
		Expect(err).NotTo(HaveOccurred())
		Expect(apps).To(BeEmpty())
	})

	It("TestFailoverDeleteRequiresLiveOwnership", func() {
		tunnel := readyTunnel(ctx, tunnelReconciler, "fo-del", "fo-del")
		exposure := createFailoverExposure(ctx, "fo-del-app", tunnel.Name, "fo-del.example.com", "fo-del-grp")
		expirePeer(exposure)

		// This site auto-promotes and writes the shared CNAME.
		reconcileExposure(ctx, exposureRec, exposure)
		Expect(fetchExposure(ctx, exposure.Name).Status.Failover.Role).To(Equal(rolePrimary))
		cnames, err := fakeCF.DNSRecords().List(ctx, zoneID, "fo-del.example.com", "CNAME")
		Expect(err).NotTo(HaveOccurred())
		Expect(cnames).To(HaveLen(1))

		// A peer then takes over with a force token. This
		// site's status still says Primary (stale).
		promotePeer(exposure, "peer-force")

		// Delete this CR: it must NOT remove the shared CNAME the peer now owns.
		current := fetchExposure(ctx, exposure.Name)
		Expect(k8sClient.Delete(ctx, current)).To(Succeed())
		reconcileExposure(ctx, exposureRec, current)

		cnamesAfter, err := fakeCF.DNSRecords().List(ctx, zoneID, "fo-del.example.com", "CNAME")
		Expect(err).NotTo(HaveOccurred())
		Expect(cnamesAfter).To(HaveLen(1), "stale-primary delete must not tear down the peer's shared CNAME")
		// Peer's lease is untouched.
		lease := readLease(exposure)
		Expect(lease.Owner).To(Equal(sitePeer))
		// Finalizer removed (CR can be garbage-collected).
		err = k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: exposure.Name}, &cfztv1alpha1.CloudflareExposure{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	It("fences a finalizer when a peer takes over after inspection", func() {
		tunnel := readyTunnel(ctx, tunnelReconciler, "fo-fenced-delete", "fo-fenced-delete")
		exposure := createFailoverExposure(ctx, "fo-fenced-delete", tunnel.Name, "fo-fenced-delete.example.com", "fo-fenced-delete-grp")
		reconcileExposure(ctx, exposureRec, exposure)
		before := readLease(exposure)
		Expect(before.Owner).To(Equal(siteSelf))

		cfClient := &exposureClientWithDNSDelete{
			Client: fakeCF,
			beforeDelete: func() {
				promotePeer(exposure, "peer-force")
			},
		}
		exposureRec.NewCloudflareClient = func(context.Context, CredentialsRef) (cloudflare.Client, error) {
			return cfClient, nil
		}
		Expect(k8sClient.Delete(ctx, fetchExposure(ctx, exposure.Name))).To(Succeed())
		_, err := exposureRec.Reconcile(ctx, reconcile.Request{Namespace: namespace, Name: exposure.Name})
		Expect(err).To(MatchError(cloudflare.ErrConflict))
		peer := readLease(exposure)
		Expect(peer.Owner).To(Equal(sitePeer))
		Expect(peer.Generation).To(BeNumerically(">", before.Generation))

		reconcileExposure(ctx, exposureRec, exposure)
		records, err := fakeCF.DNSRecords().List(ctx, zoneID, exposure.Spec.Hostname, "CNAME")
		Expect(err).NotTo(HaveOccurred())
		Expect(records).To(HaveLen(1))
		Expect(readLease(exposure)).To(Equal(peer))
	})

	It("cleans up the expired last owner's records before releasing its epoch", func() {
		tunnel := readyTunnel(ctx, tunnelReconciler, "fo-expired-delete", "fo-expired-delete")
		exposure := createFailoverExposure(ctx, "fo-expired-delete", tunnel.Name, "fo-expired-delete.example.com", "fo-expired-delete-grp")
		reconcileExposure(ctx, exposureRec, exposure)
		before := readLease(exposure)
		Expect(before.Owner).To(Equal(siteSelf))

		// Simulate an upstream write that committed before status was persisted.
		current := fetchExposure(ctx, exposure.Name)
		current.Status.Cloudflare.DnsRecordId = ""
		Expect(k8sClient.Status().Update(ctx, current)).To(Succeed())
		testNow = testNow.Add(61 * time.Second)
		Expect(k8sClient.Delete(ctx, current)).To(Succeed())
		reconcileExposure(ctx, exposureRec, current)

		records, err := fakeCF.DNSRecords().List(ctx, zoneID, exposure.Spec.Hostname, "CNAME")
		Expect(err).NotTo(HaveOccurred())
		Expect(records).To(BeEmpty())
		released := readLease(exposure)
		Expect(released.Action).To(Equal(cloudflare.FailoverReleased))
		Expect(released.Generation).To(Equal(before.Generation))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: exposure.Name}, &cfztv1alpha1.CloudflareExposure{}))).To(BeTrue())
	})

	It("TestFailoverDNSManagedRequired", func() {
		tunnel := readyTunnel(ctx, tunnelReconciler, "fo-nodns", "fo-nodns")
		tunnel.Spec.Dns.Manage = false
		Expect(k8sClient.Update(ctx, tunnel)).To(Succeed())
		exposure := createFailoverExposure(ctx, "fo-nodns-app", tunnel.Name, "fo-nodns.example.com", "fo-nodns-grp")

		reconcileExposure(ctx, exposureRec, exposure)

		current := fetchExposure(ctx, exposure.Name)
		ready := meta.FindStatusCondition(current.Status.Conditions, ConditionReady)
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(ReasonFailoverRequiresManagedDNS))
		// No lease written.
		Expect(readLease(exposure).Owner).To(BeEmpty())
	})

	It("TestFailoverAutoPromoteOnExpiry", func() {
		tunnel := readyTunnel(ctx, tunnelReconciler, "fo-promote", "fo-promote")
		cfTunnel := fetchTunnel(ctx, tunnel.Name)
		exposure := createFailoverExposure(ctx, "fo-promote-app", tunnel.Name, "fo-promote.example.com", "fo-promote-grp")
		// Peer holds an already-expired lease.
		expirePeer(exposure)

		reconcileExposure(ctx, exposureRec, exposure)

		current := fetchExposure(ctx, exposure.Name)
		Expect(current.Status.Failover.Role).To(Equal(rolePrimary))
		Expect(current.Status.Failover.LeaseOwner).To(Equal(siteSelf))
		Expect(current.Status.Failover.LeaseExpiresAt).NotTo(BeNil())
		// Lease record now owned by this site, pointing at this tunnel.
		lease := readLease(exposure)
		Expect(lease.Owner).To(Equal(siteSelf))
		Expect(lease.TunnelID).To(Equal(cfTunnel.Status.TunnelId))
		// Public CNAME flips to this site's tunnel.
		records, err := fakeCF.DNSRecords().List(ctx, zoneID, "fo-promote.example.com", "CNAME")
		Expect(err).NotTo(HaveOccurred())
		Expect(records).To(HaveLen(1))
		Expect(records[0].Content).To(Equal(cfTunnel.Status.TunnelId + ".cfargotunnel.com"))
		// Events are asserted in emission order — expectRecordedEvent drains
		// the channel as it searches.
		expectRecordedEvent(exposureRecorder, EventLeaseAcquired)
		expectRecordedEvent(exposureRecorder, EventPromotedToPrimary)
	})

	It("TestFailoverPrimaryAdoptsPeerGroupCNAME", func() {
		// A peer (other site) previously created the shared, group-owned CNAME.
		// When this site promotes it must UPDATE that record to its own tunnel —
		// the mutation guard accepts the group ID from the other site — not
		// create a duplicate or trip HostnameConflict.
		tunnel := readyTunnel(ctx, tunnelReconciler, "fo-adopt", "fo-adopt")
		cfTunnel := fetchTunnel(ctx, tunnel.Name)
		exposure := createFailoverExposure(ctx, "fo-adopt-app", tunnel.Name, "fo-adopt.example.com", "fo-adopt-grp")
		_, err := fakeCF.DNSRecords().Create(ctx, cloudflare.DNSRecordInput{
			ZoneID:  zoneID,
			Name:    "fo-adopt.example.com",
			Type:    testCNAMERecordType,
			Content: "peer-tunnel.cfargotunnel.com",
			Proxied: true,
			Comment: ownership.FromFailoverGroup("fo-adopt-grp").Comment(),
		})
		Expect(err).NotTo(HaveOccurred())
		expirePeer(exposure)

		reconcileExposure(ctx, exposureRec, exposure)

		Expect(fetchExposure(ctx, exposure.Name).Status.Failover.Role).To(Equal(rolePrimary))
		records, err := fakeCF.DNSRecords().List(ctx, zoneID, "fo-adopt.example.com", "CNAME")
		Expect(err).NotTo(HaveOccurred())
		Expect(records).To(HaveLen(1), "must adopt the peer's group-owned CNAME, not duplicate it")
		Expect(records[0].Content).To(Equal(cfTunnel.Status.TunnelId + ".cfargotunnel.com"))
	})

	It("TestFailoverPrimaryWritesFullAccessSetAndStandbyWritesNone", func() {
		tunnel := readyTunnel(ctx, tunnelReconciler, "fo-access", "fo-access")
		exposure := createFailoverExposure(ctx, "fo-access-app", tunnel.Name, "fo-access.example.com", "fo-access-grp")
		exposure.Spec.Access.Enabled = true
		exposure.Spec.Access.Applications = []cfztv1alpha1.AccessApplicationTarget{
			{
				Name:    testRootName,
				Domains: []cfztv1alpha1.AccessApplicationDomain{cfztv1alpha1.AccessApplicationDomain("fo-access.example.com")},
				Policies: []cfztv1alpha1.AccessApplicationPolicyBinding{{
					PolicyRef: cfztv1alpha1.AccessPolicyRef{UUID: testUUID1},
				}},
			},
			{
				Name: testAdminName,
				Domains: []cfztv1alpha1.AccessApplicationDomain{
					cfztv1alpha1.AccessApplicationDomain("fo-access.example.com/admin"),
				},
				Policies: []cfztv1alpha1.AccessApplicationPolicyBinding{{
					PolicyRef: cfztv1alpha1.AccessPolicyRef{UUID: testUUID1},
				}},
			},
		}
		Expect(k8sClient.Update(ctx, exposure)).To(Succeed())
		expirePeer(exposure)

		reconcileExposure(ctx, exposureRec, exposure)

		current := fetchExposure(ctx, exposure.Name)
		Expect(current.Status.Failover.Role).To(Equal(rolePrimary))
		Expect(current.Status.Cloudflare.AccessApplications).To(HaveLen(2))
		apps, err := fakeCF.AccessApplications().List(ctx, exposure.Spec.Hostname)
		Expect(err).NotTo(HaveOccurred())
		Expect(apps).To(HaveLen(2))

		// Transfer authority to the peer's separately bound tunnel, then run
		// the local reconciler with its unchanged site identity.
		promotePeer(exposure, "access-test-takeover")
		reconcileExposure(ctx, exposureRec, current)

		refreshed := fetchExposure(ctx, exposure.Name)
		Expect(refreshed.Status.Failover.Role).To(Equal(roleStandby))
		appsAfter, err := fakeCF.AccessApplications().List(ctx, exposure.Spec.Hostname)
		Expect(err).NotTo(HaveOccurred())
		Expect(appsAfter).To(HaveLen(2))
	})

	It("TestFailoverPrimaryDeletesRemovedGroupOwnedAppWithoutLocalStatus", func() {
		tunnel := readyTunnel(ctx, tunnelReconciler, "fo-remove-app", "fo-remove-app")
		exposure := createFailoverExposure(ctx, "fo-remove-app", tunnel.Name, "fo-remove-app.example.com", "fo-remove-app-grp")
		exposure.Spec.Access.Enabled = true
		exposure.Spec.Access.Applications = []cfztv1alpha1.AccessApplicationTarget{
			{
				Name:    testRootName,
				Domains: []cfztv1alpha1.AccessApplicationDomain{cfztv1alpha1.AccessApplicationDomain("fo-remove-app.example.com")},
				Policies: []cfztv1alpha1.AccessApplicationPolicyBinding{{
					PolicyRef: cfztv1alpha1.AccessPolicyRef{UUID: testUUID1},
				}},
			},
			{
				Name: testAdminName,
				Domains: []cfztv1alpha1.AccessApplicationDomain{
					cfztv1alpha1.AccessApplicationDomain("fo-remove-app.example.com/admin"),
				},
				Policies: []cfztv1alpha1.AccessApplicationPolicyBinding{{
					PolicyRef: cfztv1alpha1.AccessPolicyRef{UUID: testUUID1},
				}},
			},
		}
		Expect(k8sClient.Update(ctx, exposure)).To(Succeed())
		expirePeer(exposure)

		reconcileExposure(ctx, exposureRec, exposure)

		current := fetchExposure(ctx, exposure.Name)
		Expect(current.Status.Failover.Role).To(Equal(rolePrimary))
		apps, err := fakeCF.AccessApplications().List(ctx, exposure.Spec.Hostname)
		Expect(err).NotTo(HaveOccurred())
		Expect(apps).To(HaveLen(2))

		current.Status.Cloudflare.AccessApplications = nil
		Expect(k8sClient.Status().Update(ctx, current)).To(Succeed())
		current.Spec.Access.Applications = current.Spec.Access.Applications[:1]
		Expect(k8sClient.Update(ctx, current)).To(Succeed())

		reconcileExposure(ctx, exposureRec, current)

		refreshed := fetchExposure(ctx, exposure.Name)
		Expect(refreshed.Status.Cloudflare.AccessApplications).To(HaveLen(1))
		Expect(refreshed.Status.Cloudflare.AccessApplications[0].Name).To(Equal(testRootName))
		appsAfter, err := fakeCF.AccessApplications().List(ctx, exposure.Spec.Hostname)
		Expect(err).NotTo(HaveOccurred())
		Expect(appsAfter).To(HaveLen(1))
		Expect(appsAfter[0].Name).To(Equal("fo-remove-app-root-cfzt"))
	})

	It("TestFailoverReturnedPrimaryStandsDown", func() {
		tunnel := readyTunnel(ctx, tunnelReconciler, "fo-return", "fo-return")
		exposure := createFailoverExposure(ctx, "fo-return-app", tunnel.Name, "fo-return.example.com", "fo-return-grp")
		// This CR's persisted status says it was Primary, but a peer now holds
		// a live lease — the returning primary must stand down.
		current := fetchExposure(ctx, exposure.Name)
		current.Status.Failover = cfztv1alpha1.ExposureFailoverStatus{Role: rolePrimary, SiteID: siteSelf}
		Expect(k8sClient.Status().Update(ctx, current)).To(Succeed())
		promotePeer(exposure, "")

		reconcileExposure(ctx, exposureRec, current)

		refreshed := fetchExposure(ctx, exposure.Name)
		Expect(refreshed.Status.Failover.Role).To(Equal(roleStandby))
		Expect(refreshed.Status.Failover.LeaseOwner).To(Equal(sitePeer))
		// Performed no Cloudflare writes for the shared hostname.
		records, err := fakeCF.DNSRecords().List(ctx, zoneID, "fo-return.example.com", "CNAME")
		Expect(err).NotTo(HaveOccurred())
		Expect(records).To(BeEmpty())
		// Peer's lease is untouched.
		lease := readLease(exposure)
		Expect(lease.Owner).To(Equal(sitePeer))
		expectRecordedEvent(exposureRecorder, EventDemotedToStandby)
	})

	It("TestFailoverForcePromoteAnnotation", func() {
		tunnel := readyTunnel(ctx, tunnelReconciler, "fo-force", "fo-force")
		cfTunnel := fetchTunnel(ctx, tunnel.Name)
		exposure := createFailoverExposure(ctx, "fo-force-app", tunnel.Name, "fo-force.example.com", "fo-force-grp")
		// Peer holds a LIVE lease; only force-promote can override it.
		promotePeer(exposure, "")
		current := fetchExposure(ctx, exposure.Name)
		current.Annotations = map[string]string{annotationForcePromote: "token-1"}
		Expect(k8sClient.Update(ctx, current)).To(Succeed())

		reconcileExposure(ctx, exposureRec, current)

		refreshed := fetchExposure(ctx, exposure.Name)
		Expect(refreshed.Status.Failover.Role).To(Equal(rolePrimary))
		// Token recorded in status; annotation is NOT mutated (GitOps-safe).
		Expect(refreshed.Annotations).To(HaveKeyWithValue(annotationForcePromote, "token-1"))
		Expect(refreshed.Status.Failover.LastForcePromoteToken).To(Equal("token-1"))
		lease := readLease(exposure)
		Expect(lease.Owner).To(Equal(siteSelf))
		Expect(lease.TunnelID).To(Equal(cfTunnel.Status.TunnelId))
		expectRecordedEvent(exposureRecorder, EventForcePromoted)

		// Replay guard: a peer re-takes the lease, the same token is re-applied
		// after status is cleared. The coordinator still deduplicates the token.
		promotePeer(exposure, "peer-force")
		refreshed.Status.Failover.LastForcePromoteToken = ""
		Expect(k8sClient.Status().Update(ctx, refreshed)).To(Succeed())
		reconcileExposure(ctx, exposureRec, refreshed)
		Expect(fetchExposure(ctx, exposure.Name).Status.Failover.Role).To(Equal(roleStandby))
		leaseAfter := readLease(exposure)
		Expect(leaseAfter.Owner).To(Equal(sitePeer))
	})

	It("ignores a force token honored before the coordinator migration", func() {
		tunnel := readyTunnel(ctx, tunnelReconciler, "fo-old-force", "fo-old-force")
		exposure := createFailoverExposure(ctx, "fo-old-force", tunnel.Name, "fo-old-force.example.com", "fo-old-force-grp")
		current := fetchExposure(ctx, exposure.Name)
		current.Annotations = map[string]string{annotationForcePromote: "previously-honored"}
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		current.Status.Failover.LastForcePromoteToken = "previously-honored"
		Expect(k8sClient.Status().Update(ctx, current)).To(Succeed())
		promotePeer(exposure, "")

		reconcileExposure(ctx, exposureRec, current)
		refreshed := fetchExposure(ctx, exposure.Name)
		Expect(refreshed.Status.Failover.Role).To(Equal(roleStandby))
		Expect(readLease(exposure).Owner).To(Equal(sitePeer))
	})
	It("TestFailoverManualPolicyWaitsOnExpiredPeer", func() {
		tunnel := readyTunnel(ctx, tunnelReconciler, "fo-manual", "fo-manual")
		exposure := createFailoverExposure(ctx, "fo-manual-app", tunnel.Name, "fo-manual.example.com", "fo-manual-grp")
		current := fetchExposure(ctx, exposure.Name)
		current.Spec.Failover.PromotionPolicy = cfztv1alpha1.PromotionManual
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		// Peer holds an already-expired lease — Automatic policy would acquire,
		// Manual policy must NOT.
		expirePeer(exposure)

		reconcileExposure(ctx, exposureRec, fetchExposure(ctx, exposure.Name))

		refreshed := fetchExposure(ctx, exposure.Name)
		Expect(refreshed.Status.Failover.Role).To(Equal(roleStandby))
		ready := meta.FindStatusCondition(refreshed.Status.Conditions, ConditionReady)
		// Ready=False: no peer is serving and this site will not auto-promote.
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(ReasonAwaitingPromotion))
		// No public CNAME written — the cold app is not served.
		records, err := fakeCF.DNSRecords().List(ctx, zoneID, "fo-manual.example.com", "CNAME")
		Expect(err).NotTo(HaveOccurred())
		Expect(records).To(BeEmpty())
		// Peer's (expired) lease is left untouched — not stolen.
		lease := readLease(exposure)
		Expect(lease.Owner).To(Equal(sitePeer))
		expectRecordedEvent(exposureRecorder, EventAwaitingManualPromotion)
	})

	It("TestFailoverManualPolicyWaitsOnAbsentLease", func() {
		// Day-1 cold start: no lease exists yet. Manual policy must NOT
		// auto-elect a first Primary; it stays Standby/AwaitingPromotion and
		// writes nothing until a force-promote token arrives.
		tunnel := readyTunnel(ctx, tunnelReconciler, "fo-manual-absent", "fo-manual-absent")
		cfTunnel := fetchTunnel(ctx, tunnel.Name)
		exposure := createFailoverExposure(ctx, "fo-manual-absent-app", tunnel.Name, "fo-manual-absent.example.com", "fo-manual-absent-grp")
		current := fetchExposure(ctx, exposure.Name)
		current.Spec.Failover.PromotionPolicy = cfztv1alpha1.PromotionManual
		Expect(k8sClient.Update(ctx, current)).To(Succeed())

		reconcileExposure(ctx, exposureRec, fetchExposure(ctx, exposure.Name))

		refreshed := fetchExposure(ctx, exposure.Name)
		Expect(refreshed.Status.Failover.Role).To(Equal(roleStandby))
		ready := meta.FindStatusCondition(refreshed.Status.Conditions, ConditionReady)
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(ReasonAwaitingPromotion))
		// No lease created, no CNAME written.
		Expect(readLease(exposure).Owner).To(BeEmpty())
		records, err := fakeCF.DNSRecords().List(ctx, zoneID, "fo-manual-absent.example.com", "CNAME")
		Expect(err).NotTo(HaveOccurred())
		Expect(records).To(BeEmpty())
		expectRecordedEvent(exposureRecorder, EventAwaitingManualPromotion)

		// Force-promote token elects the first Primary: lease created + CNAME.
		current = fetchExposure(ctx, exposure.Name)
		current.Annotations = map[string]string{annotationForcePromote: "elect-1"}
		Expect(k8sClient.Update(ctx, current)).To(Succeed())

		reconcileExposure(ctx, exposureRec, fetchExposure(ctx, exposure.Name))

		promoted := fetchExposure(ctx, exposure.Name)
		Expect(promoted.Status.Failover.Role).To(Equal(rolePrimary))
		lease := readLease(exposure)
		Expect(lease.Owner).To(Equal(siteSelf))
		cnames, err := fakeCF.DNSRecords().List(ctx, zoneID, "fo-manual-absent.example.com", "CNAME")
		Expect(err).NotTo(HaveOccurred())
		Expect(cnames).To(HaveLen(1))
		Expect(cnames[0].Content).To(Equal(cfTunnel.Status.TunnelId + ".cfargotunnel.com"))
	})

	It("TestFailoverManualPolicyForcePromoteAcquires", func() {
		tunnel := readyTunnel(ctx, tunnelReconciler, "fo-manual-force", "fo-manual-force")
		cfTunnel := fetchTunnel(ctx, tunnel.Name)
		exposure := createFailoverExposure(ctx, "fo-manual-force-app", tunnel.Name, "fo-manual-force.example.com", "fo-manual-force-grp")
		current := fetchExposure(ctx, exposure.Name)
		current.Spec.Failover.PromotionPolicy = cfztv1alpha1.PromotionManual
		current.Annotations = map[string]string{annotationForcePromote: "token-1"}
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		// Peer holds an expired lease; force-promote overrides the manual block.
		expirePeer(exposure)

		reconcileExposure(ctx, exposureRec, fetchExposure(ctx, exposure.Name))

		refreshed := fetchExposure(ctx, exposure.Name)
		Expect(refreshed.Status.Failover.Role).To(Equal(rolePrimary))
		Expect(refreshed.Status.Failover.LastForcePromoteToken).To(Equal("token-1"))
		records, err := fakeCF.DNSRecords().List(ctx, zoneID, "fo-manual-force.example.com", "CNAME")
		Expect(err).NotTo(HaveOccurred())
		Expect(records).To(HaveLen(1))
		Expect(records[0].Content).To(Equal(cfTunnel.Status.TunnelId + ".cfargotunnel.com"))
		expectRecordedEvent(exposureRecorder, EventForcePromoted)
	})
})

type exposureClientWithDNSDelete struct {
	cloudflare.Client
	beforeDelete func()
}

func (c *exposureClientWithDNSDelete) DNSRecords() cloudflare.DNSRecords {
	return exposureDNSDelete{DNSRecords: c.Client.DNSRecords(), beforeDelete: c.beforeDelete}
}

type exposureDNSDelete struct {
	cloudflare.DNSRecords
	beforeDelete func()
}

func (r exposureDNSDelete) Delete(ctx context.Context, zoneID, id string) error {
	r.beforeDelete()
	return r.DNSRecords.Delete(ctx, zoneID, id)
}

func createFailoverExposure(ctx context.Context, name, tunnelName, hostname, group string) *cfztv1alpha1.CloudflareExposure {
	return createFailoverExposureInNamespace(ctx, exposureTestNamespace, name, tunnelName, hostname, group)
}

func createFailoverExposureInNamespace(ctx context.Context, namespace, name, tunnelName, hostname, group string) *cfztv1alpha1.CloudflareExposure {
	exposure := &cfztv1alpha1.CloudflareExposure{
		Name: name, Namespace: namespace,
		Spec: cfztv1alpha1.CloudflareExposureSpec{
			Hostname:  hostname,
			TunnelRef: cfztv1alpha1.TunnelRef{Name: tunnelName},
			Origin: &cfztv1alpha1.OriginSpec{
				Protocol: testProtocolHTTP,
				Host:     name + "." + namespace + ".svc.cluster.local",
				Port:     8096,
			},
			Failover: &cfztv1alpha1.FailoverSpec{Group: group, LeaseSeconds: 60},
		},
	}
	Expect(k8sClient.Create(ctx, exposure)).To(Succeed())
	return exposure
}

//go:build live

package live

import (
	"context"
	"errors"
	"testing"
	"time"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/ownership"
	"github.com/google/uuid"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	failoverExposure         = "failover-smoke"
	failoverLeaseSeconds     = 60
	failoverRoleTimeout      = 3 * time.Minute
	failoverCleanupTimeout   = 4 * time.Minute
	failoverCleanupWaitLimit = 2 * time.Minute
)

// TestFailoverLifecycle uses the operator for one site and an independently
// authenticated coordinator client with its own tunnel for the peer site.
func TestFailoverLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), lifecycleTimeout)
	defer cancel()

	cfg := loadSmokeConfig(t)
	cfg.failoverGroup = requiredEnv(t, "CF_SMOKE_FAILOVER_GROUP")
	cfg.failoverHostname = requiredEnv(t, "CF_SMOKE_FAILOVER_HOSTNAME")
	peerSiteID := requiredEnv(t, "CF_COORDINATOR_PEER_SITE_ID")
	peerToken := requiredEnv(t, "CF_COORDINATOR_PEER_TOKEN")
	maskSecret(peerToken)
	if peerSiteID == cfg.siteID {
		t.Fatal("the failover smoke requires two distinct coordinator sites")
	}
	mainSite := newCoordinatorClient(t, cfg, cfg.siteID, cfg.coordinatorToken)
	peer := newCoordinatorClient(t, cfg, peerSiteID, peerToken)
	h := &smokeHarness{
		t: t, ctx: ctx, cfg: cfg,
		cf: newCloudflareClient(t, cfg), k8s: newKubeClient(t),
	}
	h.cfg.zoneID = resolveZoneID(t, ctx, h.cf, cfg)

	peerTunnelScope := cloudflare.Scope{Kind: "Tunnel", UID: uuid.NewString()}
	peerTunnel, err := peer.Tunnels().Create(cloudflare.WithScope(ctx, peerTunnelScope), cloudflare.CreateTunnelInput{
		Name: cfg.tunnelName + "-peer", ConfigSrc: "cloudflare",
	})
	must(t, err, "create peer tunnel through coordinator")
	peerScope := cloudflare.Scope{
		Kind: "Exposure", UID: uuid.NewString(), Hostname: cfg.failoverHostname,
		Group: cfg.failoverGroup, TunnelID: peerTunnel.ID,
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), failoverCleanupTimeout)
		defer cancel()
		deleteErr := peer.Tunnels().Delete(cloudflare.WithScope(cleanupCtx, peerTunnelScope), peerTunnel.ID)
		if deleteErr != nil && !errors.Is(deleteErr, cloudflare.ErrNotFound) {
			t.Errorf("delete peer tunnel through coordinator: %v", deleteErr)
		}
	})
	t.Cleanup(func() { h.cleanupFailover(peer, peerScope) })

	h.installOperator()
	h.deployEcho()
	h.createTunnel()
	tunnel := h.waitTunnelReady(resourceReadyTimeout)
	h.waitDaemonSetReady("cloudflared-"+h.cfg.tunnelName, daemonSetReadyTimeout)
	tunnelID := tunnel.Status.TunnelId
	tunnelCNAME := tunnelID + ".cfargotunnel.com"

	t.Log("creating failover exposure and waiting for the operator to acquire the lease")
	h.createFailoverExposure()
	exposure := h.waitExposureFailoverRole("Primary", failoverRoleTimeout)
	mainCtx := cloudflare.WithScope(ctx, cloudflare.Scope{
		Kind: "Exposure", UID: string(exposure.UID), Hostname: cfg.failoverHostname,
		Group: cfg.failoverGroup, TunnelID: tunnelID,
	})
	assertOwner := func(siteID, tunnelID string) cloudflare.FailoverState {
		t.Helper()
		state, err := mainSite.Failover().Inspect(mainCtx, cloudflare.FailoverInput{})
		must(t, err, "inspect failover lease")
		assertEqual(t, "lease site", siteID, state.Owner)
		assertEqual(t, "lease tunnel", tunnelID, state.TunnelID)
		return *state
	}
	first := assertOwner(cfg.siteID, tunnelID)
	h.waitDNSCNAME(ctx, "failover CNAME", cfg.failoverHostname, tunnelCNAME, failoverRoleTimeout)

	promotePeer := func(token string) cloudflare.FailoverState {
		t.Helper()
		state, err := peer.Failover().Decide(cloudflare.WithScope(ctx, peerScope), cloudflare.FailoverInput{
			Policy: "Automatic", LeaseSeconds: 30, ForceToken: token,
		})
		must(t, err, "promote authenticated peer through coordinator")
		assertEqual(t, "peer decision", cloudflare.FailoverAcquire, state.Action)
		assertEqual(t, "peer lease site", peerSiteID, state.Owner)
		h.nudgeFailoverReconcile()
		h.waitExposureFailoverRole("Standby", failoverRoleTimeout)
		assertOwner(peerSiteID, peerTunnel.ID)
		return *state
	}

	t.Log("forcing peer acquisition and waiting for automatic recovery after the peer lease expires")
	peerLease := promotePeer("automatic-" + uuid.NewString())
	staleScope := cloudflare.Scope{
		Kind: "Exposure", UID: string(exposure.UID), Hostname: cfg.failoverHostname,
		Group: cfg.failoverGroup, TunnelID: tunnelID, Generation: first.Generation,
	}
	_, err = mainSite.DNSRecords().Create(cloudflare.WithScope(ctx, staleScope), cloudflare.DNSRecordInput{
		ZoneID: h.cfg.zoneID, Name: cfg.failoverHostname, Type: "CNAME", Content: tunnelCNAME, Proxied: true,
		Comment: ownership.FromFailoverGroup(cfg.failoverGroup).Comment(),
	})
	if !errors.Is(err, cloudflare.ErrConflict) {
		t.Fatalf("expected coordinator to reject stale epoch %d after takeover at %d, got %v", first.Generation, peerLease.Generation, err)
	}
	h.waitExposureFailoverRole("Primary", failoverRoleTimeout)
	recovered := assertOwner(cfg.siteID, tunnelID)
	if recovered.Generation <= peerLease.Generation {
		t.Fatalf("automatic recovery epoch %d must be newer than peer epoch %d", recovered.Generation, peerLease.Generation)
	}
	h.waitDNSCNAME(ctx, "failover CNAME after automatic recovery", cfg.failoverHostname, tunnelCNAME, failoverRoleTimeout)

	t.Log("checking that Manual waits on an expired peer lease before an explicit force promotion")
	h.setFailoverPromotionPolicy(cfztv1alpha1.PromotionManual)
	promotePeer("manual-" + uuid.NewString())
	awaiting := h.waitExposureFailoverReason(reasonAwaitingPromotion, failoverRoleTimeout)
	ready := meta.FindStatusCondition(awaiting.Status.Conditions, conditionReady)
	assertEqual(t, "Ready while awaiting manual promotion", string(metav1.ConditionFalse), string(ready.Status))
	assertOwner(peerSiteID, peerTunnel.ID)

	h.setForcePromoteToken("manual-recovery-" + uuid.NewString())
	h.waitExposureFailoverRole("Primary", failoverRoleTimeout)
	assertOwner(cfg.siteID, tunnelID)
	h.waitDNSCNAME(ctx, "failover CNAME after force promotion", cfg.failoverHostname, tunnelCNAME, failoverRoleTimeout)
}

func (h *smokeHarness) failoverExposureObject() *cfztv1alpha1.CloudflareExposure {
	exposure := h.exposureObject(failoverExposure, h.cfg.failoverHostname, false)
	exposure.Spec.Failover = &cfztv1alpha1.FailoverSpec{
		Group:           h.cfg.failoverGroup,
		LeaseSeconds:    failoverLeaseSeconds,
		PromotionPolicy: h.failoverPolicy,
	}
	return exposure
}

// setFailoverPromotionPolicy records the desired promotionPolicy and reapplies
// the spec so the operator observes it. The harness field keeps it sticky
// across later updateFailoverExposureNoop calls.
func (h *smokeHarness) setFailoverPromotionPolicy(policy cfztv1alpha1.PromotionPolicy) {
	h.failoverPolicy = policy
	h.updateFailoverExposureNoop()
}

// setForcePromoteToken stamps the emergency force-promote annotation. Metadata
// is untouched by the noop spec updates, so the token persists until changed.
// Wrapped in RetryOnConflict because the controller is concurrently writing
// status/failover, so a plain read-modify-Update races (object-has-been-modified).
func (h *smokeHarness) setForcePromoteToken(token string) {
	key := types.NamespacedName{Namespace: h.cfg.smokeNamespace, Name: failoverExposure}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var exposure cfztv1alpha1.CloudflareExposure
		if err := h.k8s.Get(h.ctx, key, &exposure); err != nil {
			return err
		}
		if exposure.Annotations == nil {
			exposure.Annotations = map[string]string{}
		}
		exposure.Annotations[annotationForcePromote] = token
		return h.k8s.Update(h.ctx, &exposure)
	})
	must(h.t, err, "set force-promote annotation")
}

// waitExposureFailoverReason blocks until the failover Exposure's Ready
// condition carries the given reason (with role Standby), returning the latest
// observed Exposure. Used to assert a Manual-policy Standby parked on an
// expired/absent lease (AwaitingPromotion) rather than racing a non-transition.
func (h *smokeHarness) waitExposureFailoverReason(reason string, timeout time.Duration) cfztv1alpha1.CloudflareExposure {
	var exposure cfztv1alpha1.CloudflareExposure
	h.waitFor("failover exposure reason "+reason, timeout, func() (bool, error) {
		if err := h.k8s.Get(h.ctx, types.NamespacedName{Namespace: h.cfg.smokeNamespace, Name: failoverExposure}, &exposure); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		ready := meta.FindStatusCondition(exposure.Status.Conditions, conditionReady)
		if ready == nil {
			return false, nil
		}
		return exposure.Status.Failover.Role == "Standby" && ready.Reason == reason, nil
	})
	return exposure
}

func (h *smokeHarness) createFailoverExposure() {
	exposure := h.failoverExposureObject()
	if err := h.k8s.Create(h.ctx, exposure); err != nil && !apierrors.IsAlreadyExists(err) {
		h.t.Fatalf("create failover CloudflareExposure: %v", err)
	}
}

func (h *smokeHarness) updateFailoverExposureNoop() {
	key := types.NamespacedName{Namespace: h.cfg.smokeNamespace, Name: failoverExposure}
	// RetryOnConflict: the controller writes status/failover concurrently, so a
	// plain read-modify-Update races (object-has-been-modified) — re-Get and
	// retry on conflict so these reconcile nudges are reliable.
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var exposure cfztv1alpha1.CloudflareExposure
		if err := h.k8s.Get(h.ctx, key, &exposure); err != nil {
			return err
		}
		exposure.Spec = h.failoverExposureObject().Spec
		return h.k8s.Update(h.ctx, &exposure)
	})
	must(h.t, err, "update failover CloudflareExposure")
}

func (h *smokeHarness) nudgeFailoverReconcile() {
	key := types.NamespacedName{Namespace: h.cfg.smokeNamespace, Name: failoverExposure}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var exposure cfztv1alpha1.CloudflareExposure
		if err := h.k8s.Get(h.ctx, key, &exposure); err != nil {
			return err
		}
		if exposure.Annotations == nil {
			exposure.Annotations = map[string]string{}
		}
		exposure.Annotations["cfzt-smoke.reid.ee/refresh"] = uuid.NewString()
		return h.k8s.Update(h.ctx, &exposure)
	})
	must(h.t, err, "nudge exposure reconcile after peer takeover")
}

func (h *smokeHarness) waitExposureFailoverRole(role string, timeout time.Duration) cfztv1alpha1.CloudflareExposure {
	var exposure cfztv1alpha1.CloudflareExposure
	h.waitFor("failover exposure role "+role, timeout, func() (bool, error) {
		if err := h.k8s.Get(h.ctx, types.NamespacedName{Namespace: h.cfg.smokeNamespace, Name: failoverExposure}, &exposure); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		return exposure.Status.Failover.Role == role, nil
	})
	return exposure
}

func (h *smokeHarness) cleanupFailover(peer cloudflare.Client, peerScope cloudflare.Scope) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), failoverCleanupTimeout)
	defer cancel()

	peerCtx := cloudflare.WithScope(cleanupCtx, peerScope)
	state, err := peer.Failover().Inspect(peerCtx, cloudflare.FailoverInput{})
	if err != nil {
		h.t.Errorf("cleanup: inspect peer lease: %v", err)
	} else if state.Action == cloudflare.FailoverHold {
		// On a failed test, the peer may still own the last epoch.
		peerScope.Generation = state.Generation
		peerCtx = cloudflare.WithScope(cleanupCtx, peerScope)
		records, listErr := peer.DNSRecords().List(peerCtx, h.cfg.zoneID, h.cfg.failoverHostname, "CNAME")
		if listErr != nil {
			h.t.Errorf("cleanup: list peer DNS records: %v", listErr)
		}
		for _, record := range records {
			if ownership.FromFailoverGroup(h.cfg.failoverGroup).MatchesComment(record.Comment) {
				if err := peer.DNSRecords().Delete(peerCtx, h.cfg.zoneID, record.ID); err != nil && !errors.Is(err, cloudflare.ErrNotFound) {
					h.t.Errorf("cleanup: delete peer CNAME: %v", err)
				}
			}
		}
		if _, err := peer.Failover().Release(peerCtx, cloudflare.FailoverInput{CheckDNS: true}); err != nil {
			h.t.Errorf("cleanup: release peer lease: %v", err)
		}
	}

	h.t.Log("cleanup: deleting failover CloudflareExposure")
	h.deleteObject(cleanupCtx, &cfztv1alpha1.CloudflareExposure{ObjectMeta: metav1.ObjectMeta{Name: failoverExposure, Namespace: h.cfg.smokeNamespace}})
	h.waitObjectAbsent(cleanupCtx, &cfztv1alpha1.CloudflareExposure{}, types.NamespacedName{Name: failoverExposure, Namespace: h.cfg.smokeNamespace}, failoverCleanupWaitLimit)

	h.t.Log("cleanup: deleting CloudflareTunnel")
	h.deleteObject(cleanupCtx, &cfztv1alpha1.CloudflareTunnel{ObjectMeta: metav1.ObjectMeta{Name: h.cfg.tunnelName}})
	h.waitObjectAbsent(cleanupCtx, &cfztv1alpha1.CloudflareTunnel{}, types.NamespacedName{Name: h.cfg.tunnelName}, failoverCleanupWaitLimit)

	h.waitDNSAbsent(cleanupCtx, "failover CNAME", h.cfg.failoverHostname, failoverCleanupWaitLimit)
	h.waitTunnelAbsent(cleanupCtx, failoverCleanupWaitLimit)
}

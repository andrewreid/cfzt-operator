//go:build live

package live

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/naming"
	cf "github.com/cloudflare/cloudflare-go/v4"
	"github.com/cloudflare/cloudflare-go/v4/option"
	"github.com/cloudflare/cloudflare-go/v4/zero_trust"
	"github.com/google/uuid"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const smokeConnectorDrainGrace = time.Minute

type smokeConnectorCleanup struct {
	tunnelID     string
	stoppedSince time.Time
	nextAttempt  time.Time
}

func (h *smokeHarness) cleanupStoppedTunnelConnectors(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, state *smokeConnectorCleanup) {
	if !h.ownsTerminatingSmokeTunnel(tunnel) {
		*state = smokeConnectorCleanup{}
		return
	}
	stopped, err := h.smokeTunnelWorkloadAbsent(ctx)
	if err != nil || !stopped {
		*state = smokeConnectorCleanup{}
		return
	}
	now := time.Now()
	if state.tunnelID != tunnel.Status.TunnelId {
		*state = smokeConnectorCleanup{tunnelID: tunnel.Status.TunnelId, stoppedSince: now}
		return
	}
	if now.Sub(state.stoppedSince) < smokeConnectorDrainGrace || now.Before(state.nextAttempt) {
		return
	}
	state.nextAttempt = now.Add(30 * time.Second)

	// The internal Cloudflare client leaves connector operations to this live test.
	sdk := cf.NewClient(option.WithAPIToken(h.cfg.apiToken), option.WithMaxRetries(0))
	attemptCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	removed, err := h.clearStaleConnectorRegistrations(attemptCtx, sdk.ZeroTrust.Tunnels.Cloudflared.Connections, tunnel, state)
	if removed > 0 {
		h.t.Logf("cleanup: removed %d stale smoke tunnel connector registrations", removed)
	}
	if err != nil {
		var apiErr *cf.Error
		if errors.As(err, &apiErr) {
			h.t.Logf("cleanup: stale connector check returned HTTP %d", apiErr.StatusCode)
		} else {
			h.t.Logf("cleanup: stale connector check failed (%T)", err)
		}
	}
}

func (h *smokeHarness) ownsTerminatingSmokeTunnel(tunnel *cfztv1alpha1.CloudflareTunnel) bool {
	return h.createdTunnelUID != "" && tunnel.UID == h.createdTunnelUID &&
		tunnel.Name == h.cfg.tunnelName && tunnel.Spec.TunnelName == h.cfg.tunnelName &&
		tunnel.Spec.Cloudflared.Namespace == h.cfg.operatorNamespace &&
		!tunnel.DeletionTimestamp.IsZero() && slices.Contains(tunnel.Finalizers, naming.Finalizer) &&
		validSmokeConnectorUUID(tunnel.Status.TunnelId)
}

// The live harness uses a direct Kubernetes client, so these reads bypass the operator cache.
func (h *smokeHarness) smokeTunnelWorkloadAbsent(ctx context.Context) (bool, error) {
	name := naming.DaemonSetName(h.cfg.tunnelName)
	key := client.ObjectKey{Namespace: h.cfg.operatorNamespace, Name: name}
	if err := h.k8s.Get(ctx, key, &appsv1.DaemonSet{}); !apierrors.IsNotFound(err) {
		return false, err
	}
	var pods corev1.PodList
	if err := h.k8s.List(ctx, &pods, client.InNamespace(key.Namespace)); err != nil {
		return false, err
	}
	for _, pod := range pods.Items {
		if pod.Labels["cfzt.reid.ee/tunnel"] == h.cfg.tunnelName || strings.HasPrefix(pod.Name, name+"-") {
			return false, nil
		}
	}
	return true, nil
}

func (h *smokeHarness) clearStaleConnectorRegistrations(ctx context.Context, connections *zero_trust.TunnelCloudflaredConnectionService, tunnel *cfztv1alpha1.CloudflareTunnel, state *smokeConnectorCleanup) (int, error) {
	stoppedSince := state.stoppedSince
	if !h.ownsTerminatingSmokeTunnel(tunnel) || stoppedSince.IsZero() || time.Since(stoppedSince) < smokeConnectorDrainGrace {
		return 0, nil
	}
	tunnelID := tunnel.Status.TunnelId
	remote, err := h.cf.Tunnels().Get(ctx, tunnelID)
	if errors.Is(err, cloudflare.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if remote == nil || remote.ID != tunnelID || remote.Name != h.expectedTunnelName(*tunnel) {
		return 0, nil
	}

	accountID := cf.F(h.cfg.accountID)
	page, err := connections.Get(ctx, tunnelID, zero_trust.TunnelCloudflaredConnectionGetParams{AccountID: accountID})
	if err != nil {
		return 0, ignoreMissingSmokeConnector(err)
	}
	var current cfztv1alpha1.CloudflareTunnel
	if err := h.k8s.Get(ctx, client.ObjectKeyFromObject(tunnel), &current); err != nil {
		*state = smokeConnectorCleanup{}
		return 0, client.IgnoreNotFound(err)
	}
	if !h.ownsTerminatingSmokeTunnel(&current) || current.Status.TunnelId != tunnelID {
		*state = smokeConnectorCleanup{}
		return 0, nil
	}
	if absent, err := h.smokeTunnelWorkloadAbsent(ctx); !absent {
		*state = smokeConnectorCleanup{}
		return 0, err
	}

	removed := 0
	for _, connector := range page.Result {
		if !validSmokeConnectorUUID(connector.ID) || connector.RunAt.IsZero() || !connector.RunAt.Before(stoppedSince) {
			continue
		}
		// Without ClientID the same endpoint removes every connector on the tunnel.
		if _, err := connections.Delete(ctx, tunnelID, zero_trust.TunnelCloudflaredConnectionDeleteParams{
			AccountID: accountID,
			ClientID:  cf.F(connector.ID),
		}); err != nil {
			if err := ignoreMissingSmokeConnector(err); err != nil {
				return removed, err
			}
			continue
		}
		removed++
	}
	return removed, nil
}

func validSmokeConnectorUUID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

func ignoreMissingSmokeConnector(err error) error {
	var apiErr *cf.Error
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
		return nil
	}
	return err
}

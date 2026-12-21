package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/naming"
	"github.com/andrewreid/cfzt-operator/internal/origin"
	"github.com/andrewreid/cfzt-operator/internal/tunnelconfig"
)

func (r *CloudflareTunnelReconciler) reconcileTunnelConfig(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, token string) (ctrl.Result, error) {
	exposures, err := r.referencingExposures(ctx, tunnel.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	invalid, conflicts := invalidTunnelHostnames(exposures)
	hashes, bundles, pendingSource, err := r.resolveTunnelOrigins(ctx, exposures, invalid)
	if err != nil {
		return ctrl.Result{}, err
	}
	plan, err := tunnelconfig.Plan(exposures, tunnel.Status.Routes, hashes, invalid)
	if err != nil {
		return ctrl.Result{}, err
	}

	desired := make(map[string][]byte)
	for _, route := range plan.Routes {
		if route.CAHash != "" {
			// If the source changed or disappeared, the retained route still
			// needs the same immutable bundle staged by its earlier reconcile.
			desired[route.CAHash] = bundles[route.CAHash]
		}
	}
	tunnelID := tunnel.Status.TunnelId
	tokenSecretName := naming.TokenSecretName(tunnel.Name)
	probeEnabled := tunnelProbeEnabled(exposures)
	probe, probeRequeue := r.reconcileTunnelProbe(ctx, tunnel, probeEnabled)
	rotated, staged, hasExtraPaths, err := r.stageTunnelCAs(ctx, tunnel, token, desired, probe)
	if err != nil {
		return ctrl.Result{}, err
	}
	if rotated {
		r.Recorder.Eventf(tunnel, corev1.EventTypeNormal, EventTokenRotated, "Token checksum changed for tunnel %s", tunnel.Name)
	}

	if !probeEnabled {
		// Remove the Secret only after the DaemonSet template stops mounting it.
		if err := r.deleteTunnelProbeSecret(ctx, tunnel); err != nil {
			r.Recorder.Eventf(tunnel, corev1.EventTypeWarning, reasonProbeSecretCleanup, "Could not remove unused origin probe credentials")
			probeRequeue = probeWorkloadRetryInterval
		}
	}
	if !staged {
		return ctrl.Result{RequeueAfter: 10 * time.Second}, r.setTunnelStatus(ctx, tunnel, tunnelID, tokenSecretName, false, ReasonWorkloadNotReady, "waiting for cloudflared to roll out origin CA bundles")
	}

	ingressDocHash, err := tunnelConfigurationHash(plan.Config)
	if err != nil {
		return ctrl.Result{}, err
	}
	publish := tunnel.Status.IngressDocHash != ingressDocHash || tunnel.Status.PendingIngressDocHash != "" || hasExtraPaths
	if publish {
		// The accepted document stays available for fallback even if the PUT
		// succeeds remotely and its response or the following status write fails.
		if err := r.setReady(ctx, tunnel, &tunnel.Status.Conditions, tunnel.Generation, false, ReasonIngressWritePending, "waiting for Cloudflare to confirm the ingress configuration", func() {
			tunnel.Status.PendingIngressDocHash = ingressDocHash
		}); err != nil {
			return ctrl.Result{}, err
		}
		if err := cfClient.Configurations().Update(ctx, tunnelID, plan.Config); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.setTunnelConfigStatus(ctx, tunnel, plan.Routes, ingressDocHash); err != nil {
		return ctrl.Result{}, err
	}
	if publish {
		r.Recorder.Eventf(tunnel, corev1.EventTypeNormal, EventUpdatedTunnelConfig, "Updated Cloudflare tunnel configuration %s with %d hostname routes", tunnelID, len(plan.Routes))
	}

	result := ctrl.Result{RequeueAfter: probeRequeue}
	if pendingSource {
		result.RequeueAfter = 30 * time.Second
	}
	if err := r.pruneTunnelCAs(ctx, tunnel, token, desired, probe); err != nil {
		if !errors.Is(err, errTunnelCAPruningPending) {
			return ctrl.Result{}, err
		}
		result.RequeueAfter = 10 * time.Second
	}
	if len(conflicts) > 0 {
		if result.RequeueAfter == 0 || result.RequeueAfter > 30*time.Second {
			result.RequeueAfter = 30 * time.Second
		}
		conflict := &tunnelconfig.HostnameConflictError{Hostnames: conflicts}
		return result, r.setTunnelStatus(ctx, tunnel, tunnelID, tokenSecretName, false, ReasonHostnameConflict, conflict.Error())
	}
	ready, err := r.daemonSetReady(ctx, tunnel)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !ready {
		return result, r.setTunnelStatus(ctx, tunnel, tunnelID, tokenSecretName, false, ReasonWorkloadNotReady, "cloudflared DaemonSet has no ready pods")
	}
	logf.FromContext(ctx).V(1).Info("CloudflareTunnel reconciled", "tunnelID", tunnelID)
	return result, r.setTunnelStatus(ctx, tunnel, tunnelID, tokenSecretName, true, ReasonReconciled, "Tunnel and cloudflared workload reconciled")
}

func invalidTunnelHostnames(exposures []cfztv1alpha1.CloudflareExposure) (map[types.UID]bool, []string) {
	byHost := make(map[string][]types.UID)
	accessHosts := make(map[string][]types.UID)
	for _, exposure := range exposures {
		host := exposure.Spec.Hostname
		if host == "" || !exposure.DeletionTimestamp.IsZero() {
			continue
		}
		byHost[host] = append(byHost[host], exposure.UID)
		if exposure.Spec.Access.Enabled {
			accessHosts[host] = append(accessHosts[host], exposure.UID)
		}
	}

	conflicts := make(map[string]bool)
	invalid := make(map[types.UID]bool)
	for host, uids := range byHost {
		if len(uids) > 1 {
			conflicts[host] = true
			for _, uid := range uids {
				invalid[uid] = true
			}
		}
	}
	for host, uids := range accessHosts {
		_, suffix, hasSuffix := strings.Cut(host, ".")
		wildcard := "*." + suffix
		covered := accessHosts[wildcard]
		if !hasSuffix || len(covered) == 0 || !wildcardCoversHost(wildcard, host) {
			continue
		}
		conflicts[host], conflicts[wildcard] = true, true
		for _, uid := range uids {
			invalid[uid] = true
		}
		for _, uid := range covered {
			invalid[uid] = true
		}
	}

	hosts := make([]string, 0, len(conflicts))
	for host := range conflicts {
		hosts = append(hosts, host)
	}
	slices.Sort(hosts)
	return invalid, hosts
}

func (r *CloudflareTunnelReconciler) resolveTunnelOrigins(ctx context.Context, exposures []cfztv1alpha1.CloudflareExposure, invalid map[types.UID]bool) (map[types.UID]string, map[string][]byte, bool, error) {
	hashes := make(map[types.UID]string)
	bundles := make(map[string][]byte)
	pendingSource := false
	reader := r.tunnelReader()
	for _, exposure := range exposures {
		if !exposure.DeletionTimestamp.IsZero() || invalid[exposure.UID] {
			continue
		}
		if exposure.Spec.SourceRef != nil {
			// Check that the source still exists. Consume only the defaults the
			// exposure reconciler has persisted for both controllers.
			resolved := exposure.DeepCopy()
			if err := resolveExposureSource(ctx, reader, resolved); err != nil {
				if !errors.Is(err, errInvalidExposureSource) {
					return nil, nil, false, err
				}
				invalid[exposure.UID] = true
				pendingSource = true
				continue
			}
			if !equality.Semantic.DeepEqual(exposure.Spec, resolved.Spec) {
				invalid[exposure.UID] = true
				pendingSource = true
				continue
			}
		}
		if exposure.Spec.Hostname == "" {
			continue
		}
		hash, bundle, err := origin.ResolveCA(ctx, reader, &exposure)
		if err != nil {
			if !errors.Is(err, origin.ErrInvalidOrigin) {
				return nil, nil, false, err
			}
			invalid[exposure.UID] = true
			continue
		}
		if hash != "" {
			hashes[exposure.UID] = hash
			bundles[hash] = bundle
		}
	}
	return hashes, bundles, pendingSource, nil
}

func (r *CloudflareTunnelReconciler) setTunnelConfigStatus(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, routes []tunnelconfig.Route, ingressDocHash string) error {
	before := tunnel.Status.DeepCopy()
	previous := make(map[routeStatusIdentity]cfztv1alpha1.RouteStatus, len(before.Routes))
	for _, route := range before.Routes {
		previous[routeStatusIdentity{route.ExposureUid, route.Namespace, route.Name, route.Hostname}] = route
	}

	statusRoutes := make([]cfztv1alpha1.RouteStatus, 0, len(routes))
	now := metav1.Now()
	for _, route := range routes {
		lastWrittenAt := now
		if old, ok := previous[routeStatusIdentity{route.ExposureUID, route.Namespace, route.Name, route.Hostname}]; ok && old.Hash == route.Hash {
			lastWrittenAt = old.LastWrittenAt
		}
		statusRoutes = append(statusRoutes, cfztv1alpha1.RouteStatus{
			ExposureUid:       route.ExposureUID,
			Namespace:         route.Namespace,
			Name:              route.Name,
			Hostname:          route.Hostname,
			Hash:              route.Hash,
			LastWrittenAt:     lastWrittenAt,
			LastAppliedOrigin: route.LastAppliedOrigin.DeepCopy(),
			CAHash:            route.CAHash,
		})
	}

	tunnel.Status.IngressDocHash = ingressDocHash
	tunnel.Status.PendingIngressDocHash = ""
	tunnel.Status.Routes = statusRoutes
	if equality.Semantic.DeepEqual(before, &tunnel.Status) {
		return nil
	}
	return r.Status().Update(ctx, tunnel)
}

type routeStatusIdentity struct {
	uid                       types.UID
	namespace, name, hostname string
}

func tunnelConfigurationHash(config cloudflare.TunnelConfiguration) (string, error) {
	data, err := json.Marshal(config)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return fmt.Sprintf("sha256:%x", sum), nil
}

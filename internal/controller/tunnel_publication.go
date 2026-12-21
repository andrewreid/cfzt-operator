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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/naming"
	"github.com/andrewreid/cfzt-operator/internal/origin"
	"github.com/andrewreid/cfzt-operator/internal/tunnelconfig"
	"github.com/andrewreid/cfzt-operator/internal/workload"
)

func (r *CloudflareTunnelReconciler) reconcileTunnelConfig(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, token string) (ctrl.Result, error) {
	exposures, err := r.referencingExposures(ctx, tunnel.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	exposures, err = r.currentBoundExposures(ctx, tunnel.Name, exposures)
	if err != nil {
		return ctrl.Result{}, err
	}
	invalid, conflicts := invalidTunnelHostnames(exposures)
	origins, err := r.resolveTunnelOrigins(ctx, exposures, invalid)
	if err != nil {
		return ctrl.Result{}, err
	}
	plan, err := tunnelconfig.Plan(exposures, tunnel.Status.Routes, origins.options)
	if err != nil {
		return ctrl.Result{}, err
	}

	desired := make(map[string][]byte)
	for _, route := range plan.Routes {
		if route.CAHash != "" {
			// If the source changed or disappeared, the retained route still
			// needs the same immutable bundle staged by its earlier reconcile.
			desired[route.CAHash] = origins.bundles[route.CAHash]
		}
	}
	tunnelID := tunnel.Status.TunnelId
	tokenSecretName := naming.TokenSecretName(tunnel.Name)
	probeEnabled := tunnelProbeEnabled(exposures, origins.options.Withdrawn)
	var stageErr error
	if !probeEnabled && origins.probeConfigurationPending {
		probeEnabled, stageErr = r.tunnelProbeInstalled(ctx, tunnel)
	}
	var probe *workload.OriginProbe
	var probeRequeue time.Duration
	var rotated, staged, hasExtraPaths bool
	if stageErr == nil {
		probe, probeRequeue = r.reconcileTunnelProbe(ctx, tunnel, probeEnabled)
		rotated, staged, hasExtraPaths, stageErr = r.stageTunnelCAs(ctx, tunnel, token, desired, probe)
	}
	if !staged && origins.needsWithdrawal(tunnel) {
		if err := r.publishRouteWithdrawals(ctx, tunnel, cfClient, exposures, origins.options.Withdrawn); err != nil {
			return ctrl.Result{}, errors.Join(stageErr, err)
		}
	}
	if stageErr != nil {
		return ctrl.Result{}, stageErr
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

	if err := r.publishCurrentTunnelPlan(ctx, tunnel, cfClient, exposures, origins, plan, hasExtraPaths); err == errTunnelPlanChanged {
		return ctrl.Result{RequeueAfter: immediateRequeueDelay}, nil
	} else if err != nil {
		return ctrl.Result{}, err
	}

	result := ctrl.Result{RequeueAfter: probeRequeue}
	if origins.pendingSource && (result.RequeueAfter == 0 || result.RequeueAfter > 30*time.Second) {
		result.RequeueAfter = 30 * time.Second
	}
	if origins.boundSource {
		result = refreshBoundSource(result)
	}
	if err := r.pruneTunnelCAs(ctx, tunnel, token, desired, probe); err != nil {
		if !errors.Is(err, errTunnelCAPruningPending) {
			return ctrl.Result{}, err
		}
		result.RequeueAfter = 10 * time.Second
	}
	return r.finishTunnelPublication(ctx, tunnel, result, conflicts)
}

func (r *CloudflareTunnelReconciler) finishTunnelPublication(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, result ctrl.Result, conflicts []string) (ctrl.Result, error) {
	tunnelID := tunnel.Status.TunnelId
	tokenSecretName := naming.TokenSecretName(tunnel.Name)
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

// Remove confirmed-invalid routes even when an unrelated CA rollout blocks
// the new desired document. Keep only verified accepted routes.
func (r *CloudflareTunnelReconciler) publishRouteWithdrawals(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, exposures []cfztv1alpha1.CloudflareExposure, withdrawn map[types.UID]bool) error {
	replay := make(map[types.UID]bool, len(exposures))
	for _, exposure := range exposures {
		replay[exposure.UID] = true
	}
	fallback, err := tunnelconfig.Plan(exposures, tunnel.Status.Routes, tunnelconfig.PlanOptions{Invalid: replay, Withdrawn: withdrawn})
	if err != nil {
		return err
	}
	return r.publishTunnelPlan(ctx, tunnel, cfClient, fallback, false, nil)
}

func (r *CloudflareTunnelReconciler) publishCurrentTunnelPlan(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, exposures []cfztv1alpha1.CloudflareExposure, origins tunnelOriginResolution, plan *tunnelconfig.Result, forceWrite bool) error {
	check := func(willWrite bool) error {
		err := r.verifyTunnelProfilePlan(ctx, tunnel, exposures, origins.options, plan.Routes, willWrite)
		if err != nil && origins.needsWithdrawal(tunnel) {
			if withdrawalErr := r.publishRouteWithdrawals(ctx, tunnel, cfClient, exposures, origins.options.Withdrawn); withdrawalErr != nil {
				return errors.Join(err, withdrawalErr)
			}
		}
		return err
	}
	return r.publishTunnelPlan(ctx, tunnel, cfClient, plan, forceWrite, check)
}

func (r *CloudflareTunnelReconciler) publishTunnelPlan(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, plan *tunnelconfig.Result, forceWrite bool, check func(bool) error) error {
	ingressDocHash, err := tunnelConfigurationHash(plan.Config)
	if err != nil {
		return err
	}
	publish := tunnel.Status.IngressDocHash != ingressDocHash || tunnel.Status.PendingIngressDocHash != "" || forceWrite
	if publish {
		// The accepted document stays available for fallback even if the PUT
		// succeeds remotely and its response or the following status write fails.
		if err := r.setReady(ctx, tunnel, &tunnel.Status.Conditions, tunnel.Generation, false, ReasonIngressWritePending, "waiting for Cloudflare to confirm the ingress configuration", func() {
			tunnel.Status.PendingIngressDocHash = ingressDocHash
		}); err != nil {
			return err
		}
	}
	if check != nil {
		if err := check(publish); err != nil {
			return err
		}
	}
	if publish {
		if err := cfClient.Configurations().Update(ctx, tunnel.Status.TunnelId, plan.Config); err != nil {
			return err
		}
	}
	if err := r.setTunnelConfigStatus(ctx, tunnel, plan.Routes, ingressDocHash); err != nil {
		return err
	}
	if publish {
		r.Recorder.Eventf(tunnel, corev1.EventTypeNormal, EventUpdatedTunnelConfig, "Updated Cloudflare tunnel configuration %s with %d hostname routes", tunnel.Status.TunnelId, len(plan.Routes))
	}
	return nil
}

var errTunnelPlanChanged = errors.New("exposure profile inputs changed before tunnel publication")

func (r *CloudflareTunnelReconciler) verifyTunnelProfilePlan(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, exposures []cfztv1alpha1.CloudflareExposure, options tunnelconfig.PlanOptions, routes []tunnelconfig.Route, willWrite bool) error {
	expected := make(map[types.UID]*cfztv1alpha1.CloudflareExposure, len(exposures))
	for i := range exposures {
		expected[exposures[i].UID] = &exposures[i]
	}
	accepted := make(map[types.UID]cfztv1alpha1.RouteStatus, len(tunnel.Status.Routes))
	for _, route := range tunnel.Status.Routes {
		accepted[route.ExposureUid] = route
	}
	for _, route := range routes {
		if options.Invalid[route.ExposureUID] {
			continue
		}
		exposure := expected[route.ExposureUID]
		previous := accepted[route.ExposureUID]
		if !willWrite && (!profiledExposure(exposure) || (route.SourceHash == previous.SourceHash && route.Hash == previous.Hash)) {
			continue
		}
		if err := r.verifyTunnelProfileRoute(ctx, tunnel, exposure, route, options.Withdrawn); err != nil {
			return err
		}
	}
	return nil
}

func (r *CloudflareTunnelReconciler) verifyTunnelProfileRoute(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, expected *cfztv1alpha1.CloudflareExposure, route tunnelconfig.Route, withdrawn map[types.UID]bool) error {
	reader := r.tunnelReader()
	var current cfztv1alpha1.CloudflareExposure
	if err := reader.Get(ctx, client.ObjectKeyFromObject(expected), &current); err != nil {
		if apierrors.IsNotFound(err) {
			if profiledExposure(expected) {
				withdrawn[route.ExposureUID] = true
			}
			return errTunnelPlanChanged
		}
		return err
	}
	// Legacy routes can opt in while the indexed Exposure list is catching up.
	if !profiledExposure(expected) && !profiledExposure(&current) {
		return nil
	}
	if !current.DeletionTimestamp.IsZero() {
		withdrawn[route.ExposureUID] = true
		return errTunnelPlanChanged
	}
	if current.UID != expected.UID || current.Generation != expected.Generation ||
		current.Spec.TunnelRef.Name != tunnel.Name ||
		!equality.Semantic.DeepEqual(current.Spec.ProfileRef, expected.Spec.ProfileRef) {
		return errTunnelPlanChanged
	}
	resolved, sourceHash, err := currentExposureOrigin(ctx, reader, r.GatewayAPI, &current)
	if err == nil {
		var currentHash string
		currentHash, err = resolvedExposureRouteHash(ctx, reader, resolved, sourceHash)
		if err == nil && currentHash != acceptedExposureRouteHash(route.Hash, route.SourceHash) {
			return errTunnelPlanChanged
		}
	}
	if errors.Is(err, origin.ErrInvalidOrigin) {
		withdrawn[route.ExposureUID] = true
		return errTunnelPlanChanged
	}
	if errors.Is(err, errExposureSourceDefaultsPending) {
		return errTunnelPlanChanged
	}
	return err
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

// Refresh Exposures with bound routing dependencies before evaluating intent.
// An HTTPRoute Exposure may have opted in since the indexed cache list.
func (r *CloudflareTunnelReconciler) currentBoundExposures(ctx context.Context, tunnelName string, exposures []cfztv1alpha1.CloudflareExposure) ([]cfztv1alpha1.CloudflareExposure, error) {
	if r.APIReader == nil {
		return exposures, nil
	}
	current := exposures[:0]
	for _, exposure := range exposures {
		if boundExposureSource(&exposure) || (exposure.Spec.SourceRef != nil && exposure.Spec.SourceRef.Kind == origin.HTTPRouteKind) {
			var latest cfztv1alpha1.CloudflareExposure
			if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(&exposure), &latest); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return nil, err
			}
			if latest.Spec.TunnelRef.Name != tunnelName {
				continue
			}
			exposure = latest
		}
		current = append(current, exposure)
	}
	return current, nil
}

type tunnelOriginResolution struct {
	options                   tunnelconfig.PlanOptions
	bundles                   map[string][]byte
	pendingSource             bool
	boundSource               bool
	probeConfigurationPending bool
}

func (o tunnelOriginResolution) needsWithdrawal(tunnel *cfztv1alpha1.CloudflareTunnel) bool {
	withdrawn := o.options.Withdrawn
	return len(withdrawn) > 0 && (tunnel.Status.PendingIngressDocHash != "" ||
		slices.ContainsFunc(tunnel.Status.Routes, func(route cfztv1alpha1.RouteStatus) bool { return withdrawn[route.ExposureUid] }))
}

func (r *CloudflareTunnelReconciler) resolveTunnelOrigins(ctx context.Context, exposures []cfztv1alpha1.CloudflareExposure, invalid map[types.UID]bool) (tunnelOriginResolution, error) {
	origins := tunnelOriginResolution{
		options: tunnelconfig.PlanOptions{
			CAHashes:     make(map[types.UID]string),
			SourceHashes: make(map[types.UID]string),
			Invalid:      invalid,
			Withdrawn:    make(map[types.UID]bool),
		},
		bundles: make(map[string][]byte),
	}
	reader := r.tunnelReader()
	for i := range exposures {
		exposure := &exposures[i]
		bound := boundExposureSource(exposure)
		if !exposure.DeletionTimestamp.IsZero() {
			if bound {
				origins.options.Withdrawn[exposure.UID] = true
			}
			continue
		}
		if invalid[exposure.UID] && !bound {
			continue
		}
		if bound || exposure.Spec.SourceRef != nil {
			origins.boundSource = origins.boundSource || bound
			resolved, sourceHash, err := currentExposureOrigin(ctx, reader, r.GatewayAPI, exposure)
			if err != nil {
				invalidSource := errors.Is(err, origin.ErrInvalidOrigin)
				if profiledExposure(exposure) && !invalidSource {
					origins.probeConfigurationPending = true
				}
				if !invalidSource && !errors.Is(err, errExposureSourceDefaultsPending) {
					if !bound {
						return origins, err
					}
					logf.FromContext(ctx).Error(err, "Unable to revalidate exposure dependencies", "exposure", client.ObjectKeyFromObject(exposure))
				}
				if bound && invalidSource {
					origins.options.Withdrawn[exposure.UID] = true
				}
				origins.pendingSource = true
				invalid[exposure.UID] = true
				continue
			}
			exposure.Spec.Origin = resolved.Spec.Origin
			exposure.Spec.HealthCheck = resolved.Spec.HealthCheck
			if sourceHash != "" {
				origins.options.SourceHashes[exposure.UID] = sourceHash
			}
		}
		if exposure.Spec.Hostname == "" || (invalid[exposure.UID] && !profiledExposure(exposure)) {
			continue
		}
		hash, bundle, err := resolveExposureCA(ctx, reader, exposure)
		if err != nil {
			switch {
			case errors.Is(err, errInvalidProfile):
				origins.options.Withdrawn[exposure.UID] = true
				origins.pendingSource = true
			case profiledExposure(exposure):
				logf.FromContext(ctx).Error(err, "Unable to read profiled origin CA", "exposure", client.ObjectKeyFromObject(exposure))
				origins.pendingSource = true
				origins.probeConfigurationPending = true
			case !errors.Is(err, origin.ErrInvalidOrigin):
				return origins, err
			}
			invalid[exposure.UID] = true
			continue
		}
		if hash != "" {
			origins.options.CAHashes[exposure.UID] = hash
			origins.bundles[hash] = bundle
		}
	}
	return origins, nil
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
			SourceHash:        route.SourceHash,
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

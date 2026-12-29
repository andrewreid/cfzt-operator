package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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
	forgetUntrackedIdentityLookups(ctx, exposures)
	invalid, conflicts := invalidTunnelHostnames(exposures)
	origins, err := r.resolveTunnelOrigins(ctx, exposures, invalid, tunnel, cfClient)
	if err != nil {
		return ctrl.Result{}, errors.Join(err, origins.pathAccessErr)
	}
	plan, err := tunnelconfig.Plan(exposures, tunnel.Status.Routes, origins.options)
	if err != nil {
		return ctrl.Result{}, errors.Join(err, origins.pathAccessErr)
	}

	desired := desiredTunnelCAs(plan.Routes, origins.bundles)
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
		if err := r.publishRouteWithdrawals(ctx, tunnel, cfClient, exposures, origins.options); err != nil {
			return ctrl.Result{}, errors.Join(stageErr, err, origins.pathAccessErr)
		}
	}
	if stageErr != nil {
		return ctrl.Result{}, errors.Join(stageErr, origins.pathAccessErr)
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
		err := r.setTunnelStatus(ctx, tunnel, tunnelID, tokenSecretName, false, ReasonWorkloadNotReady, "waiting for cloudflared to roll out origin CA bundles")
		if origins.pathAccessErr != nil {
			return ctrl.Result{}, errors.Join(err, origins.pathAccessErr)
		}
		return ctrl.Result{RequeueAfter: 10 * time.Second}, err
	}

	pathErr, err := r.publishCurrentTunnelPlan(ctx, tunnel, cfClient, exposures, origins, plan, hasExtraPaths)
	pathErr = errors.Join(origins.pathAccessErr, pathErr)
	if err == errTunnelPlanChanged && pathErr == nil {
		return ctrl.Result{RequeueAfter: immediateRequeueDelay}, nil
	} else if err != nil {
		return ctrl.Result{}, errors.Join(err, pathErr)
	}

	result := ctrl.Result{RequeueAfter: probeRequeue}
	if origins.pendingSource && (result.RequeueAfter == 0 || result.RequeueAfter > 30*time.Second) {
		result.RequeueAfter = 30 * time.Second
	}
	if origins.boundSource {
		result = refreshBoundSource(result)
	}
	if pathErr != nil {
		desired = desiredTunnelCAs(plan.Routes, origins.bundles)
	}
	if err := r.pruneTunnelCAs(ctx, tunnel, token, desired, probe); err != nil {
		if !errors.Is(err, errTunnelCAPruningPending) {
			return ctrl.Result{}, errors.Join(err, pathErr)
		}
		result.RequeueAfter = 10 * time.Second
	}
	result, err = r.finishTunnelPublication(ctx, tunnel, result, conflicts)
	if pathErr != nil {
		return ctrl.Result{}, errors.Join(err, pathErr)
	}
	return result, err
}

func desiredTunnelCAs(routes []tunnelconfig.Route, bundles map[string][]byte) map[string][]byte {
	desired := make(map[string][]byte)
	for _, route := range routes {
		// Serving routes still need the earlier immutable replica if their
		// source disappeared. Blocked routes stage CAs from current sources.
		if route.CAHash != "" && (!route.AccessBlocked || bundles[route.CAHash] != nil) {
			desired[route.CAHash] = bundles[route.CAHash]
		}
		for _, path := range route.PathOrigins {
			if path.CAHash != "" && (!route.AccessBlocked || bundles[path.CAHash] != nil) {
				desired[path.CAHash] = bundles[path.CAHash]
			}
		}
	}
	return desired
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
func (r *CloudflareTunnelReconciler) publishRouteWithdrawals(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, exposures []cfztv1alpha1.CloudflareExposure, desired tunnelconfig.PlanOptions) error {
	fallback, err := r.planVerifiedRouteWithdrawals(ctx, tunnel, cfClient, exposures, desired)
	if err != nil {
		return err
	}
	err = r.publishTunnelPlan(ctx, tunnel, cfClient, fallback, false, nil)
	_, err = r.recoverRejectedBypassRoutes(ctx, tunnel, cfClient, exposures, desired, fallback.Routes, err)
	return err
}

// A withdrawal can publish a changed path plan while its siblings still
// serve. Revalidate Access for those paths or block them, leaving exact
// replays and independent withdrawals free to proceed.
func (r *CloudflareTunnelReconciler) planVerifiedRouteWithdrawals(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, exposures []cfztv1alpha1.CloudflareExposure, desired tunnelconfig.PlanOptions) (*tunnelconfig.Result, error) {
	desired.PathAccess = maps.Clone(desired.PathAccess)
	for i := range exposures {
		exposure := &exposures[i]
		uid := exposure.UID
		plan, ok := desired.PathPlans[uid]
		plannedAccess := desired.PathAccess[uid]
		if !ok || desired.Invalid[uid] || desired.Withdrawn[uid] || plannedAccess.Blocked || !plan.HasUnavailableOrigins() ||
			!protectedPathExposure(exposure) {
			continue
		}
		if !r.verifyWithdrawalPathAccess(ctx, tunnel, cfClient, exposure, plannedAccess) {
			desired.PathAccess[uid] = tunnelconfig.PathAccess{Hash: plannedAccess.Hash, Blocked: true}
		}
	}
	return planRouteWithdrawals(tunnel, exposures, desired)
}

func (r *CloudflareTunnelReconciler) verifyWithdrawalPathAccess(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, expected *cfztv1alpha1.CloudflareExposure, planned tunnelconfig.PathAccess) bool {
	reader := r.tunnelReader()
	var current cfztv1alpha1.CloudflareExposure
	if err := reader.Get(ctx, client.ObjectKeyFromObject(expected), &current); err != nil ||
		current.UID != expected.UID || current.Generation != expected.Generation ||
		current.Spec.TunnelRef.Name != tunnel.Name || !current.DeletionTimestamp.IsZero() {
		return false
	}
	access, err := currentPathAccess(withFreshIdentityLookups(ctx), reader, cfClient, &current, tunnel, true)
	if err != nil || access.Blocked || !equality.Semantic.DeepEqual(access, planned) {
		return false
	}
	return verifyOpeningPathLease(ctx, cfClient, tunnel, &current, access) == nil
}

func planRouteWithdrawals(tunnel *cfztv1alpha1.CloudflareTunnel, exposures []cfztv1alpha1.CloudflareExposure, desired tunnelconfig.PlanOptions) (*tunnelconfig.Result, error) {
	replay := make(map[types.UID]bool, len(exposures))
	acceptedCAs := make(map[string]bool)
	for _, route := range tunnel.Status.Routes {
		if route.AccessBlocked {
			continue
		}
		acceptedCAs[route.CAHash] = true
		for _, path := range route.PathOrigins {
			acceptedCAs[path.CAHash] = true
		}
	}
	paths := make(map[types.UID]tunnelconfig.ExposurePlan)
	for _, exposure := range exposures {
		uid := exposure.UID
		replay[uid] = true
		plan, ok := desired.PathPlans[uid]
		if !ok || desired.Invalid[uid] || (!desired.PathAccess[uid].Blocked && !plan.HasUnavailableOrigins()) {
			continue
		}
		if !desired.PathAccess[uid].Blocked {
			plan = plan.WithAcceptedCAs(acceptedCAs)
		}
		paths[uid] = plan
		replay[uid] = false
	}
	return tunnelconfig.Plan(exposures, tunnel.Status.Routes, tunnelconfig.PlanOptions{
		Invalid: replay, Withdrawn: desired.Withdrawn, PathPlans: paths, PathAccess: desired.PathAccess, SourceHashes: desired.SourceHashes,
	})
}

func (r *CloudflareTunnelReconciler) publishCurrentTunnelPlan(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, exposures []cfztv1alpha1.CloudflareExposure, origins tunnelOriginResolution, plan *tunnelconfig.Result, forceWrite bool) (pathErr, err error) {
	check := func(willWrite bool) (*tunnelconfig.Result, error) {
		var err error
		pathErr, err = r.verifyTunnelProfilePlan(ctx, tunnel, cfClient, exposures, origins.options, plan.Routes, willWrite)
		if err != nil {
			if origins.needsWithdrawal(tunnel) {
				if withdrawalErr := r.publishRouteWithdrawals(ctx, tunnel, cfClient, exposures, origins.options); withdrawalErr != nil {
					return nil, errors.Join(err, withdrawalErr)
				}
			}
			return nil, err
		}
		if pathErr == nil {
			return nil, nil
		}
		// Verification deferred only individual paths. Use their accepted routes
		// and keep the desired routes for hosts whose verification succeeded.
		revised, err := tunnelconfig.Plan(exposures, tunnel.Status.Routes, origins.options)
		if err != nil {
			return nil, err
		}
		*plan = *revised
		return plan, nil
	}
	err = r.publishTunnelPlan(ctx, tunnel, cfClient, plan, forceWrite, check)
	recovered, err := r.recoverRejectedBypassRoutes(ctx, tunnel, cfClient, exposures, origins.options, plan.Routes, err)
	if recovered && err == nil {
		return pathErr, errTunnelPlanChanged
	}
	return pathErr, err
}

func (r *CloudflareTunnelReconciler) recoverRejectedBypassRoutes(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, exposures []cfztv1alpha1.CloudflareExposure, options tunnelconfig.PlanOptions, routes []tunnelconfig.Route, publishErr error) (bool, error) {
	if !errors.Is(publishErr, cloudflare.ErrAccessPending) {
		return false, publishErr
	}
	blocked, verifyErr := blockRejectedBypassRoutes(ctx, tunnel, cfClient, exposures, routes, options)
	if !blocked {
		return false, errors.Join(publishErr, verifyErr)
	}
	fallback, err := r.planVerifiedRouteWithdrawals(ctx, tunnel, cfClient, exposures, options)
	if err != nil {
		return false, errors.Join(publishErr, verifyErr, err)
	}
	if err := r.publishTunnelPlan(ctx, tunnel, cfClient, fallback, false, nil); err != nil {
		return false, errors.Join(publishErr, verifyErr, err)
	}
	return true, verifyErr
}

func (r *CloudflareTunnelReconciler) publishTunnelPlan(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, plan *tunnelconfig.Result, forceWrite bool, check func(bool) (*tunnelconfig.Result, error)) error {
	ingressDocHash, err := tunnelConfigurationHash(plan.Config)
	if err != nil {
		return err
	}
	hadPendingWrite := tunnel.Status.PendingIngressDocHash != ""
	shouldPublish := func(hash string) bool {
		return tunnel.Status.IngressDocHash != hash || hadPendingWrite || forceWrite
	}
	markPending := func(hash string) error {
		// The accepted document stays available for fallback even if the PUT
		// succeeds remotely and its response or the following status write fails.
		return r.setReady(ctx, tunnel, &tunnel.Status.Conditions, tunnel.Generation, false, ReasonIngressWritePending, "waiting for Cloudflare to confirm the ingress configuration", func() {
			tunnel.Status.PendingIngressDocHash = hash
		})
	}
	publish := shouldPublish(ingressDocHash)
	if publish {
		if err := markPending(ingressDocHash); err != nil {
			return err
		}
	}
	if check != nil {
		revised, err := check(publish)
		if err != nil {
			return err
		}
		if revised != nil {
			plan = revised
			ingressDocHash, err = tunnelConfigurationHash(plan.Config)
			if err != nil {
				return err
			}
			// Replacing a plan before the PUT only requires replaying the
			// accepted document if an earlier PUT might have reached Cloudflare.
			if !publish && shouldPublish(ingressDocHash) {
				// A verification error can replace a no-op with a changed
				// document. Verify serving paths with fresh remote inputs.
				verified, err := check(true)
				if err != nil {
					return err
				}
				if verified != nil {
					plan = verified
					ingressDocHash, err = tunnelConfigurationHash(plan.Config)
					if err != nil {
						return err
					}
				}
			}
			publish = shouldPublish(ingressDocHash)
			if publish && tunnel.Status.PendingIngressDocHash != ingressDocHash {
				if err := markPending(ingressDocHash); err != nil {
					return err
				}
			}
		}
	}
	if publish {
		invalidateTunnelRemoteSchedule(ctx)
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

var errTunnelPlanChanged = errors.New("exposure inputs changed before tunnel publication")

func (r *CloudflareTunnelReconciler) verifyTunnelProfilePlan(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, exposures []cfztv1alpha1.CloudflareExposure, options tunnelconfig.PlanOptions, routes []tunnelconfig.Route, willWrite bool) (pathErr, err error) {
	expected := make(map[types.UID]*cfztv1alpha1.CloudflareExposure, len(exposures))
	for i := range exposures {
		expected[exposures[i].UID] = &exposures[i]
	}
	accepted := make(map[types.UID]cfztv1alpha1.RouteStatus, len(tunnel.Status.Routes))
	for _, route := range tunnel.Status.Routes {
		accepted[route.ExposureUid] = route
	}
	var pathPlanChanged bool
	for _, route := range routes {
		if options.Invalid[route.ExposureUID] {
			continue
		}
		exposure := expected[route.ExposureUID]
		previous := accepted[route.ExposureUID]
		if len(route.PathOrigins) > 0 {
			if err := r.verifyTunnelPathRoute(ctx, tunnel, cfClient, exposure, route, options, willWrite); err == errTunnelPlanChanged {
				pathPlanChanged = true
			} else if err != nil {
				pathErr = errors.Join(pathErr, err)
			}
			continue
		}
		if !willWrite && (!profiledExposure(exposure) || (route.SourceHash == previous.SourceHash && route.Hash == previous.Hash)) {
			continue
		}
		if err := r.verifyTunnelProfileRoute(ctx, tunnel, exposure, route, options.Withdrawn); err != nil {
			return pathErr, err
		}
	}
	if pathPlanChanged {
		return pathErr, errTunnelPlanChanged
	}
	return pathErr, nil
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
		if len(exposure.Spec.Routes) > 0 || boundExposureSource(&exposure) || (exposure.Spec.SourceRef != nil && exposure.Spec.SourceRef.Kind == origin.HTTPRouteKind) {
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
	pathAccessErr             error
}

func (o tunnelOriginResolution) needsWithdrawal(tunnel *cfztv1alpha1.CloudflareTunnel) bool {
	if tunnel.Status.PendingIngressDocHash != "" && len(o.options.Withdrawn) > 0 {
		return true
	}
	for _, route := range tunnel.Status.Routes {
		uid := route.ExposureUid
		if o.options.Withdrawn[uid] {
			return true
		}
		access := o.options.PathAccess[uid]
		if access.Blocked && (!route.AccessBlocked || route.RoutesAccessHash != access.Hash) {
			return true
		}
		if plan, ok := o.options.PathPlans[uid]; ok && !route.AccessBlocked && plan.Hash != route.Hash && plan.HasUnavailableOrigins() {
			return true
		}
	}
	if tunnel.Status.PendingIngressDocHash != "" {
		for uid, plan := range o.options.PathPlans {
			if o.options.PathAccess[uid].Blocked || plan.HasUnavailableOrigins() {
				return true
			}
		}
	}
	return false
}

func (r *CloudflareTunnelReconciler) resolveTunnelOrigins(ctx context.Context, exposures []cfztv1alpha1.CloudflareExposure, invalid map[types.UID]bool, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client) (tunnelOriginResolution, error) {
	origins := tunnelOriginResolution{
		options: tunnelconfig.PlanOptions{
			CAHashes:     make(map[types.UID]string),
			SourceHashes: make(map[types.UID]string),
			Invalid:      invalid,
			Withdrawn:    make(map[types.UID]bool),
			PathPlans:    make(map[types.UID]tunnelconfig.ExposurePlan),
			PathAccess:   make(map[types.UID]tunnelconfig.PathAccess),
		},
		bundles: make(map[string][]byte),
	}
	reader := r.tunnelReader()
	for i := range exposures {
		exposure := &exposures[i]
		bound := boundExposureSource(exposure)
		routed := len(exposure.Spec.Routes) > 0
		if !exposure.DeletionTimestamp.IsZero() {
			if bound || routed {
				origins.options.Withdrawn[exposure.UID] = true
			}
			continue
		}
		if routed && !origins.resolvePathAccess(ctx, reader, cfClient, tunnel, exposure) {
			continue
		}
		if invalid[exposure.UID] && !bound {
			continue
		}
		if bound || exposure.Spec.SourceRef != nil {
			resolved, err := r.resolveTunnelExposureSource(ctx, reader, exposure, bound, &origins)
			if err != nil {
				return origins, err
			}
			if !resolved {
				continue
			}
		}
		if exposure.Spec.Hostname == "" || (invalid[exposure.UID] && !profiledExposure(exposure)) {
			continue
		}
		if routed {
			plan, bundles, err := resolveExposurePathPlan(ctx, reader, exposure)
			if errors.Is(err, origin.ErrInvalidOrigin) {
				origins.options.Withdrawn[exposure.UID] = true
				continue
			}
			if err != nil {
				return origins, err
			}
			origins.options.PathPlans[exposure.UID] = plan
			maps.Copy(origins.bundles, bundles)
			origins.pendingSource = origins.pendingSource || plan.HasUnavailableOrigins()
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

func (o *tunnelOriginResolution) resolvePathAccess(ctx context.Context, reader client.Reader, cfClient cloudflare.Client, tunnel *cfztv1alpha1.CloudflareTunnel, exposure *cfztv1alpha1.CloudflareExposure) bool {
	access, err := currentPathAccess(ctx, reader, cfClient, exposure, tunnel, !o.options.Invalid[exposure.UID])
	if err == nil && !o.options.Invalid[exposure.UID] {
		err = verifyOpeningPathLease(ctx, cfClient, tunnel, exposure, access)
		if errors.Is(err, errPromotionInputsChanged) {
			access = tunnelconfig.PathAccess{Hash: access.Hash, Blocked: true}
		}
	}
	if err != nil {
		if !access.Blocked {
			// Keep the accepted rules for this hostname while other hostnames
			// can still publish confirmed withdrawals.
			o.options.Invalid[exposure.UID] = true
			o.pathAccessErr = errors.Join(o.pathAccessErr, fmt.Errorf("resolve routed Access for %s: %w", client.ObjectKeyFromObject(exposure), err))
			return false
		}
		o.pendingSource = true
		logf.FromContext(ctx).V(1).Info("Routed Access is not ready", "exposure", client.ObjectKeyFromObject(exposure), "error", err.Error())
	}
	o.options.PathAccess[exposure.UID] = access
	return true
}

func (r *CloudflareTunnelReconciler) resolveTunnelExposureSource(ctx context.Context, reader client.Reader, exposure *cfztv1alpha1.CloudflareExposure, bound bool, origins *tunnelOriginResolution) (bool, error) {
	origins.boundSource = origins.boundSource || bound
	resolved, sourceHash, err := currentExposureOrigin(ctx, reader, r.GatewayAPI, exposure)
	if err != nil {
		invalidSource := errors.Is(err, origin.ErrInvalidOrigin)
		if profiledExposure(exposure) && !invalidSource {
			origins.probeConfigurationPending = true
		}
		if !invalidSource && !errors.Is(err, errExposureSourceDefaultsPending) {
			if !bound {
				return false, err
			}
			logf.FromContext(ctx).Error(err, "Unable to revalidate exposure dependencies", "exposure", client.ObjectKeyFromObject(exposure))
		}
		if bound && invalidSource {
			origins.options.Withdrawn[exposure.UID] = true
		}
		origins.pendingSource = true
		origins.options.Invalid[exposure.UID] = true
		return false, nil
	}
	exposure.Spec.Origin = resolved.Spec.Origin
	exposure.Spec.HealthCheck = resolved.Spec.HealthCheck
	exposure.Spec.Routes = resolved.Spec.Routes
	if sourceHash != "" {
		origins.options.SourceHashes[exposure.UID] = sourceHash
	}
	return true, nil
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
			FallbackReason:    route.FallbackReason,
			PathOrigins:       route.PathOrigins,
			AccessBlocked:     route.AccessBlocked,
			RoutesAccessHash:  route.RoutesAccessHash,
			AccessAppID:       route.AccessAppID,
			AccessBypass:      route.AccessBypass,
		})
	}

	tunnel.Status.IngressDocHash = ingressDocHash
	tunnel.Status.IngressObservedGeneration = tunnel.Generation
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

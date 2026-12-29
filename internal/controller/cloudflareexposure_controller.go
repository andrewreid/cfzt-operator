/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/naming"
	"github.com/andrewreid/cfzt-operator/internal/origin"
	"github.com/andrewreid/cfzt-operator/internal/ownership"
	"github.com/andrewreid/cfzt-operator/internal/readiness"
	"github.com/andrewreid/cfzt-operator/internal/tunnelconfig"
)

// CloudflareExposureReconciler reconciles a CloudflareExposure object.
type CloudflareExposureReconciler struct {
	Base
	APIReader              client.Reader
	HTTPRouteSourceEnabled bool
	GatewayAPI             GatewayAPIAvailability
	GateEvaluator          *readiness.Evaluator
	// SiteID is this operator process's stable identity at the coordinator.
	SiteID    string
	geoClock  func() time.Time
	schedules map[types.NamespacedName]*exposureSchedule
}

// +kubebuilder:rbac:groups=cfzt.reid.ee,resources=cloudflareexposures,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cfzt.reid.ee,resources=cloudflareexposures/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=cfzt.reid.ee,resources=cloudflareexposures/finalizers,verbs=update
// +kubebuilder:rbac:groups=cfzt.reid.ee,resources=cloudflaretunnels,verbs=get;list;watch
// +kubebuilder:rbac:groups=cfzt.reid.ee,resources=cloudflareaccesspolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=gatewayclasses;gateways;httproutes;tlsroutes,verbs=get;list;watch
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

func (r *CloudflareExposureReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, reconcileErr error) {
	defer func() {
		if reconcileErr != nil {
			delete(r.schedules, req.NamespacedName)
		}
	}()
	var exposure cfztv1alpha1.CloudflareExposure
	if err := r.exposureReader().Get(ctx, req.NamespacedName, &exposure); err != nil {
		if apierrors.IsNotFound(err) {
			delete(r.schedules, req.NamespacedName)
			deletePromotionMetrics(req.Namespace, req.Name)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !exposure.DeletionTimestamp.IsZero() {
		delete(r.schedules, req.NamespacedName)
		deletePromotionMetrics(req.Namespace, req.Name)
		return r.reconcileDelete(ctx, &exposure)
	}

	bound := boundExposureSource(&exposure)
	effectiveOrigin, sourceHash, defaulted, err := r.defaultFromSourceRef(ctx, &exposure)
	if err != nil {
		if bound && errors.Is(err, origin.ErrInvalidOrigin) {
			return r.rejectGatewaySource(ctx, &exposure, err)
		}
		if profiledExposure(&exposure) {
			return ctrl.Result{}, err
		}
		return r.rejectOrigin(ctx, &exposure, err)
	}
	if defaulted {
		return ctrl.Result{RequeueAfter: immediateRequeueDelay}, nil
	}

	reader := client.Reader(r.Client)
	if bound {
		reader = r.exposureReader()
	}
	resolved := exposure.DeepCopy()
	resolved.Spec.Origin = effectiveOrigin
	sourceHash, err = applyExposureProfile(ctx, reader, resolved, sourceHash)
	if err != nil {
		if errors.Is(err, errInvalidProfile) {
			return r.rejectGatewaySource(ctx, &exposure, err)
		}
		return ctrl.Result{}, err
	}
	return r.reconcileResolvedExposure(ctx, &exposure, resolved, reader, sourceHash)
}

func (r *CloudflareExposureReconciler) reconcileResolvedExposure(ctx context.Context, exposure, resolved *cfztv1alpha1.CloudflareExposure, reader client.Reader, sourceHash string) (ctrl.Result, error) {
	if exposure.Spec.Hostname == "" {
		return r.rejectOrigin(ctx, exposure, errors.New("hostname is required"))
	}
	var desiredRoute string
	var err error
	routed := len(resolved.Spec.Routes) > 0
	requiresConfirmation := routed
	if routed {
		reader = r.exposureReader()
		desiredRoute, err = resolvedExposureRouteHash(ctx, reader, resolved, sourceHash)
		if err != nil {
			if profiledExposure(exposure) && !errors.Is(err, origin.ErrInvalidOrigin) && !errors.Is(err, errInvalidProfile) {
				return ctrl.Result{}, err
			}
			return r.rejectOrigin(ctx, exposure, err)
		}
	} else {
		caHash, _, err := resolveExposureCA(ctx, reader, resolved)
		if err != nil {
			if errors.Is(err, errInvalidProfile) {
				return r.rejectGatewaySource(ctx, exposure, err)
			}
			if profiledExposure(exposure) {
				return ctrl.Result{}, err
			}
			return r.rejectOrigin(ctx, exposure, err)
		}
		rule, err := tunnelconfig.Rule(resolved.Spec.Hostname, resolved.Spec.Origin, caHash)
		if err != nil {
			return r.rejectOrigin(ctx, exposure, err)
		}
		desiredRoute = acceptedExposureRouteHash(tunnelconfig.HashRule(rule), sourceHash)
		requiresConfirmation = resolved.Spec.Origin.Protocol == "https" || rule.OriginRequest != nil
	}
	if profiledExposure(resolved) {
		ctx = context.WithValue(ctx, profileRouteHashKey{}, desiredRoute)
	}
	if conflict, err := r.hasDuplicateHostname(ctx, exposure); err != nil {
		return ctrl.Result{}, err
	} else if conflict {
		r.Recorder.Eventf(exposure, corev1.EventTypeWarning, EventHostnameConflict, "Hostname %s is claimed by more than one CloudflareExposure", exposure.Spec.Hostname)
		return r.setExposureStatusAndRequeue(ctx, resolved, exposure.Status.Cloudflare, ReasonHostnameConflict, "hostname is claimed by more than one CloudflareExposure")
	}

	// Validate-before-mutate: an Access-enabled wildcard Exposure must not overlap
	// an Access-enabled concrete Exposure (or vice-versa) on the same tunnel.
	// Cloudflare's subdomain match precedence between an overlapping wildcard and
	// concrete Access app is undocumented, so the operator fails closed rather than
	// risk routing auth to the wrong application. DNS-only / public wildcards with
	// concrete overrides stay supported (handled by builder ordering).
	if exposure.Spec.Access.Enabled {
		if conflict, err := r.hasAccessWildcardOverlap(ctx, exposure); err != nil {
			return ctrl.Result{}, err
		} else if conflict {
			r.Recorder.Eventf(exposure, corev1.EventTypeWarning, EventHostnameConflict, "Hostname %s overlaps an Access-enabled CloudflareExposure on tunnel %s", exposure.Spec.Hostname, exposure.Spec.TunnelRef.Name)
			return r.setExposureStatusAndRequeue(ctx, resolved, exposure.Status.Cloudflare, ReasonHostnameConflict, "wildcard hostname overlaps an Access-enabled CloudflareExposure on the same tunnel")
		}
	}
	if conflict, err := r.hasFailoverGroupConflict(ctx, exposure); err != nil {
		return ctrl.Result{}, err
	} else if conflict {
		r.Recorder.Eventf(exposure, corev1.EventTypeWarning, EventLeaseConflict, "spec.failover.group %q is used by more than one CloudflareExposure in this cluster", exposure.Spec.Failover.Group)
		return r.setExposureStatusAndRequeue(ctx, resolved, exposure.Status.Cloudflare, ReasonFailoverGroupConflict, "spec.failover.group is shared by more than one CloudflareExposure in this cluster")
	}

	if requiresReadyPromotionRoute(resolved) {
		reader = r.exposureReader()
	}
	result, err := r.reconcileExposureRoute(ctx, exposure, resolved, reader, desiredRoute, requiresConfirmation)
	if err == errRefreshIdentityProviders {
		// Scheduled reads may reuse earlier provider resolutions. Start the
		// remote pass again with fresh references before any coordinator write.
		result, err = r.reconcileExposureRoute(ctx, exposure, resolved, reader, desiredRoute, requiresConfirmation)
	}
	if err == errPromotionInputsChanged {
		return ctrl.Result{RequeueAfter: immediateRequeueDelay}, nil
	}
	return result, err
}

func (r *CloudflareExposureReconciler) reconcileExposureRoute(ctx context.Context, raw, exposure *cfztv1alpha1.CloudflareExposure, reader client.Reader, desiredRoute string, requiresConfirmation bool) (ctrl.Result, error) {
	bound := boundExposureSource(exposure)
	var tunnel cfztv1alpha1.CloudflareTunnel
	if err := reader.Get(ctx, types.NamespacedName{Name: exposure.Spec.TunnelRef.Name}, &tunnel); err != nil {
		return ctrl.Result{}, r.setExposureStatus(ctx, exposure, exposure.Status.Cloudflare, false, ReasonOriginInvalid, fmt.Sprintf("referenced CloudflareTunnel not found: %v", err))
	}
	cfClient, err := r.CloudflareClient(ctx, credentialsRefFromTunnel(&tunnel))
	if err != nil {
		return r.setExposureStatusAndRequeue(ctx, exposure, exposure.Status.Cloudflare, ReasonCredentialsMissing, err.Error())
	}
	if protectedPathExposure(exposure) && tunnel.Status.TunnelId == "" {
		return r.setExposureStatusAndRequeue(ctx, exposure, exposure.Status.Cloudflare, ReasonTunnelNotReady, "waiting for the referenced CloudflareTunnel identity")
	}
	if controllerutil.AddFinalizer(raw, naming.Finalizer) {
		before := raw.Spec.DeepCopy()
		if err := r.Update(ctx, raw); err != nil {
			return ctrl.Result{}, err
		}
		if !equality.Semantic.DeepEqual(before, &raw.Spec) {
			return ctrl.Result{}, errPromotionInputsChanged
		}
		exposure.ObjectMeta = raw.ObjectMeta
		exposure.Status = raw.Status
	}

	ctx = r.exposureReconcileWork(ctx, exposure, &tunnel, cfClient)
	previousRoute := exposure.Status.Cloudflare.PublicHostnameRouteHash
	publishedRoute := routeHashForExposure(&tunnel, exposure)
	var pathAccess *routedAccessPlan
	if protectedPathExposure(exposure) {
		scopeCtx := cloudflare.WithScope(ctx, exposureScope(exposure, tunnel.Status.TunnelId))
		apps, hash, err := routedAccessIntent(scopeCtx, r.exposureReader(), cfClient, exposure)
		result, done, err := r.prepareProtectedPathPublication(ctx, exposure, &tunnel, cfClient, desiredRoute, hash, err)
		if done || err != nil {
			return result, err
		}
		pathAccess = &routedAccessPlan{apps: apps, hash: hash}
	}
	if tunnel.Status.PendingIngressDocHash != "" {
		return r.waitForIngress(ctx, exposure, &tunnel, cfClient, publishedRoute, "waiting for the tunnel to confirm the ingress configuration")
	}
	routeReady := publishedRoute == desiredRoute
	if bound && (tunnel.Status.IngressDocHash == "" || !tunnel.DeletionTimestamp.IsZero()) {
		routeReady = false
	}
	// Keep the initial plain HTTP publication flow. Advanced origin behavior
	// and changes to an existing route require confirmation before DNS changes.
	if !routeReady && (bound || requiresReadyPromotionRoute(exposure) || requiresConfirmation || publishedRoute != "" || previousRoute != "") {
		return r.waitForIngress(ctx, exposure, &tunnel, cfClient, publishedRoute, waitingForIngressRoute)
	}
	exposure.Status.Cloudflare.PublicHostnameRouteHash = publishedRoute
	result, err := r.reconcilePublications(ctx, exposure, &tunnel, cfClient, routeReady, pathAccess)
	if bound && err == nil {
		result = refreshBoundSource(result)
	}
	return result, err
}

const waitingForIngressRoute = "waiting for the tunnel to publish the desired ingress route"

func (r *CloudflareExposureReconciler) rejectOrigin(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, err error) (ctrl.Result, error) {
	delete(r.schedules, client.ObjectKeyFromObject(exposure))
	if profiledExposure(exposure) {
		return r.rejectGatewaySource(ctx, exposure, err)
	}
	r.Recorder.Eventf(exposure, corev1.EventTypeWarning, EventOriginInvalid, "%v", err)
	if healthAware(exposure) {
		result, handled, decisionErr := r.renewGeographicOriginUnavailable(ctx, exposure, err.Error())
		if handled {
			return result, decisionErr
		}
	}
	return r.setExposureStatusAndRequeue(ctx, exposure, exposure.Status.Cloudflare, ReasonOriginInvalid, err.Error())
}

func (r *CloudflareExposureReconciler) rejectGatewaySource(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, err error) (ctrl.Result, error) {
	delete(r.schedules, client.ObjectKeyFromObject(exposure))
	reason := ReasonOriginInvalid
	if errors.Is(err, errInvalidProfile) {
		reason = ReasonProfileInvalid
	}
	if profiledExposure(exposure) {
		// Invalid dependencies no longer have an effective profile snapshot.
		ctx = context.WithValue(ctx, profileRouteHashKey{}, "")
	}
	r.Recorder.Eventf(exposure, corev1.EventTypeWarning, reason, "%v", err)
	statusErr := r.updateExposurePublication(ctx, exposure, false, reason, err.Error(), func(latest *cfztv1alpha1.CloudflareExposure) {
		latest.Status.Cloudflare.PublicHostnameRouteHash = ""
		latest.Status.Promotion = nil
		if latest.Spec.Failover != nil {
			if profiledExposure(latest) {
				latest.Status.Failover = r.failoverStatus(latest, roleUnknown, nil)
				r.recordFailoverStatus(latest, latest.Status.Failover, false)
			} else {
				latest.Status.Failover.Role = roleUnknown
				latest.Status.Failover.HealthDecision = ""
			}
		}
	})
	return ctrl.Result{RequeueAfter: 30 * time.Second}, statusErr
}

func (r *CloudflareExposureReconciler) reconcilePublications(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, routeReady bool, pathAccess *routedAccessPlan) (ctrl.Result, error) {
	scope := exposureScope(exposure, tunnel.Status.TunnelId)
	ctx = cloudflare.WithScope(ctx, scope)
	work := scheduledExposureWork(ctx)
	var leaseRequeue ctrl.Result
	var remote *cloudflare.FailoverState
	var promotion *promotionEvaluation
	var desired []desiredAccessApplication
	if exposure.Spec.Failover != nil {
		evaluation := r.evaluatePromotion(ctx, cfClient, exposure, tunnel, routeReady, pathAccess)
		if protectedPathExposure(exposure) && evaluation.accessErr != nil && !invalidRoutedAccessIntent(evaluation.accessErr) {
			return r.retryRoutedIdentityProviderLookup(ctx, exposure, tunnel, cfClient, evaluation.accessErr)
		}
		promotion = &evaluation
		desired = evaluation.apps
		if work != nil && evaluation.accessErr == nil && routeReady {
			work.setIntent(exposure, desired, pathAccess)
		}
		state, result, err := r.reconcileFailoverRole(ctx, exposure, tunnel, cfClient, promotion)
		if state == nil || err != nil {
			return result, err
		}
		leaseRequeue = result
		proceed, result, err := r.checkFailoverPublication(ctx, exposure, tunnel, cfClient, state, promotion, leaseRequeue)
		if !proceed {
			return result, err
		}
		scope.Generation = state.Generation
		scope.ConfigurationFingerprint = promotion.status.ConfigurationFingerprint
		ctx = cloudflare.WithScope(ctx, scope)
		remote = state
	} else {
		if tunnel.Status.TunnelId == "" {
			return r.setExposureStatusAndRequeue(ctx, exposure, exposure.Status.Cloudflare, ReasonTunnelNotReady, "referenced CloudflareTunnel has no tunnel ID")
		}
		if pathAccess != nil {
			desired = pathAccess.apps
		} else if exposure.Spec.Access.Enabled {
			var err error
			desired, err = r.desiredAccessApplications(ctx, cfClient, exposure)
			if err != nil {
				return r.reportDesiredAccessError(ctx, exposure, exposure.Status.Cloudflare, err)
			}
		}
		if work != nil {
			work.setIntent(exposure, desired, pathAccess)
			if routeReady && work.publicationCurrent(exposure, tunnel) {
				cloudflare.RecordCoordinatorCacheHit(cloudflare.CoordinatorCacheExposurePublication, exposureScopeKind, r.SiteID)
				return work.refreshAfter(), nil
			}
		}
		if err := requireFreshIdentityLookups(ctx); err != nil {
			return ctrl.Result{}, err
		}
		if !exposure.Spec.Access.Enabled || !tunnel.Spec.Dns.Manage {
			state, err := cfClient.Failover().Inspect(ctx, cloudflare.FailoverInput{SiteID: r.SiteID})
			if err != nil {
				return ctrl.Result{}, fmt.Errorf("inspect exposure publications: %w", err)
			}
			remote = state
		}
	}
	if work != nil {
		cloudflare.RecordCoordinatorCacheMiss(cloudflare.CoordinatorCacheExposurePublication, exposureScopeKind, r.SiteID)
	}
	if boundExposureSource(exposure) {
		if ok, requeue, err := r.verifyBoundPublication(ctx, exposure, tunnel); !ok {
			return requeue, err
		}
	}
	return r.applyExposurePublications(ctx, exposure, tunnel, cfClient, routeReady, remote, promotion, leaseRequeue, pathAccess, desired)
}

func (r *CloudflareExposureReconciler) checkFailoverPublication(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, state *cloudflare.FailoverState, promotion *promotionEvaluation, leaseRequeue ctrl.Result) (bool, ctrl.Result, error) {
	if promotion.accessErr != nil {
		result, err := r.reportDesiredAccessError(ctx, exposure, exposure.Status.Cloudflare, promotion.accessErr)
		return false, exposureRequeue(result, leaseRequeue), err
	}
	if promotion.status.ConfigurationFingerprint == "" ||
		(state.MatchRequired && !requiresConfigurationMatch(exposure)) ||
		(state.ConfigurationResult != cloudflare.ConfigurationMatch && state.ConfigurationResult != cloudflare.ConfigurationPending) {
		reason := promotion.status.ConfigurationReason
		return false, leaseRequeue, r.setExposureStatus(ctx, exposure, exposure.Status.Cloudflare, false, reason, configurationMessage(reason))
	}
	work := scheduledExposureWork(ctx)
	if currentFailoverPublication(work, exposure, tunnel, state, promotion) {
		cloudflare.RecordCoordinatorCacheHit(cloudflare.CoordinatorCacheExposurePublication, exposureScopeKind, r.SiteID)
		return false, exposureRequeue(leaseRequeue, work.refreshAfter()), nil
	}
	if healthAware(exposure) {
		return r.geographicPublicationPreflight(ctx, cfClient, exposure, tunnel, state, promotion, leaseRequeue)
	}
	return true, leaseRequeue, nil
}

func (r *CloudflareExposureReconciler) verifyBoundPublication(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel) (bool, ctrl.Result, error) {
	err := r.verifyGatewayPublicationRoute(ctx, exposure, tunnel)
	if err == nil {
		return true, ctrl.Result{}, nil
	}
	if errors.Is(err, origin.ErrInvalidOrigin) {
		result, statusErr := r.rejectGatewaySource(ctx, exposure, err)
		return false, result, statusErr
	}
	statusErr := r.setExposureStatus(ctx, exposure, exposure.Status.Cloudflare, false, ReasonTunnelNotReady, waitingForIngressRoute)
	if errors.Is(err, errPromotionInputsChanged) {
		return false, ctrl.Result{RequeueAfter: immediateRequeueDelay}, statusErr
	}
	return false, ctrl.Result{}, errors.Join(err, statusErr)
}

func (r *CloudflareExposureReconciler) applyExposurePublications(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, routeReady bool, remote *cloudflare.FailoverState, promotion *promotionEvaluation, leaseRequeue ctrl.Result, pathAccess *routedAccessPlan, desired []desiredAccessApplication) (ctrl.Result, error) {
	status := exposure.Status.Cloudflare
	if pathAccess != nil {
		result, err := r.reconcileProtectedPathPublication(ctx, exposure, tunnel, cfClient, remote, promotion, leaseRequeue, *pathAccess)
		return exposureRequeue(result, leaseRequeue), err
	}
	checkAccess := exposure.Spec.Access.Enabled || len(status.AccessApplications) > 0 || (remote != nil && remote.AccessClaimed)
	checkDNS := tunnel.Spec.Dns.Manage || status.DnsRecordId != "" || (remote != nil && remote.DNSClaimed)
	if exposure.Spec.Access.Enabled {
		// The ownership read can discover authentication settings written by
		// a former primary that this site has never recorded in status.
		readCtx := ctx
		ctx = context.WithValue(ctx, publicationWriteCheckKey{}, func() error {
			if !hasManagedApplicationAuthentication(desired, status.AccessApplications) {
				return nil
			}
			return r.verifyAccessAuthenticationInputs(withFreshIdentityLookups(readCtx), cfClient, exposure, tunnel, desired)
		})
	}
	result, done, err := r.reconcileExposureAccess(ctx, exposure, cfClient, &status, checkAccess, desired)
	if done || err != nil {
		return exposureRequeue(result, leaseRequeue), err
	}
	if healthAware(exposure) && !promotion.geoHealthExpiry.After(r.promotionTime()) {
		return leaseRequeue, r.setExposureStatus(ctx, exposure, status, false, ReasonFailoverHealthUnknown, messageGeographicHealthUnknown)
	}
	if profiledExposure(exposure) && checkAccess && checkDNS {
		// Access reconciliation may take time or change the applications on the
		// hostname. Recheck the profile binding before publishing managed DNS.
		if ok, requeue, err := r.verifyBoundPublication(ctx, exposure, tunnel); !ok {
			return requeue, err
		}
	}

	result, done, err = r.reconcileExposureDNS(ctx, exposure, tunnel, cfClient, &status, checkDNS, desired)
	if done || err != nil {
		return exposureRequeue(result, leaseRequeue), err
	}

	if !routeReady || !exposureAccessReady(exposure, status) || (tunnel.Spec.Dns.Manage && status.DnsRecordId == "") {
		logf.FromContext(ctx).V(1).Info("CloudflareExposure waiting for tunnel route", "hostname", exposure.Spec.Hostname)
		return leaseRequeue, r.setExposureStatus(ctx, exposure, status, false, ReasonTunnelNotReady, waitingForIngressRoute)
	}
	if promotion != nil {
		return r.confirmPromotion(ctx, exposure, tunnel, cfClient, status, remote, promotion, leaseRequeue)
	}
	if message := unavailablePathOrigins(tunnel, exposure); message != "" {
		return leaseRequeue, r.setExposureStatus(ctx, exposure, status, false, ReasonOriginInvalid, message)
	}
	return r.completeExposurePublication(ctx, exposure, status, leaseRequeue)
}

func exposureRequeue(result, leaseRequeue ctrl.Result) ctrl.Result {
	if leaseRequeue.RequeueAfter > 0 && (result.RequeueAfter == 0 || leaseRequeue.RequeueAfter < result.RequeueAfter) {
		return leaseRequeue
	}
	return result
}

func exposureAccessReady(exposure *cfztv1alpha1.CloudflareExposure, status cfztv1alpha1.ExposureCloudflareStatus) bool {
	if !exposure.Spec.Access.Enabled {
		return true
	}
	if len(status.AccessApplications) == 0 || len(status.AccessApplications) != len(effectiveAccessTargets(exposure)) {
		return false
	}
	for _, app := range status.AccessApplications {
		if app.AppID == "" || app.CanonicalDomainHash == "" || app.PolicyHash == "" {
			return false
		}
	}
	return true
}

func (r *CloudflareExposureReconciler) reconcileExposureAccess(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, cfClient cloudflare.Client, status *cfztv1alpha1.ExposureCloudflareStatus, checkAccess bool, desired []desiredAccessApplication) (ctrl.Result, bool, error) {
	if !checkAccess {
		return ctrl.Result{}, false, nil
	}
	if exposure.Spec.Access.Enabled {
		apps, err := cfClient.AccessApplications().List(ctx, exposure.Spec.Hostname)
		if err != nil {
			return ctrl.Result{}, true, err
		}
		owned, err := prepareOwnedAccessApplications(exposure.Spec.Hostname, exposureOwner(exposure), desired, apps)
		if err != nil {
			switch {
			case errors.Is(err, errHostnameConflict):
				r.Recorder.Eventf(exposure, corev1.EventTypeWarning, EventHostnameConflict, "Access application hostname conflict for %s", exposure.Spec.Hostname)
				result, statusErr := r.setExposureStatusAndRequeue(ctx, exposure, *status, ReasonHostnameConflict, err.Error())
				return result, true, statusErr
			case errors.Is(err, errForeignResource):
				result, statusErr := r.setExposureStatusAndRequeue(ctx, exposure, *status, ReasonForeignResource, err.Error())
				return result, true, statusErr
			default:
				return ctrl.Result{}, true, err
			}
		}
		applyManagedAuthentication(desired, owned, status.AccessApplications, false)
		statuses, err := r.reconcileOwnedAccessApplications(ctx, exposure, cfClient, desired, owned)
		if err != nil {
			if errors.Is(err, errPromotionInputsChanged) {
				return ctrl.Result{}, true, err
			}
			status.AccessApplications = retainManagedAuthentication(statuses, status.AccessApplications)
			if statusErr := r.setExposureStatus(ctx, exposure, *status, false, ReasonAccessAppPending, err.Error()); statusErr != nil {
				return ctrl.Result{}, true, statusErr
			}
			return ctrl.Result{}, true, err
		}
		status.AccessApplications = statuses
		return ctrl.Result{}, false, nil
	}
	deleted, err := r.deleteAccessApplications(ctx, exposure, cfClient, status.AccessApplications, false)
	if err != nil {
		return ctrl.Result{}, true, err
	}
	if deleted {
		r.Recorder.Eventf(exposure, corev1.EventTypeNormal, EventDeletedAccessApp, "Deleted Cloudflare Access application(s) for %s", exposure.Spec.Hostname)
	}
	status.AccessApplications = nil
	return ctrl.Result{}, false, nil
}

func (r *CloudflareExposureReconciler) reportDesiredAccessError(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, status cfztv1alpha1.ExposureCloudflareStatus, err error) (ctrl.Result, error) {
	switch {
	case errors.Is(err, errHostnameConflict):
		r.Recorder.Eventf(exposure, corev1.EventTypeWarning, EventHostnameConflict, "Access application hostname conflict for %s", exposure.Spec.Hostname)
		result, statusErr := r.setExposureStatusAndRequeue(ctx, exposure, status, ReasonHostnameConflict, err.Error())
		return result, statusErr
	case errors.Is(err, errAccessApplicationsUnsupported):
		return ctrl.Result{}, r.setExposureStatus(ctx, exposure, status, false, ReasonAccessApplicationsUnsupported, err.Error())
	case identityProviderLookupDenied(err):
		ready := meta.FindStatusCondition(exposure.Status.Conditions, ConditionPublicationReady)
		if ready != nil && ready.Status == metav1.ConditionTrue && ready.ObservedGeneration == exposure.Generation {
			return ctrl.Result{}, err
		}
		result, statusErr := r.setExposureStatusAndRequeue(ctx, exposure, status, ReasonIdentityProvidersUnresolved, messageIdentityProviderLookupDenied)
		return result, statusErr
	case errors.Is(err, errIdentityProvidersUnresolved):
		result, statusErr := r.setExposureStatusAndRequeue(ctx, exposure, status, ReasonIdentityProvidersUnresolved, err.Error())
		return result, statusErr
	case errors.Is(err, errPolicyNotFound):
		return ctrl.Result{}, r.setExposureStatus(ctx, exposure, status, false, ReasonPolicyNotFound, err.Error())
	case errors.Is(err, errPolicyNotReady):
		if statusErr := r.setExposureStatus(ctx, exposure, status, false, ReasonPolicyNotReady, err.Error()); statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	case errors.Is(err, errForeignResource):
		result, statusErr := r.setExposureStatusAndRequeue(ctx, exposure, status, ReasonForeignResource, err.Error())
		return result, statusErr
	default:
		return ctrl.Result{}, err
	}
}

func (r *CloudflareExposureReconciler) reconcileExposureDNS(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, status *cfztv1alpha1.ExposureCloudflareStatus, checkDNS bool, desired []desiredAccessApplication) (ctrl.Result, bool, error) {
	if !checkDNS {
		return ctrl.Result{}, false, nil
	}
	if tunnel.Spec.Dns.Manage {
		record, action, err := r.reconcileDNS(ctx, exposure, tunnel, cfClient, *status, desired)
		if err != nil {
			if errors.Is(err, errPromotionInputsChanged) {
				return ctrl.Result{RequeueAfter: immediateRequeueDelay}, true, err
			}
			if errors.Is(err, cloudflare.ErrAccessPending) {
				status.DnsRecordId = ""
				statusErr := r.setExposureStatus(ctx, exposure, *status, false, ReasonAccessPending, "Waiting for Cloudflare Access enforcement before publishing managed DNS")
				return ctrl.Result{RequeueAfter: 5 * time.Second}, true, statusErr
			}
			if errors.Is(err, errHostnameConflict) {
				r.Recorder.Eventf(exposure, corev1.EventTypeWarning, EventHostnameConflict, "DNS hostname conflict for %s", exposure.Spec.Hostname)
				result, statusErr := r.setExposureStatusAndRequeue(ctx, exposure, *status, ReasonHostnameConflict, err.Error())
				return result, true, statusErr
			}
			if errors.Is(err, errForeignResource) {
				result, statusErr := r.setExposureStatusAndRequeue(ctx, exposure, *status, ReasonForeignResource, err.Error())
				return result, true, statusErr
			}
			return ctrl.Result{}, true, r.setExposureStatusAndBackoff(ctx, exposure, *status, err.Error())
		}
		status.DnsRecordId = record.ID
		switch action {
		case dnsReconcileCreated:
			r.Recorder.Eventf(exposure, corev1.EventTypeNormal, EventCreatedDNSRecord, "Created Cloudflare DNS CNAME record %s for %s -> %s", record.ID, exposure.Spec.Hostname, record.Content)
		case dnsReconcileUpdated:
			r.Recorder.Eventf(exposure, corev1.EventTypeNormal, EventUpdatedDNSRecord, "Updated Cloudflare DNS CNAME record %s for %s -> %s", record.ID, exposure.Spec.Hostname, record.Content)
		}
		return ctrl.Result{}, false, nil
	}
	deleted, err := r.deleteOwnedDNSIfPresent(ctx, exposure, cfClient)
	if err != nil {
		return ctrl.Result{}, true, err
	}
	if deleted {
		r.Recorder.Eventf(exposure, corev1.EventTypeNormal, EventDeletedDNSRecord, "Deleted Cloudflare DNS CNAME record for %s", exposure.Spec.Hostname)
	}
	status.DnsRecordId = ""
	return ctrl.Result{}, false, nil
}

type dnsReconcileAction string

const (
	dnsReconcileUnchanged dnsReconcileAction = "unchanged"
	dnsReconcileCreated   dnsReconcileAction = "created"
	dnsReconcileUpdated   dnsReconcileAction = "updated"
)

var (
	errHostnameConflict              = errors.New("hostname conflict")
	errForeignResource               = errors.New("foreign resource")
	errAccessApplicationsUnsupported = errors.New("access applications unsupported")
	errPolicyNotFound                = errors.New("policy not found")
	errPolicyNotReady                = errors.New("policy not ready")
)

type desiredAccessApplication struct {
	spec              cfztv1alpha1.AccessApplicationTarget
	input             cloudflare.AccessApplicationInput
	canonicalDomains  []string
	bypassPolicyUUIDs []string
}

type ownedAccessApplication struct {
	app              cloudflare.AccessApplication
	canonicalDomains []string
}

func (r *CloudflareExposureReconciler) desiredAccessApplications(ctx context.Context, cfClient cloudflare.Client, exposure *cfztv1alpha1.CloudflareExposure) ([]desiredAccessApplication, error) {
	if protectedPathExposure(exposure) {
		applications, _, err := routedAccessIntent(ctx, r.exposureReader(), cfClient, exposure)
		return applications, err
	}
	applications, err := r.desiredAccessPolicyApplications(ctx, exposure)
	if err != nil {
		return nil, err
	}
	if err := resolveAccessAuthentication(ctx, cfClient, exposure, applications); err != nil {
		return nil, err
	}
	return applications, nil
}

func (r *CloudflareExposureReconciler) desiredAccessPolicyApplications(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure) ([]desiredAccessApplication, error) {
	if protectedPathExposure(exposure) {
		applications, _, err := buildRoutedAccessIntent(ctx, r.exposureReader(), exposure, nil)
		return applications, err
	}
	if !exposure.Spec.Access.Enabled {
		return nil, nil
	}
	return buildAccessApplications(exposure, effectiveAccessTargets(exposure), func(bindings []cfztv1alpha1.AccessApplicationPolicyBinding) ([]string, error) {
		return r.resolveAccessPolicyUUIDs(ctx, bindings)
	})
}

func buildAccessApplications(exposure *cfztv1alpha1.CloudflareExposure, targets []cfztv1alpha1.AccessApplicationTarget, resolve func([]cfztv1alpha1.AccessApplicationPolicyBinding) ([]string, error)) ([]desiredAccessApplication, error) {
	if len(targets) == 0 {
		return nil, fmt.Errorf("%w: access.enabled=true requires non-empty access.applications[]", errAccessApplicationsUnsupported)
	}
	apps := append([]cfztv1alpha1.AccessApplicationTarget(nil), targets...)
	sort.Slice(apps, func(i, j int) bool { return apps[i].Name < apps[j].Name })
	seenCoverage := make(map[string]string, len(apps))
	desired := make([]desiredAccessApplication, 0, len(apps))
	routed := protectedPathExposure(exposure)
	for _, appSpec := range apps {
		if !routed && hasAccessBypass(appSpec.Policies) {
			return nil, fmt.Errorf("%w: bypass bindings require routed Access", errAccessApplicationsUnsupported)
		}
		policyUUIDs, err := resolve(appSpec.Policies)
		if err != nil {
			return nil, err
		}
		domains, coverage, err := desiredAccessApplicationDomains(exposure.Spec.Hostname, appSpec.Name, appSpec.Domains, seenCoverage)
		if err != nil {
			return nil, err
		}
		public := routed && len(appSpec.Policies) == 0
		if !public && appSpec.Authentication == nil {
			appSpec.Authentication = exposure.Spec.Access.Authentication
		}
		if err := validateAccessAuthentication(appSpec.Authentication); err != nil {
			return nil, fmt.Errorf("%w: access application %q: %w", errAccessApplicationsUnsupported, appSpec.Name, err)
		}
		var bypassPolicyUUIDs []string
		for i, binding := range appSpec.Policies {
			if binding.Bypass {
				bypassPolicyUUIDs = append(bypassPolicyUUIDs, policyUUIDs[i])
			}
		}
		desired = append(desired, desiredAccessApplication{
			spec: appSpec,
			input: cloudflare.AccessApplicationInput{
				Name:        desiredAccessApplicationName(exposure, appSpec.Name),
				Domains:     domains,
				PolicyUUIDs: policyUUIDs,
				Tags:        exposureOwner(exposure).Tags(),
				Public:      public,
			},
			canonicalDomains:  coverage,
			bypassPolicyUUIDs: bypassPolicyUUIDs,
		})
	}
	return desired, nil
}

func desiredAccessApplicationDomains(hostname, appName string, domains []cfztv1alpha1.AccessApplicationDomain, seen map[string]string) ([]string, []string, error) {
	if len(domains) == 0 {
		return nil, nil, fmt.Errorf("%w: access application %q must define at least one domain", errAccessApplicationsUnsupported, appName)
	}
	ordered := make([]string, 0, len(domains))
	coverage := make([]string, 0, len(domains))
	local := make(map[string]struct{}, len(domains))
	for _, domain := range domains {
		raw := string(domain)
		canonical, err := canonicalAccessApplicationDomain(hostname, raw)
		if err != nil {
			return nil, nil, err
		}
		if _, ok := local[canonical]; ok {
			return nil, nil, fmt.Errorf("%w: access application %q duplicates canonical coverage %q", errHostnameConflict, appName, canonical)
		}
		if other, ok := seen[canonical]; ok {
			return nil, nil, fmt.Errorf("%w: access applications %q and %q both cover %q", errHostnameConflict, other, appName, canonical)
		}
		local[canonical] = struct{}{}
		seen[canonical] = appName
		ordered = append(ordered, raw)
		coverage = append(coverage, canonical)
	}
	return ordered, sortedCopy(coverage), nil
}

func canonicalAccessApplicationDomain(hostname, domain string) (string, error) {
	if domain == "" {
		return "", fmt.Errorf("%w: access.applications[].domains contains an empty value", errAccessApplicationsUnsupported)
	}
	if strings.Contains(domain, "://") || strings.ContainsAny(domain, "?#:") {
		return "", fmt.Errorf("%w: access.applications[].domains value %q must be a hostname path under %s", errAccessApplicationsUnsupported, domain, hostname)
	}
	if domain != hostname && !strings.HasPrefix(domain, hostname+"/") {
		return "", fmt.Errorf("%w: access.applications[].domains value %q must equal %s or start with %s/", errAccessApplicationsUnsupported, domain, hostname, hostname)
	}
	if domain == hostname+"/*" {
		return hostname, nil
	}
	return domain, nil
}

func prepareOwnedAccessApplications(hostname string, owner ownership.Owner, desired []desiredAccessApplication, apps []cloudflare.AccessApplication) ([]ownedAccessApplication, error) {
	desiredCoverage := make(map[string]struct{})
	for _, app := range desired {
		for _, domain := range app.canonicalDomains {
			desiredCoverage[domain] = struct{}{}
		}
	}
	owned := make([]ownedAccessApplication, 0, len(apps))
	for _, app := range apps {
		appCoverage := accessApplicationCoverage(hostname, app)
		if !owner.MatchesTags(app.Tags) {
			for _, domain := range appCoverage {
				if _, ok := desiredCoverage[domain]; ok {
					return nil, fmt.Errorf("%w: Access application %s for hostname %s", errHostnameConflict, app.ID, hostname)
				}
			}
			continue
		}
		owned = append(owned, ownedAccessApplication{app: app, canonicalDomains: appCoverage})
	}
	return owned, nil
}

func accessApplicationCoverage(hostname string, app cloudflare.AccessApplication) []string {
	seen := make(map[string]struct{})
	coverage := make([]string, 0, len(app.Domains)+1)
	add := func(domain string) {
		canonical, ok := canonicalLiveAccessApplicationDomain(hostname, domain)
		if !ok {
			return
		}
		if _, ok := seen[canonical]; ok {
			return
		}
		seen[canonical] = struct{}{}
		coverage = append(coverage, canonical)
	}
	if app.Domain != "" {
		add(app.Domain)
	}
	for _, domain := range app.Domains {
		add(domain)
	}
	return sortedCopy(coverage)
}

func canonicalLiveAccessApplicationDomain(hostname, domain string) (string, bool) {
	if domain == "" {
		return "", false
	}
	if domain != hostname && !strings.HasPrefix(domain, hostname+"/") {
		return "", false
	}
	if domain == hostname+"/*" {
		return hostname, true
	}
	return domain, true
}

func accessApplicationCoverageKey(domains []string) string {
	if len(domains) == 0 {
		return ""
	}
	return strings.Join(sortedCopy(domains), "\x00")
}

func (r *CloudflareExposureReconciler) reconcileOwnedAccessApplications(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, cfClient cloudflare.Client, desired []desiredAccessApplication, owned []ownedAccessApplication) ([]cfztv1alpha1.ExposureAccessApplicationStatus, error) {
	statuses := make([]cfztv1alpha1.ExposureAccessApplicationStatus, 0, len(desired))
	matched := make(map[string]struct{}, len(desired))
	byName := make(map[string]ownedAccessApplication, len(owned))
	byCoverage := make(map[string]ownedAccessApplication, len(owned))
	for _, app := range owned {
		byName[app.app.Name] = app
		byCoverage[accessApplicationCoverageKey(app.canonicalDomains)] = app
	}
	applications := cfClient.AccessApplications()
	trackAuthentication := applications.TracksAuthenticationOwnership()
	routed := protectedPathExposure(exposure)
	if routed {
		// Reserve applications by coverage before changing their logical names.
		// Remove obsolete coverage while blocked so a moved or multi-domain app
		// cannot conflict with a new app targeting one of its former domains.
		for _, want := range desired {
			if live, ok := byCoverage[accessApplicationCoverageKey(want.canonicalDomains)]; ok {
				matched[live.app.ID] = struct{}{}
			}
		}
		if err := r.deleteUnmatchedAccessApplications(ctx, exposure, cfClient, owned, matched); err != nil {
			return statuses, err
		}
	}
	for _, want := range desired {
		live, ok := byName[want.input.Name]
		if routed || !ok {
			live, ok = byCoverage[accessApplicationCoverageKey(want.canonicalDomains)]
		}
		if ok {
			matched[live.app.ID] = struct{}{}
			if accessApplicationMatchesDesired(live.app, want.input, trackAuthentication) {
				statuses = append(statuses, accessApplicationStatusFrom(want.spec.Name, &live.app, expectedAccessAuthentication(want.input) != nil))
				continue
			}
			if err := checkPublicationWrite(ctx); err != nil {
				return statuses, err
			}
			updated, err := applications.Update(ctx, live.app.ID, want.input)
			if err != nil {
				return statuses, err
			}
			auth := expectedAccessAuthentication(want.input)
			if !accessAuthenticationMatches(updated.Authentication, auth) {
				return statuses, fmt.Errorf("access application %q did not confirm the desired authentication", want.spec.Name)
			}
			r.Recorder.Eventf(exposure, corev1.EventTypeNormal, EventUpdatedAccessApp, "Updated Cloudflare Access application %s for %s", updated.ID, exposure.Spec.Hostname)
			statuses = append(statuses, accessApplicationStatusFrom(want.spec.Name, updated, auth != nil))
			continue
		}
		if err := checkPublicationWrite(ctx); err != nil {
			return statuses, err
		}
		created, err := applications.Create(ctx, want.input)
		if err != nil {
			return statuses, err
		}
		if !accessAuthenticationMatches(created.Authentication, want.input.Authentication) {
			return statuses, fmt.Errorf("access application %q did not confirm the desired authentication", want.spec.Name)
		}
		r.Recorder.Eventf(exposure, corev1.EventTypeNormal, EventCreatedAccessApp, "Created Cloudflare Access application %s for %s", created.ID, exposure.Spec.Hostname)
		statuses = append(statuses, accessApplicationStatusFrom(want.spec.Name, created, want.input.Authentication != nil))
	}
	if !routed {
		if err := r.deleteUnmatchedAccessApplications(ctx, exposure, cfClient, owned, matched); err != nil {
			return statuses, err
		}
	}
	return statuses, nil
}

func (r *CloudflareExposureReconciler) deleteUnmatchedAccessApplications(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, cfClient cloudflare.Client, owned []ownedAccessApplication, matched map[string]struct{}) error {
	for _, app := range owned {
		if _, ok := matched[app.app.ID]; ok {
			continue
		}
		if err := checkPublicationWrite(ctx); err != nil {
			return err
		}
		if err := cfClient.AccessApplications().Delete(ctx, app.app.ID); err != nil && !errors.Is(err, cloudflare.ErrNotFound) {
			return err
		}
		r.Recorder.Eventf(exposure, corev1.EventTypeNormal, EventDeletedAccessApp, "Deleted Cloudflare Access application %s for %s", app.app.ID, exposure.Spec.Hostname)
	}
	return nil
}

func (r *CloudflareExposureReconciler) resolveAccessPolicyUUIDs(ctx context.Context, policies []cfztv1alpha1.AccessApplicationPolicyBinding) ([]string, error) {
	uuids := make([]string, 0, len(policies))
	for _, policy := range policies {
		uuid, err := r.resolveAccessPolicyUUID(ctx, policy.PolicyRef)
		if err != nil {
			return nil, err
		}
		uuids = append(uuids, uuid)
	}
	return uuids, nil
}

func (r *CloudflareExposureReconciler) resolveAccessPolicyUUID(ctx context.Context, ref cfztv1alpha1.AccessPolicyRef) (string, error) {
	resolved, err := resolveAccessPolicy(ctx, r.exposureReader(), ref)
	return resolved.ID, err
}

func (r *CloudflareExposureReconciler) hasDuplicateHostname(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure) (bool, error) {
	others, err := listExposuresByHostname(ctx, r.Client, exposure.Spec.Hostname)
	if err != nil {
		return false, err
	}
	for _, other := range others {
		if other.UID == exposure.UID {
			continue
		}
		if other.Spec.TunnelRef.Name == exposure.Spec.TunnelRef.Name && other.Spec.Hostname == exposure.Spec.Hostname {
			return true, nil
		}
	}
	return false, nil
}

// hasAccessWildcardOverlap reports whether this Access-enabled Exposure's
// hostname overlaps another Access-enabled Exposure on the same tunnel under
// Cloudflare's single-leading-label wildcard semantics ('*.example.com' covers
// 'foo.example.com' but not 'foo.bar.example.com' or the apex 'example.com').
// The guard is symmetric: it fires whether this Exposure is the wildcard or the
// covered concrete host. Scope is strictly Access-enabled overlaps; DNS-only or
// public wildcard + concrete override pairs are left to builder ordering.
func (r *CloudflareExposureReconciler) hasAccessWildcardOverlap(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure) (bool, error) {
	if !exposure.Spec.Access.Enabled || exposure.Spec.Hostname == "" {
		return false, nil
	}
	others, err := listExposuresByTunnel(ctx, r.Client, exposure.Spec.TunnelRef.Name)
	if err != nil {
		return false, err
	}
	for _, other := range others {
		if other.UID == exposure.UID || !other.DeletionTimestamp.IsZero() {
			continue
		}
		if !other.Spec.Access.Enabled || other.Spec.Hostname == "" {
			continue
		}
		if wildcardCoversHost(exposure.Spec.Hostname, other.Spec.Hostname) ||
			wildcardCoversHost(other.Spec.Hostname, exposure.Spec.Hostname) {
			return true, nil
		}
	}
	return false, nil
}

// wildcardCoversHost reports whether the single-leading-label wildcard hostname
// covers the concrete host. '*.example.com' covers exactly one additional label
// in front of 'example.com': it covers 'foo.example.com' but not the apex
// 'example.com' nor the deeper 'foo.bar.example.com'. Returns false when wildcard
// is not a '*.' hostname or host is itself a wildcard.
func wildcardCoversHost(wildcard, host string) bool {
	if !strings.HasPrefix(wildcard, "*.") || strings.HasPrefix(host, "*.") {
		return false
	}
	domain := wildcard[len("*."):]
	suffix := "." + domain
	if !strings.HasSuffix(host, suffix) {
		return false
	}
	label := host[:len(host)-len(suffix)]
	return label != "" && !strings.Contains(label, ".")
}

// hasFailoverGroupConflict checks that this Exposure is the only member of
// its failover group in the cluster. Each cluster has its own coordinator site.
func (r *CloudflareExposureReconciler) hasFailoverGroupConflict(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure) (bool, error) {
	if exposure.Spec.Failover == nil {
		return false, nil
	}
	others, err := listExposuresByFailoverGroup(ctx, r.Client, exposure.Spec.Failover.Group)
	if err != nil {
		return false, err
	}
	for _, other := range others {
		if other.UID != exposure.UID && other.DeletionTimestamp.IsZero() {
			return true, nil
		}
	}
	return false, nil
}

func (r *CloudflareExposureReconciler) reconcileDNS(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, status cfztv1alpha1.ExposureCloudflareStatus, desired []desiredAccessApplication) (*cloudflare.DNSRecord, dnsReconcileAction, error) {
	want, owned, err := desiredExposureDNS(ctx, exposure, tunnel, cfClient)
	if err != nil {
		return nil, dnsReconcileUnchanged, err
	}
	if dnsMatchesDesired(owned, want) {
		return owned, dnsReconcileUnchanged, nil
	}
	if exposure.Spec.Access.Enabled {
		if !exposureAccessReady(exposure, status) {
			return nil, dnsReconcileUnchanged, cloudflare.ErrAccessPending
		}
		authByName := make(map[string]*cloudflare.AccessAuthentication, len(desired))
		for _, app := range desired {
			authByName[app.spec.Name] = expectedAccessAuthentication(app.input)
		}
		seen := make(map[string]struct{}, len(status.AccessApplications))
		for _, app := range status.AccessApplications {
			if _, duplicate := seen[app.AppID]; duplicate {
				return nil, dnsReconcileUnchanged, cloudflare.ErrAccessPending
			}
			seen[app.AppID] = struct{}{}
			want.AccessAppIDs = append(want.AccessAppIDs, app.AppID)
			if auth := authByName[app.Name]; auth != nil {
				want.AccessAppAuthentication = append(want.AccessAppAuthentication, cloudflare.AccessApplicationAuthenticationExpectation{
					ID: app.AppID, Authentication: auth,
				})
			}
		}
	}
	if err := checkPublicationWrite(ctx); err != nil {
		return nil, dnsReconcileUnchanged, err
	}
	if owned != nil {
		record, err := cfClient.DNSRecords().Update(ctx, owned.ID, want)
		return record, dnsReconcileUpdated, err
	}
	record, err := cfClient.DNSRecords().Create(ctx, want)
	return record, dnsReconcileCreated, err
}

func desiredExposureDNS(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client) (cloudflare.DNSRecordInput, *cloudflare.DNSRecord, error) {
	zone, err := cfClient.Zones().Resolve(ctx, exposure.Spec.Hostname)
	if err != nil {
		return cloudflare.DNSRecordInput{}, nil, err
	}
	owner := exposureOwner(exposure)
	want := cloudflare.DNSRecordInput{
		ZoneID: zone.ID, Name: exposure.Spec.Hostname, Type: "CNAME",
		Content: tunnel.Status.TunnelId + ".cfargotunnel.com", Proxied: true, Comment: owner.Comment(),
	}
	records, err := cfClient.DNSRecords().List(ctx, zone.ID, exposure.Spec.Hostname, want.Type)
	if err != nil {
		return want, nil, err
	}
	if protectedPathExposure(exposure) && len(records) > 1 {
		return want, nil, fmt.Errorf("%w: multiple DNS records for hostname %s", errHostnameConflict, exposure.Spec.Hostname)
	}
	for _, record := range records {
		if !owner.MatchesComment(record.Comment) {
			return want, nil, fmt.Errorf("%w: DNS record %s for hostname %s", errHostnameConflict, record.ID, exposure.Spec.Hostname)
		}
	}
	if len(records) == 0 {
		return want, nil, nil
	}
	return want, &records[0], nil
}

func dnsMatchesDesired(record *cloudflare.DNSRecord, want cloudflare.DNSRecordInput) bool {
	return record != nil && record.Content == want.Content && record.Proxied == want.Proxied && record.Comment == want.Comment
}

func (r *CloudflareExposureReconciler) reconcileDelete(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(exposure, naming.Finalizer) {
		return ctrl.Result{}, nil
	}
	if exposure.Spec.Hostname == "" {
		controllerutil.RemoveFinalizer(exposure, naming.Finalizer)
		return ctrl.Result{}, r.Update(ctx, exposure)
	}
	tunnel, err := r.cleanupExposureTunnel(ctx, exposure)
	if err != nil {
		reason := ReasonCredentialsMissing
		if errors.Is(err, errPathWithdrawalPending) {
			reason = ReasonTunnelNotReady
		}
		return r.setExposureStatusAndRequeue(ctx, exposure, exposure.Status.Cloudflare, reason, err.Error())
	}
	cfClient, err := r.CloudflareClient(ctx, credentialsRefFromTunnel(tunnel))
	if err != nil {
		return r.setExposureStatusAndRequeue(ctx, exposure, exposure.Status.Cloudflare, ReasonCredentialsMissing, err.Error())
	}
	scope := exposureScope(exposure, tunnel.Status.TunnelId)
	ctx = cloudflare.WithScope(ctx, scope)
	failoverInput := cloudflare.FailoverInput{SiteID: r.SiteID}
	state, err := cfClient.Failover().Inspect(ctx, failoverInput)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("inspect exposure before cleanup: %w", err)
	}
	if state == nil {
		return ctrl.Result{}, errors.New("coordinator returned no exposure state before cleanup")
	}
	if exposure.Spec.Failover == nil && state.Action == cloudflare.FailoverReleased {
		controllerutil.RemoveFinalizer(exposure, naming.Finalizer)
		return ctrl.Result{}, r.Update(ctx, exposure)
	}
	if exposure.Spec.Failover != nil {
		if state.Action != cloudflare.FailoverHold {
			controllerutil.RemoveFinalizer(exposure, naming.Finalizer)
			return ctrl.Result{}, r.Update(ctx, exposure)
		}
		if state.Owner != r.SiteID || state.TunnelID != scope.TunnelID || state.Generation <= 0 {
			return ctrl.Result{}, errors.New("coordinator returned an invalid failover cleanup binding")
		}
		scope.Generation = state.Generation
		scope.Cleanup = true
		ctx = cloudflare.WithScope(ctx, scope)
	}
	failoverInput.CheckDNS = state.DNSClaimed || tunnel.Spec.Dns.Manage || exposure.Status.Cloudflare.DnsRecordId != ""
	failoverInput.CheckAccess = state.AccessClaimed || exposure.Spec.Access.Enabled || len(exposure.Status.Cloudflare.AccessApplications) > 0
	if failoverInput.CheckDNS {
		deletedDNS, err := r.deleteOwnedDNSIfPresent(ctx, exposure, cfClient)
		if err != nil {
			if errors.Is(err, errForeignResource) {
				return r.setExposureStatusAndRequeue(ctx, exposure, exposure.Status.Cloudflare, ReasonForeignResource, "DNS record is not owned by this CloudflareExposure")
			}
			return ctrl.Result{}, err
		}
		if deletedDNS {
			r.Recorder.Eventf(exposure, corev1.EventTypeNormal, EventDeletedDNSRecord, "Deleted Cloudflare DNS CNAME record for %s", exposure.Spec.Hostname)
		}
	}
	if failoverInput.CheckAccess {
		deletedAccess, err := r.deleteAccessApplications(ctx, exposure, cfClient, exposure.Status.Cloudflare.AccessApplications, true)
		if err != nil {
			if errors.Is(err, errForeignResource) {
				return r.setExposureStatusAndRequeue(ctx, exposure, exposure.Status.Cloudflare, ReasonForeignResource, "Access application is not owned by this CloudflareExposure")
			}
			return ctrl.Result{}, err
		}
		if deletedAccess {
			r.Recorder.Eventf(exposure, corev1.EventTypeNormal, EventDeletedAccessApp, "Deleted Cloudflare Access application(s) for %s", exposure.Spec.Hostname)
		}
	}
	released, err := cfClient.Failover().Release(ctx, failoverInput)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("release exposure after cleanup: %w", err)
	}
	if released == nil || released.Action != cloudflare.FailoverReleased {
		return ctrl.Result{}, errors.New("coordinator did not confirm exposure release")
	}
	controllerutil.RemoveFinalizer(exposure, naming.Finalizer)
	return ctrl.Result{}, r.Update(ctx, exposure)
}

var errPathWithdrawalPending = errors.New("waiting for the tunnel to confirm withdrawal of the protected path routes")

func (r *CloudflareExposureReconciler) cleanupExposureTunnel(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure) (*cfztv1alpha1.CloudflareTunnel, error) {
	var tunnel cfztv1alpha1.CloudflareTunnel
	if err := r.exposureReader().Get(ctx, types.NamespacedName{Name: exposure.Spec.TunnelRef.Name}, &tunnel); err != nil {
		return nil, fmt.Errorf("cleanup needs referenced CloudflareTunnel credentials: %w", err)
	}
	if protectedPathExposure(exposure) && !pathExposureWithdrawn(&tunnel, exposure) {
		return nil, errPathWithdrawalPending
	}
	return &tunnel, nil
}

func (r *CloudflareExposureReconciler) deleteAccessApplications(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, cfClient cloudflare.Client, tracked []cfztv1alpha1.ExposureAccessApplicationStatus, finalizing bool) (bool, error) {
	apps, err := cfClient.AccessApplications().List(ctx, exposure.Spec.Hostname)
	if err != nil {
		return false, err
	}
	owner := exposureOwner(exposure)
	byID := make(map[string]cloudflare.AccessApplication, len(apps))
	owned := make(map[string]cloudflare.AccessApplication, len(apps))
	for _, app := range apps {
		byID[app.ID] = app
		if owner.MatchesTags(app.Tags) {
			owned[app.ID] = app
		}
	}
	deleted := false
	for _, trackedApp := range tracked {
		if trackedApp.AppID == "" {
			continue
		}
		if _, ok := owned[trackedApp.AppID]; ok {
			continue
		}
		if _, exists := byID[trackedApp.AppID]; exists {
			return false, errForeignResource
		}
	}
	for id := range owned {
		if err := cfClient.AccessApplications().Delete(ctx, id); err != nil && !errors.Is(err, cloudflare.ErrNotFound) {
			return false, err
		}
		deleted = true
	}
	if deleted || finalizing {
		if err := r.deleteOwnedAccessTags(ctx, cfClient, owner); err != nil {
			return false, err
		}
	}
	return deleted, nil
}

func (r *CloudflareExposureReconciler) deleteOwnedAccessTags(ctx context.Context, cfClient cloudflare.Client, owner ownership.Owner) error {
	for _, tag := range owner.Tags()[1:] {
		if err := cfClient.AccessTags().Delete(ctx, tag); err != nil && !errors.Is(err, cloudflare.ErrNotFound) {
			return err
		}
	}
	return nil
}

func (r *CloudflareExposureReconciler) deleteOwnedDNSIfPresent(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, cfClient cloudflare.Client) (bool, error) {
	zone, err := cfClient.Zones().Resolve(ctx, exposure.Spec.Hostname)
	if err != nil {
		if errors.Is(err, cloudflare.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	records, err := cfClient.DNSRecords().List(ctx, zone.ID, exposure.Spec.Hostname, "CNAME")
	if err != nil {
		return false, err
	}
	owner := exposureOwner(exposure)
	for _, record := range records {
		if record.ID == exposure.Status.Cloudflare.DnsRecordId && !owner.MatchesComment(record.Comment) {
			return false, errForeignResource
		}
	}
	deleted := false
	for _, record := range records {
		if !owner.MatchesComment(record.Comment) {
			continue
		}
		if err := cfClient.DNSRecords().Delete(ctx, zone.ID, record.ID); err != nil {
			if errors.Is(err, cloudflare.ErrNotFound) {
				continue
			}
			return false, err
		}
		deleted = true
	}
	return deleted, nil
}

func (r *CloudflareExposureReconciler) setExposureStatus(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, cfStatus cfztv1alpha1.ExposureCloudflareStatus, ready bool, reason, message string) error {
	if !ready && (invalidatesPromotionEvidence(reason) || reason == ReasonIdentityProvidersUnresolved) {
		delete(r.schedules, client.ObjectKeyFromObject(exposure))
	}
	return r.updateExposurePublication(ctx, exposure, ready, reason, message, func(latest *cfztv1alpha1.CloudflareExposure) {
		latest.Status.Cloudflare = cfStatus
		if invalidatesPromotionEvidence(reason) {
			invalidatePromotionConfiguration(latest)
		}
	})
}

func (r *CloudflareExposureReconciler) exposureReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

type profileRouteHashKey struct{}

// Retry concurrent status writes locally so they cannot replay coordinator calls.
func (r *CloudflareExposureReconciler) updateExposureStatus(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, requireCurrent bool, mutate func(*cfztv1alpha1.CloudflareExposure)) error {
	reader := r.exposureReader()
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var latest cfztv1alpha1.CloudflareExposure
		if err := reader.Get(ctx, client.ObjectKeyFromObject(exposure), &latest); err != nil {
			if requireCurrent && apierrors.IsNotFound(err) {
				return errPromotionInputsChanged
			}
			return client.IgnoreNotFound(err)
		}
		if requireCurrent && !samePromotionSnapshot(exposure, &latest) {
			return errPromotionInputsChanged
		}
		if latest.UID != exposure.UID || latest.Generation != exposure.Generation {
			return nil
		}
		statusTarget := &latest
		if expectedHash, _ := ctx.Value(profileRouteHashKey{}).(string); expectedHash != "" {
			if !latest.DeletionTimestamp.IsZero() {
				return errPromotionInputsChanged
			}
			resolved, sourceHash, err := currentExposureOrigin(ctx, reader, r.GatewayAPI, &latest)
			var currentHash string
			if err == nil {
				currentHash, err = resolvedExposureRouteHash(ctx, reader, resolved, sourceHash)
			}
			if errors.Is(err, origin.ErrInvalidOrigin) || errors.Is(err, errExposureSourceDefaultsPending) || (err == nil && currentHash != expectedHash) {
				return errPromotionInputsChanged
			}
			if err != nil {
				return err
			}
			statusTarget = resolved
		}
		before := latest.Status.DeepCopy()
		mutate(statusTarget)
		latest.Status = statusTarget.Status
		if !equality.Semantic.DeepEqual(before, &latest.Status) {
			if check, _ := ctx.Value(pathApprovalCheckKey{}).(func() error); check != nil {
				if err := check(); err != nil {
					return err
				}
			}
			if err := r.Status().Update(ctx, &latest); err != nil {
				return err
			}
		}
		recordPromotionMetrics(statusTarget)
		return nil
	})
}

// setExposureStatusAndBackoff records a DNS/Cloudflare write failure and
// returns it as an error so controller-runtime applies exponential backoff
// (requeue policy: transient CF failures back off, waiting states requeue 30s).
func (r *CloudflareExposureReconciler) setExposureStatusAndBackoff(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, cfStatus cfztv1alpha1.ExposureCloudflareStatus, message string) error {
	if err := r.setExposureStatus(ctx, exposure, cfStatus, false, ReasonDNSWriteFailed, message); err != nil {
		return err
	}
	return fmt.Errorf("%s: %s", ReasonDNSWriteFailed, message)
}

func (r *CloudflareExposureReconciler) setExposureStatusAndRequeue(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, cfStatus cfztv1alpha1.ExposureCloudflareStatus, reason, message string) (ctrl.Result, error) {
	if err := r.setExposureStatus(ctx, exposure, cfStatus, false, reason, message); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
}

func routeHashForExposure(tunnel *cfztv1alpha1.CloudflareTunnel, exposure *cfztv1alpha1.CloudflareExposure) string {
	if route := tunnelRouteForExposure(tunnel, exposure); route != nil {
		return acceptedExposureRouteHash(route.Hash, route.SourceHash)
	}
	return ""
}

func tunnelRouteForExposure(tunnel *cfztv1alpha1.CloudflareTunnel, exposure *cfztv1alpha1.CloudflareExposure) *cfztv1alpha1.RouteStatus {
	for i := range tunnel.Status.Routes {
		route := &tunnel.Status.Routes[i]
		if route.ExposureUid == exposure.UID && route.Namespace == exposure.Namespace && route.Name == exposure.Name && route.Hostname == exposure.Spec.Hostname {
			return route
		}
	}
	return nil
}

func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]int, len(a))
	for _, s := range a {
		seen[s]++
	}
	for _, s := range b {
		seen[s]--
		if seen[s] < 0 {
			return false
		}
	}
	return true
}

func desiredAccessApplicationName(exposure *cfztv1alpha1.CloudflareExposure, applicationName string) string {
	baseName := exposure.Spec.DisplayName
	if baseName == "" {
		baseName = exposure.Name
	}
	return baseName + "-" + applicationName + "-cfzt"
}

func accessApplicationMatchesDesired(app cloudflare.AccessApplication, want cloudflare.AccessApplicationInput, trackAuthentication bool) bool {
	policiesMatch := equality.Semantic.DeepEqual(app.PolicyUUIDs, want.PolicyUUIDs)
	if want.Public {
		policiesMatch = app.Public && len(app.PolicyUUIDs) == 1
	}
	return app.Name == want.Name &&
		app.Domain == accessApplicationPrimaryDomain(want.Domains) &&
		equality.Semantic.DeepEqual(app.Domains, want.Domains) &&
		policiesMatch &&
		(want.Authentication == nil || !trackAuthentication || app.AuthenticationManaged) &&
		accessAuthenticationMatches(app.Authentication, expectedAccessAuthentication(want)) &&
		sameStringSet(app.Tags, want.Tags)
}

func accessApplicationStatusFrom(name string, app *cloudflare.AccessApplication, authenticationManaged bool) cfztv1alpha1.ExposureAccessApplicationStatus {
	if app == nil {
		return cfztv1alpha1.ExposureAccessApplicationStatus{}
	}
	return cfztv1alpha1.ExposureAccessApplicationStatus{
		Name:                  name,
		AppID:                 app.ID,
		CanonicalDomainHash:   hashStringsSorted(app.Domains),
		PolicyHash:            hashStringsOrdered(app.PolicyUUIDs),
		AuthenticationManaged: authenticationManaged,
	}
}

func hashStringsSorted(values []string) string {
	return hashStrings(sortedCopy(values))
}

func hashStringsOrdered(values []string) string {
	return hashStrings(values)
}

func hashStrings(values []string) string {
	sum := sha256.Sum256([]byte(strings.Join(values, "\x00")))
	return fmt.Sprintf("sha256:%x", sum[:])
}

func accessApplicationPrimaryDomain(domains []string) string {
	if len(domains) == 0 {
		return ""
	}
	return domains[0]
}

func sortedCopy(values []string) []string {
	out := append([]string(nil), values...)
	sort.Strings(out)
	return out
}

// SetupWithManager sets up the controller with the Manager.
func (r *CloudflareExposureReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := indexCloudflareExposureFields(context.Background(), mgr); err != nil {
		return err
	}
	if err := indexGatewayAPIDependencies(context.Background(), mgr.GetFieldIndexer(), r.GatewayAPI); err != nil {
		return err
	}
	b := ctrl.NewControllerManagedBy(mgr).
		For(&cfztv1alpha1.CloudflareExposure{}, builder.WithPredicates(predicate.Or(
			predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}, predicate.Funcs{
				UpdateFunc: func(e event.UpdateEvent) bool {
					if !e.ObjectOld.GetDeletionTimestamp().Equal(e.ObjectNew.GetDeletionTimestamp()) {
						return true
					}
					return exposureHealthDecisionChanged(e.ObjectOld.(*cfztv1alpha1.CloudflareExposure), e.ObjectNew.(*cfztv1alpha1.CloudflareExposure))
				},
			},
		))).
		Watches(&cfztv1alpha1.CloudflareTunnel{}, handler.EnqueueRequestsFromMapFunc(enqueueNamed(func(tunnel *cfztv1alpha1.CloudflareTunnel) []types.NamespacedName {
			exposures, err := r.exposuresForTunnel(context.Background(), tunnel.Name)
			if err != nil {
				return nil
			}
			requests := make([]types.NamespacedName, 0, len(exposures))
			for _, exposure := range exposures {
				requests = append(requests, types.NamespacedName{Namespace: exposure.Namespace, Name: exposure.Name})
			}
			return requests
		}))).
		Watches(&cfztv1alpha1.CloudflareAccessPolicy{}, handler.EnqueueRequestsFromMapFunc(enqueueNamed(func(policy *cfztv1alpha1.CloudflareAccessPolicy) []types.NamespacedName {
			exposures, err := r.exposuresForPolicy(context.Background(), policy.Name)
			if err != nil {
				return nil
			}
			requests := make([]types.NamespacedName, 0, len(exposures))
			for _, exposure := range exposures {
				requests = append(requests, types.NamespacedName{Namespace: exposure.Namespace, Name: exposure.Name})
			}
			return requests
		}))).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.requestsForCAConfigMap)).
		Watches(&cfztv1alpha1.CloudflareExposureProfile{}, handler.EnqueueRequestsFromMapFunc(r.requestsForProfile), builder.WithPredicates(profileDependencyChanges)).
		Named("cloudflareexposure").
		WithOptions(controller.Options{
			MaxConcurrentReconciles: 1,
			// Keep retries shorter than half the shortest supported failover lease.
			RateLimiter: exposureRetryLimiter{workqueue.NewTypedItemExponentialFailureRateLimiter[ctrl.Request](5*time.Millisecond, 5*time.Second)},
		})
	return watchGatewayAPIDependencies(b, mgr.GetCache(), r.GatewayAPI, func(exposure *cfztv1alpha1.CloudflareExposure) types.NamespacedName {
		return client.ObjectKeyFromObject(exposure)
	}).Complete(r)
}

func (r *CloudflareExposureReconciler) exposuresForTunnel(ctx context.Context, tunnelName string) ([]cfztv1alpha1.CloudflareExposure, error) {
	return listExposuresByTunnel(ctx, r.Client, tunnelName)
}

func (r *CloudflareExposureReconciler) exposuresForPolicy(ctx context.Context, policyName string) ([]cfztv1alpha1.CloudflareExposure, error) {
	return listExposuresByPolicy(ctx, r.Client, policyName)
}

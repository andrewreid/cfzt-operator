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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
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
	GateEvaluator          *readiness.Evaluator
	// SiteID is this operator process's stable identity at the coordinator.
	SiteID   string
	geoClock func() time.Time
}

// +kubebuilder:rbac:groups=cfzt.reid.ee,resources=cloudflareexposures,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cfzt.reid.ee,resources=cloudflareexposures/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=cfzt.reid.ee,resources=cloudflareexposures/finalizers,verbs=update
// +kubebuilder:rbac:groups=cfzt.reid.ee,resources=cloudflaretunnels,verbs=get;list;watch
// +kubebuilder:rbac:groups=cfzt.reid.ee,resources=cloudflareaccesspolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;list;watch
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

func (r *CloudflareExposureReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var exposure cfztv1alpha1.CloudflareExposure
	if err := r.Get(ctx, req.NamespacedName, &exposure); err != nil {
		if apierrors.IsNotFound(err) {
			deletePromotionMetrics(req.Namespace, req.Name)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !exposure.DeletionTimestamp.IsZero() {
		deletePromotionMetrics(req.Namespace, req.Name)
		return r.reconcileDelete(ctx, &exposure)
	}

	defaulted, err := r.defaultFromSourceRef(ctx, &exposure)
	if err != nil {
		return r.rejectOrigin(ctx, &exposure, err)
	}
	if defaulted {
		return ctrl.Result{RequeueAfter: immediateRequeueDelay}, nil
	}

	if exposure.Spec.Hostname == "" {
		return r.rejectOrigin(ctx, &exposure, errors.New("hostname is required"))
	}
	caHash, _, err := origin.ResolveCA(ctx, r.Client, &exposure)
	if err != nil {
		return r.rejectOrigin(ctx, &exposure, err)
	}
	rule, err := tunnelconfig.Rule(exposure.Spec.Hostname, exposure.Spec.Origin, caHash)
	if err != nil {
		return r.rejectOrigin(ctx, &exposure, err)
	}
	if conflict, err := r.hasDuplicateHostname(ctx, &exposure); err != nil {
		return ctrl.Result{}, err
	} else if conflict {
		r.Recorder.Eventf(&exposure, corev1.EventTypeWarning, EventHostnameConflict, "Hostname %s is claimed by more than one CloudflareExposure", exposure.Spec.Hostname)
		return r.setExposureStatusAndRequeue(ctx, &exposure, exposure.Status.Cloudflare, ReasonHostnameConflict, "hostname is claimed by more than one CloudflareExposure")
	}

	// Validate-before-mutate: an Access-enabled wildcard Exposure must not overlap
	// an Access-enabled concrete Exposure (or vice-versa) on the same tunnel.
	// Cloudflare's subdomain match precedence between an overlapping wildcard and
	// concrete Access app is undocumented, so the operator fails closed rather than
	// risk routing auth to the wrong application. DNS-only / public wildcards with
	// concrete overrides stay supported (handled by builder ordering).
	if exposure.Spec.Access.Enabled {
		if conflict, err := r.hasAccessWildcardOverlap(ctx, &exposure); err != nil {
			return ctrl.Result{}, err
		} else if conflict {
			r.Recorder.Eventf(&exposure, corev1.EventTypeWarning, EventHostnameConflict, "Hostname %s overlaps an Access-enabled CloudflareExposure on tunnel %s", exposure.Spec.Hostname, exposure.Spec.TunnelRef.Name)
			return r.setExposureStatusAndRequeue(ctx, &exposure, exposure.Status.Cloudflare, ReasonHostnameConflict, "wildcard hostname overlaps an Access-enabled CloudflareExposure on the same tunnel")
		}
	}
	if conflict, err := r.hasFailoverGroupConflict(ctx, &exposure); err != nil {
		return ctrl.Result{}, err
	} else if conflict {
		r.Recorder.Eventf(&exposure, corev1.EventTypeWarning, EventLeaseConflict, "spec.failover.group %q is used by more than one CloudflareExposure in this cluster", exposure.Spec.Failover.Group)
		return r.setExposureStatusAndRequeue(ctx, &exposure, exposure.Status.Cloudflare, ReasonFailoverGroupConflict, "spec.failover.group is shared by more than one CloudflareExposure in this cluster")
	}

	var tunnel cfztv1alpha1.CloudflareTunnel
	if err := r.Get(ctx, types.NamespacedName{Name: exposure.Spec.TunnelRef.Name}, &tunnel); err != nil {
		return ctrl.Result{}, r.setExposureStatus(ctx, &exposure, exposure.Status.Cloudflare, false, ReasonOriginInvalid, fmt.Sprintf("referenced CloudflareTunnel not found: %v", err))
	}
	cfClient, err := r.CloudflareClient(ctx, credentialsRefFromTunnel(&tunnel))
	if err != nil {
		return r.setExposureStatusAndRequeue(ctx, &exposure, exposure.Status.Cloudflare, ReasonCredentialsMissing, err.Error())
	}
	if controllerutil.AddFinalizer(&exposure, naming.Finalizer) {
		if err := r.Update(ctx, &exposure); err != nil {
			return ctrl.Result{}, err
		}
	}

	previousRoute := exposure.Status.Cloudflare.PublicHostnameRouteHash
	publishedRoute := routeHashForExposure(&tunnel, &exposure)
	if tunnel.Status.PendingIngressDocHash != "" {
		return r.waitForIngress(ctx, &exposure, &tunnel, cfClient, publishedRoute, "waiting for the tunnel to confirm the ingress configuration")
	}
	routeReady := publishedRoute == tunnelconfig.HashRule(rule)
	// Keep the initial plain HTTP publication flow. Advanced origin behavior
	// and changes to an existing route require confirmation before DNS changes.
	if !routeReady && (requiresReadyPromotionRoute(&exposure) || exposure.Spec.Origin.Protocol == "https" || rule.OriginRequest != nil || publishedRoute != "" || previousRoute != "") {
		return r.waitForIngress(ctx, &exposure, &tunnel, cfClient, publishedRoute, waitingForIngressRoute)
	}
	exposure.Status.Cloudflare.PublicHostnameRouteHash = publishedRoute
	return r.reconcilePublications(ctx, &exposure, &tunnel, cfClient, routeReady, previousRoute)
}

const waitingForIngressRoute = "waiting for the tunnel to publish the desired ingress route"

func (r *CloudflareExposureReconciler) rejectOrigin(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, err error) (ctrl.Result, error) {
	r.Recorder.Eventf(exposure, corev1.EventTypeWarning, EventOriginInvalid, "%v", err)
	if healthAware(exposure) {
		result, handled, decisionErr := r.renewGeographicOriginUnavailable(ctx, exposure, err.Error())
		if handled {
			return result, decisionErr
		}
	}
	return r.setExposureStatusAndRequeue(ctx, exposure, exposure.Status.Cloudflare, ReasonOriginInvalid, err.Error())
}

func (r *CloudflareExposureReconciler) reconcilePublications(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, routeReady bool, previousRoute string) (ctrl.Result, error) {
	scope := exposureScope(exposure, tunnel.Status.TunnelId)
	ctx = cloudflare.WithScope(ctx, scope)
	var leaseRequeue ctrl.Result
	var remote *cloudflare.FailoverState
	var promotion *promotionEvaluation
	if exposure.Spec.Failover != nil {
		evaluation := r.evaluatePromotion(ctx, exposure, tunnel, routeReady)
		promotion = &evaluation
		state, result, err := r.reconcileFailoverRole(ctx, exposure, tunnel, cfClient, promotion)
		if state == nil || err != nil {
			return result, err
		}
		leaseRequeue = result
		if promotion.accessErr != nil {
			result, _, err := r.reportDesiredAccessError(ctx, exposure, exposure.Status.Cloudflare, promotion.accessErr)
			return exposureRequeue(result, leaseRequeue), err
		}
		if promotion.status.ConfigurationFingerprint == "" ||
			(state.MatchRequired && !requiresConfigurationMatch(exposure)) ||
			(state.ConfigurationResult != cloudflare.ConfigurationMatch && state.ConfigurationResult != cloudflare.ConfigurationPending) {
			reason := promotion.status.ConfigurationReason
			return leaseRequeue, r.setExposureStatus(ctx, exposure, exposure.Status.Cloudflare, false, reason, configurationMessage(reason))
		}
		if healthAware(exposure) {
			proceed, requeue, err := r.geographicPublicationPreflight(ctx, exposure, tunnel, state, promotion, leaseRequeue, previousRoute)
			if !proceed {
				return requeue, err
			}
		}
		scope.Generation = state.Generation
		scope.ConfigurationFingerprint = promotion.status.ConfigurationFingerprint
		ctx = cloudflare.WithScope(ctx, scope)
		remote = state
	} else if tunnel.Status.TunnelId == "" {
		return r.setExposureStatusAndRequeue(ctx, exposure, exposure.Status.Cloudflare, ReasonTunnelNotReady, "referenced CloudflareTunnel has no tunnel ID")
	} else if !exposure.Spec.Access.Enabled || !tunnel.Spec.Dns.Manage {
		state, err := cfClient.Failover().Inspect(ctx, cloudflare.FailoverInput{SiteID: r.SiteID})
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("inspect exposure publications: %w", err)
		}
		remote = state
	}
	return r.applyExposurePublications(ctx, exposure, tunnel, cfClient, routeReady, remote, promotion, leaseRequeue)
}

func (r *CloudflareExposureReconciler) applyExposurePublications(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, routeReady bool, remote *cloudflare.FailoverState, promotion *promotionEvaluation, leaseRequeue ctrl.Result) (ctrl.Result, error) {
	status := exposure.Status.Cloudflare
	checkAccess := exposure.Spec.Access.Enabled || len(status.AccessApplications) > 0 || (remote != nil && remote.AccessClaimed)
	checkDNS := tunnel.Spec.Dns.Manage || status.DnsRecordId != "" || (remote != nil && remote.DNSClaimed)
	result, done, err := r.reconcileExposureAccess(ctx, exposure, cfClient, &status, checkAccess, promotion)
	if done || err != nil {
		return exposureRequeue(result, leaseRequeue), err
	}
	if healthAware(exposure) && !promotion.geoHealthExpiry.After(r.promotionTime(exposure)) {
		return leaseRequeue, r.setExposureStatus(ctx, exposure, status, false, ReasonFailoverHealthUnknown, messageGeographicHealthUnknown)
	}

	result, done, err = r.reconcileExposureDNS(ctx, exposure, tunnel, cfClient, &status, checkDNS)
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
	return leaseRequeue, r.setExposureStatus(ctx, exposure, status, true, ReasonReconciled, "Exposure reconciled")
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
	if len(status.AccessApplications) != len(exposure.Spec.Access.Applications) {
		return false
	}
	for _, app := range status.AccessApplications {
		if app.AppID == "" || app.CanonicalDomainHash == "" || app.PolicyHash == "" {
			return false
		}
	}
	return true
}

func (r *CloudflareExposureReconciler) reconcileExposureAccess(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, cfClient cloudflare.Client, status *cfztv1alpha1.ExposureCloudflareStatus, checkAccess bool, promotion *promotionEvaluation) (ctrl.Result, bool, error) {
	if !checkAccess {
		return ctrl.Result{}, false, nil
	}
	if exposure.Spec.Access.Enabled {
		var desired []desiredAccessApplication
		if promotion != nil {
			desired = promotion.apps
		} else {
			var err error
			desired, err = r.desiredAccessApplications(ctx, exposure)
			if err != nil {
				return r.reportDesiredAccessError(ctx, exposure, *status, err)
			}
		}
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
		statuses, _, err := r.reconcileOwnedAccessApplications(ctx, exposure, cfClient, desired, owned)
		if err != nil {
			status.AccessApplications = statuses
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

func (r *CloudflareExposureReconciler) reportDesiredAccessError(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, status cfztv1alpha1.ExposureCloudflareStatus, err error) (ctrl.Result, bool, error) {
	switch {
	case errors.Is(err, errHostnameConflict):
		r.Recorder.Eventf(exposure, corev1.EventTypeWarning, EventHostnameConflict, "Access application hostname conflict for %s", exposure.Spec.Hostname)
		result, statusErr := r.setExposureStatusAndRequeue(ctx, exposure, status, ReasonHostnameConflict, err.Error())
		return result, true, statusErr
	case errors.Is(err, errAccessApplicationsUnsupported):
		return ctrl.Result{}, true, r.setExposureStatus(ctx, exposure, status, false, ReasonAccessApplicationsUnsupported, err.Error())
	case errors.Is(err, errPolicyNotFound):
		return ctrl.Result{}, true, r.setExposureStatus(ctx, exposure, status, false, ReasonPolicyNotFound, err.Error())
	case errors.Is(err, errPolicyNotReady):
		if statusErr := r.setExposureStatus(ctx, exposure, status, false, ReasonPolicyNotReady, err.Error()); statusErr != nil {
			return ctrl.Result{}, true, statusErr
		}
		return ctrl.Result{RequeueAfter: 30 * time.Second}, true, nil
	case errors.Is(err, errForeignResource):
		result, statusErr := r.setExposureStatusAndRequeue(ctx, exposure, status, ReasonForeignResource, err.Error())
		return result, true, statusErr
	default:
		return ctrl.Result{}, true, err
	}
}

func (r *CloudflareExposureReconciler) reconcileExposureDNS(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, status *cfztv1alpha1.ExposureCloudflareStatus, checkDNS bool) (ctrl.Result, bool, error) {
	if !checkDNS {
		return ctrl.Result{}, false, nil
	}
	if tunnel.Spec.Dns.Manage {
		record, action, err := r.reconcileDNS(ctx, exposure, tunnel, cfClient)
		if err != nil {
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

type accessApplicationReconcileAction string

const (
	accessApplicationReconcileUnchanged accessApplicationReconcileAction = "unchanged"
	accessApplicationReconcileCreated   accessApplicationReconcileAction = "created"
	accessApplicationReconcileUpdated   accessApplicationReconcileAction = "updated"
)

type desiredAccessApplication struct {
	spec             cfztv1alpha1.AccessApplicationTarget
	input            cloudflare.AccessApplicationInput
	canonicalDomains []string
}

type ownedAccessApplication struct {
	app              cloudflare.AccessApplication
	canonicalDomains []string
}

func (r *CloudflareExposureReconciler) desiredAccessApplications(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure) ([]desiredAccessApplication, error) {
	if !exposure.Spec.Access.Enabled {
		return nil, nil
	}
	if len(exposure.Spec.Access.Applications) == 0 {
		return nil, fmt.Errorf("%w: access.enabled=true requires non-empty access.applications[]", errAccessApplicationsUnsupported)
	}
	apps := append([]cfztv1alpha1.AccessApplicationTarget(nil), exposure.Spec.Access.Applications...)
	sort.Slice(apps, func(i, j int) bool {
		return apps[i].Name < apps[j].Name
	})
	seenCoverage := make(map[string]string, len(apps))
	desired := make([]desiredAccessApplication, 0, len(apps))
	for _, appSpec := range apps {
		policyUUIDs, err := r.resolveAccessPolicyUUIDs(ctx, appSpec.Policies)
		if err != nil {
			return nil, err
		}
		domains, coverage, err := desiredAccessApplicationDomains(exposure.Spec.Hostname, appSpec.Name, appSpec.Domains, seenCoverage)
		if err != nil {
			return nil, err
		}
		desired = append(desired, desiredAccessApplication{
			spec: appSpec,
			input: cloudflare.AccessApplicationInput{
				Name:        desiredAccessApplicationName(exposure, appSpec.Name),
				Domains:     domains,
				PolicyUUIDs: policyUUIDs,
				Tags:        exposureOwner(exposure).Tags(),
			},
			canonicalDomains: coverage,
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

func (r *CloudflareExposureReconciler) reconcileOwnedAccessApplications(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, cfClient cloudflare.Client, desired []desiredAccessApplication, owned []ownedAccessApplication) ([]cfztv1alpha1.ExposureAccessApplicationStatus, accessApplicationReconcileAction, error) {
	statuses := make([]cfztv1alpha1.ExposureAccessApplicationStatus, 0, len(desired))
	matched := make(map[string]struct{}, len(desired))
	byName := make(map[string]ownedAccessApplication, len(owned))
	byCoverage := make(map[string]ownedAccessApplication, len(owned))
	for _, app := range owned {
		byName[app.app.Name] = app
		byCoverage[accessApplicationCoverageKey(app.canonicalDomains)] = app
	}
	action := accessApplicationReconcileUnchanged
	for _, want := range desired {
		live, ok := byName[want.input.Name]
		if !ok {
			live, ok = byCoverage[accessApplicationCoverageKey(want.canonicalDomains)]
		}
		if ok {
			matched[live.app.ID] = struct{}{}
			if accessApplicationMatchesDesired(live.app, want.input) {
				statuses = append(statuses, accessApplicationStatusFrom(want.spec.Name, &live.app))
				continue
			}
			updated, err := cfClient.AccessApplications().Update(ctx, live.app.ID, want.input)
			if err != nil {
				return statuses, action, err
			}
			action = accessApplicationReconcileUpdated
			r.Recorder.Eventf(exposure, corev1.EventTypeNormal, EventUpdatedAccessApp, "Updated Cloudflare Access application %s for %s", updated.ID, exposure.Spec.Hostname)
			statuses = append(statuses, accessApplicationStatusFrom(want.spec.Name, updated))
			continue
		}
		created, err := cfClient.AccessApplications().Create(ctx, want.input)
		if err != nil {
			return statuses, action, err
		}
		action = accessApplicationReconcileCreated
		r.Recorder.Eventf(exposure, corev1.EventTypeNormal, EventCreatedAccessApp, "Created Cloudflare Access application %s for %s", created.ID, exposure.Spec.Hostname)
		statuses = append(statuses, accessApplicationStatusFrom(want.spec.Name, created))
	}
	for _, app := range owned {
		if _, ok := matched[app.app.ID]; ok {
			continue
		}
		if err := cfClient.AccessApplications().Delete(ctx, app.app.ID); err != nil && !errors.Is(err, cloudflare.ErrNotFound) {
			return statuses, action, err
		}
		action = accessApplicationReconcileUpdated
		r.Recorder.Eventf(exposure, corev1.EventTypeNormal, EventDeletedAccessApp, "Deleted Cloudflare Access application %s for %s", app.app.ID, exposure.Spec.Hostname)
	}
	sort.Slice(statuses, func(i, j int) bool {
		return statuses[i].Name < statuses[j].Name
	})
	return statuses, action, nil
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
	if ref.UUID != "" {
		return ref.UUID, nil
	}
	name := ref.Name
	if name == "" {
		return "", fmt.Errorf("%w: access.applications[].policies[].policyRef.name is empty", errPolicyNotFound)
	}
	var policy cfztv1alpha1.CloudflareAccessPolicy
	if err := r.exposureReader().Get(ctx, types.NamespacedName{Name: name}, &policy); err != nil {
		if apierrors.IsNotFound(err) {
			return "", fmt.Errorf("%w: CloudflareAccessPolicy %q not found", errPolicyNotFound, name)
		}
		return "", err
	}
	ready := meta.FindStatusCondition(policy.Status.Conditions, ConditionReady)
	if !policy.DeletionTimestamp.IsZero() || policy.Status.PolicyId == "" || ready == nil || ready.Status != metav1.ConditionTrue || ready.ObservedGeneration != policy.Generation {
		return "", fmt.Errorf("%w: CloudflareAccessPolicy %q is not ready", errPolicyNotReady, name)
	}
	return policy.Status.PolicyId, nil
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

func (r *CloudflareExposureReconciler) defaultFromSourceRef(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure) (bool, error) {
	if exposure.Spec.SourceRef == nil {
		return false, nil
	}
	if exposure.Spec.SourceRef.Kind == origin.HTTPRouteKind && !r.HTTPRouteSourceEnabled {
		return false, errors.New("HTTPRoute CRD not found, controller disabled")
	}
	before := exposure.DeepCopy()
	if err := resolveExposureSource(ctx, r.Client, exposure); err != nil {
		return false, err
	}
	if equality.Semantic.DeepEqual(before.Spec, exposure.Spec) && equality.Semantic.DeepEqual(before.OwnerReferences, exposure.OwnerReferences) {
		return false, nil
	}
	return true, r.Update(ctx, exposure)
}

// errInvalidExposureSource identifies an invalid reference or an invalid
// source. Other errors may indicate a temporary inability to read the source.
var errInvalidExposureSource = errors.New("invalid exposure source")

// resolveExposureSource validates the sourceRef and fills fields on the given
// exposure. The caller decides whether to persist its changes.
func resolveExposureSource(ctx context.Context, reader client.Reader, exposure *cfztv1alpha1.CloudflareExposure) error {
	ref := exposure.Spec.SourceRef
	if ref == nil {
		return nil
	}
	key := types.NamespacedName{Namespace: exposure.Namespace, Name: ref.Name}
	switch ref.Kind {
	case origin.ServiceKind:
		if ref.ApiVersion != "v1" {
			return fmt.Errorf("%w: sourceRef.apiVersion must be v1 for Service", errInvalidExposureSource)
		}
		svc := &corev1.Service{}
		if err := readExposureSource(ctx, reader, key, ref.Kind, svc); err != nil {
			return err
		}
		resolved, err := origin.FromService(exposure, svc)
		if err != nil {
			return fmt.Errorf("%w: %w", errInvalidExposureSource, err)
		}
		exposure.Spec.Origin = resolved
		ensureOwnerReference(exposure, "v1", origin.ServiceKind, svc.Name, svc.UID)
	case origin.HTTPRouteKind:
		if ref.ApiVersion != origin.HTTPRouteAPIVersion {
			return fmt.Errorf("%w: sourceRef.apiVersion must be %s for HTTPRoute", errInvalidExposureSource, origin.HTTPRouteAPIVersion)
		}
		route := &unstructured.Unstructured{}
		route.SetGroupVersionKind(schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: origin.HTTPRouteKind})
		if err := readExposureSource(ctx, reader, key, ref.Kind, route); err != nil {
			return err
		}
		if exposure.Spec.Hostname == "" {
			hostname, err := origin.HostnameFromHTTPRoute(route)
			if err != nil {
				return fmt.Errorf("%w: %w", errInvalidExposureSource, err)
			}
			exposure.Spec.Hostname = hostname
		}
		ensureOwnerReference(exposure, origin.HTTPRouteAPIVersion, origin.HTTPRouteKind, route.GetName(), route.GetUID())
	default:
		return fmt.Errorf("%w: unsupported sourceRef kind %q", errInvalidExposureSource, ref.Kind)
	}
	return nil
}

func readExposureSource(ctx context.Context, reader client.Reader, key types.NamespacedName, kind string, source client.Object) error {
	if err := reader.Get(ctx, key, source); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return fmt.Errorf("%w: sourceRef %s %s not readable: %w", errInvalidExposureSource, kind, key, err)
		}
		return fmt.Errorf("sourceRef %s %s not readable: %w", kind, key, err)
	}
	if !source.GetDeletionTimestamp().IsZero() {
		return fmt.Errorf("%w: sourceRef %s %s is being deleted", errInvalidExposureSource, kind, key)
	}
	return nil
}

func ensureOwnerReference(exposure *cfztv1alpha1.CloudflareExposure, apiVersion, kind, name string, uid types.UID) {
	blockOwnerDeletion := false
	ref := metav1.OwnerReference{
		APIVersion:         apiVersion,
		Kind:               kind,
		Name:               name,
		UID:                uid,
		BlockOwnerDeletion: &blockOwnerDeletion,
	}
	refs := exposure.OwnerReferences
	for i := range refs {
		if refs[i].UID == uid {
			refs[i] = ref
			exposure.OwnerReferences = refs
			return
		}
	}
	exposure.OwnerReferences = append(refs, ref)
}

func (r *CloudflareExposureReconciler) reconcileDNS(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client) (*cloudflare.DNSRecord, dnsReconcileAction, error) {
	zone, err := cfClient.Zones().Resolve(ctx, exposure.Spec.Hostname)
	if err != nil {
		return nil, dnsReconcileUnchanged, err
	}
	owner := exposureOwner(exposure)
	want := cloudflare.DNSRecordInput{
		ZoneID:  zone.ID,
		Name:    exposure.Spec.Hostname,
		Type:    "CNAME",
		Content: tunnel.Status.TunnelId + ".cfargotunnel.com",
		Proxied: true,
		Comment: owner.Comment(),
	}
	records, err := cfClient.DNSRecords().List(ctx, zone.ID, exposure.Spec.Hostname, "CNAME")
	if err != nil {
		return nil, dnsReconcileUnchanged, err
	}
	var owned *cloudflare.DNSRecord
	for _, record := range records {
		if !owner.MatchesComment(record.Comment) {
			return nil, dnsReconcileUnchanged, fmt.Errorf("%w: DNS record %s for hostname %s", errHostnameConflict, record.ID, exposure.Spec.Hostname)
		}
	}
	for i := range records {
		if owner.MatchesComment(records[i].Comment) {
			owned = &records[i]
			break
		}
	}
	if owned != nil {
		if owned.Content == want.Content && owned.Proxied == want.Proxied && owned.Comment == want.Comment {
			copy := *owned
			return &copy, dnsReconcileUnchanged, nil
		}
		record, err := cfClient.DNSRecords().Update(ctx, owned.ID, want)
		return record, dnsReconcileUpdated, err
	}
	record, err := cfClient.DNSRecords().Create(ctx, want)
	return record, dnsReconcileCreated, err
}

func (r *CloudflareExposureReconciler) reconcileDelete(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(exposure, naming.Finalizer) {
		return ctrl.Result{}, nil
	}
	if exposure.Spec.Hostname == "" {
		controllerutil.RemoveFinalizer(exposure, naming.Finalizer)
		return ctrl.Result{}, r.Update(ctx, exposure)
	}
	var tunnel cfztv1alpha1.CloudflareTunnel
	if err := r.Get(ctx, types.NamespacedName{Name: exposure.Spec.TunnelRef.Name}, &tunnel); err != nil {
		return r.setExposureStatusAndRequeue(ctx, exposure, exposure.Status.Cloudflare, ReasonCredentialsMissing, fmt.Sprintf("cleanup needs referenced CloudflareTunnel credentials: %v", err))
	}
	cfClient, err := r.CloudflareClient(ctx, credentialsRefFromTunnel(&tunnel))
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
		before := latest.Status.DeepCopy()
		mutate(&latest)
		if !equality.Semantic.DeepEqual(before, &latest.Status) {
			if err := r.Status().Update(ctx, &latest); err != nil {
				return err
			}
		}
		recordPromotionMetrics(&latest)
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
	for _, route := range tunnel.Status.Routes {
		if route.ExposureUid == exposure.UID && route.Namespace == exposure.Namespace && route.Name == exposure.Name && route.Hostname == exposure.Spec.Hostname {
			return route.Hash
		}
	}
	return ""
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

func accessApplicationMatchesDesired(app cloudflare.AccessApplication, want cloudflare.AccessApplicationInput) bool {
	return app.Name == want.Name &&
		app.Domain == accessApplicationPrimaryDomain(want.Domains) &&
		equality.Semantic.DeepEqual(app.Domains, want.Domains) &&
		equality.Semantic.DeepEqual(app.PolicyUUIDs, want.PolicyUUIDs) &&
		sameStringSet(app.Tags, want.Tags)
}

func accessApplicationStatusFrom(name string, app *cloudflare.AccessApplication) cfztv1alpha1.ExposureAccessApplicationStatus {
	if app == nil {
		return cfztv1alpha1.ExposureAccessApplicationStatus{}
	}
	return cfztv1alpha1.ExposureAccessApplicationStatus{
		Name:                name,
		AppID:               app.ID,
		CanonicalDomainHash: hashStringsSorted(app.Domains),
		PolicyHash:          hashStringsOrdered(app.PolicyUUIDs),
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
	return ctrl.NewControllerManagedBy(mgr).
		For(&cfztv1alpha1.CloudflareExposure{}, builder.WithPredicates(predicate.Or(
			predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}, predicate.Funcs{
				UpdateFunc: func(e event.UpdateEvent) bool {
					return !e.ObjectOld.GetDeletionTimestamp().Equal(e.ObjectNew.GetDeletionTimestamp())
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
		Named("cloudflareexposure").
		WithOptions(controller.Options{
			MaxConcurrentReconciles: 1,
			// Keep retries shorter than half the shortest supported failover lease.
			RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[ctrl.Request](5*time.Millisecond, 5*time.Second),
		}).
		Complete(r)
}

func (r *CloudflareExposureReconciler) exposuresForTunnel(ctx context.Context, tunnelName string) ([]cfztv1alpha1.CloudflareExposure, error) {
	return listExposuresByTunnel(ctx, r.Client, tunnelName)
}

func (r *CloudflareExposureReconciler) exposuresForPolicy(ctx context.Context, policyName string) ([]cfztv1alpha1.CloudflareExposure, error) {
	return listExposuresByPolicy(ctx, r.Client, policyName)
}

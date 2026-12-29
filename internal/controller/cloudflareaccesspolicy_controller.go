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
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/naming"
)

// CloudflareAccessPolicyReconciler reconciles a CloudflareAccessPolicy object.
type CloudflareAccessPolicyReconciler struct {
	Base
	APIReader client.Reader
}

const reasonPolicyCleanupPending = "PolicyCleanupPending"
const reasonConditionalBypassReference = "ConditionalBypassReference"
const reasonPolicyIdentityProviderResolutionFailed = "IdentityProviderResolutionFailed"
const reasonPolicyIdentitySelectorsPending = "IdentitySelectorsPending"
const policyIdentitySelectorsPendingMessage = "Cloudflare could not confirm the policy's identity selectors. Verify that the coordinator supports identity selectors and the requested rules are valid."
const identityPolicyRefresh = 5 * time.Minute

// +kubebuilder:rbac:groups=cfzt.reid.ee,resources=cloudflareaccesspolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cfzt.reid.ee,resources=cloudflareaccesspolicies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=cfzt.reid.ee,resources=cloudflareaccesspolicies/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

func (r *CloudflareAccessPolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var policy cfztv1alpha1.CloudflareAccessPolicy
	if err := r.Get(ctx, req.NamespacedName, &policy); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	ctx = cloudflare.WithScope(ctx, cloudflare.Scope{Kind: "AccessPolicy", UID: string(policy.UID)})

	if !policy.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, &policy)
	}

	if controllerutil.AddFinalizer(&policy, naming.Finalizer) {
		if err := r.Update(ctx, &policy); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	references, err := r.referencedBy(ctx, policy.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	cfClient, err := r.CloudflareClient(ctx, credentialsRefFromAccessPolicy(&policy))
	if err != nil {
		if statusErr := r.setPolicyStatus(ctx, &policy, policy.Status.PolicyId, policy.Status.ObservedRulesHash, references, false, ReasonCredentialsMissing, err.Error()); statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	desired, err := resolveAccessPolicyInput(ctx, &policy, cfClient)
	if err != nil {
		requeue := ctrl.Result{RequeueAfter: 30 * time.Second}
		ready := meta.FindStatusCondition(policy.Status.Conditions, ConditionReady)
		// Losing permission to look up a provider does not invalidate a confirmed policy.
		if !invalidPolicyIdentityProviderReference(err) && policy.Status.PolicyId != "" &&
			ready != nil && ready.Status == metav1.ConditionTrue && ready.ObservedGeneration == policy.Generation {
			return requeue, nil
		}
		return requeue, r.setPolicyStatus(ctx, &policy, policy.Status.PolicyId, policy.Status.ObservedRulesHash, references, false,
			reasonPolicyIdentityProviderResolutionFailed, policyIdentityProviderResolutionMessage(err))
	}
	desiredHash, err := accessPolicyRulesHash(desired)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.protectCoordinatorCleanup(ctx, &policy); err != nil {
		return ctrl.Result{}, err
	}
	var refresh ctrl.Result
	hasIdentity := cloudflare.HasIdentitySelectors(desired.Include, desired.Exclude, desired.Require)
	if hasIdentity {
		refresh.RequeueAfter = identityPolicyRefresh
	}

	if policy.Status.PolicyId == "" {
		return refresh, r.reconcileUntrackedPolicy(ctx, &policy, cfClient.AccessPolicies(), desired, desiredHash, references)
	}

	return r.reconcileTrackedPolicy(ctx, &policy, cfClient.AccessPolicies(), desired, desiredHash, references, refresh)
}

func (r *CloudflareAccessPolicyReconciler) reconcileTrackedPolicy(ctx context.Context, policy *cfztv1alpha1.CloudflareAccessPolicy, policies cloudflare.AccessPolicies, desired cloudflare.AccessPolicyInput, desiredHash string, references []cfztv1alpha1.ReferencedExposure, refresh ctrl.Result) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	cfPolicy, err := policies.Get(ctx, policy.Status.PolicyId)
	if errors.Is(err, cloudflare.ErrNotFound) {
		// Status ID points at a deleted CF policy; clear and requeue.
		if statusErr := r.setPolicyStatus(ctx, policy, "", "", references, false, ReasonReconciled, "tracked Cloudflare Access policy no longer exists, recreating"); statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{RequeueAfter: immediateRequeueDelay}, nil
	}
	if err != nil {
		if errors.Is(err, cloudflare.ErrConflict) {
			return ctrl.Result{}, r.setPolicyStatus(ctx, policy, policy.Status.PolicyId, policy.Status.ObservedRulesHash, references, false, ReasonForeignPolicy, err.Error())
		}
		if errors.Is(err, cloudflare.ErrUnsupportedAccessRule) {
			return ctrl.Result{}, r.setPolicyStatus(ctx, policy, policy.Status.PolicyId, policy.Status.ObservedRulesHash, references, false, ReasonUnsupportedDrift, err.Error())
		}
		return ctrl.Result{}, err
	}
	if cfPolicy.Name != desired.Name {
		return ctrl.Result{}, r.setPolicyStatus(ctx, policy, policy.Status.PolicyId, policy.Status.ObservedRulesHash, references, false, ReasonForeignPolicy, fmt.Sprintf("tracked Cloudflare Access policy %s has name %q, want %q", cfPolicy.ID, cfPolicy.Name, desired.Name))
	}

	if policy.Status.ObservedRulesHash != desiredHash || !accessPolicyMatches(cfPolicy, desired) {
		message, err := r.unsafeManagedBypassUpdate(ctx, policy, cfPolicy.Decision)
		if err != nil {
			return ctrl.Result{}, err
		}
		if message != "" {
			return ctrl.Result{RequeueAfter: 30 * time.Second}, r.setPolicyStatus(ctx, policy, policy.Status.PolicyId, policy.Status.ObservedRulesHash, references, false, reasonConditionalBypassReference, message)
		}
		hasIdentity := cloudflare.HasIdentitySelectors(desired.Include, desired.Exclude, desired.Require)
		desired.UpdateIdentity = cloudflare.HasIdentitySelectors(cfPolicy.Include, cfPolicy.Exclude, cfPolicy.Require)
		updated, err := policies.Update(ctx, policy.Status.PolicyId, desired)
		if errors.Is(err, cloudflare.ErrAccessPending) {
			message := "Waiting for the policy to be detached from shared conditional Bypass applications. Remove or replace the binding across sites and wait for the primary to detach the policy"
			return ctrl.Result{RequeueAfter: 30 * time.Second}, r.setPolicyStatus(ctx, policy, policy.Status.PolicyId, policy.Status.ObservedRulesHash, references, false, reasonConditionalBypassReference, message)
		}
		if errors.Is(err, cloudflare.ErrConflict) {
			return ctrl.Result{}, r.setPolicyStatus(ctx, policy, policy.Status.PolicyId, policy.Status.ObservedRulesHash, references, false, ReasonForeignPolicy, err.Error())
		}
		if (hasIdentity || desired.UpdateIdentity) && (errors.Is(err, cloudflare.ErrInvalid) || err == nil && !accessPolicyRulesMatch(updated, desired)) {
			return ctrl.Result{RequeueAfter: 30 * time.Second}, r.setPolicyStatus(ctx, policy, policy.Status.PolicyId, policy.Status.ObservedRulesHash, references, false,
				reasonPolicyIdentitySelectorsPending, policyIdentitySelectorsPendingMessage)
		}
		if err != nil {
			return ctrl.Result{}, err
		}
		r.Recorder.Eventf(policy, corev1.EventTypeNormal, EventUpdatedAccessPolicy, "Updated Cloudflare Access policy %s", updated.ID)
		log.V(1).Info("CloudflareAccessPolicy updated", "policyID", updated.ID)
		return refresh, r.setPolicyStatus(ctx, policy, policy.Status.PolicyId, desiredHash, references, true, ReasonReconciled, "Cloudflare Access policy reconciled")
	}

	log.V(1).Info("CloudflareAccessPolicy reconciled", "policyID", policy.Status.PolicyId)
	return refresh, r.setPolicyStatus(ctx, policy, policy.Status.PolicyId, desiredHash, references, true, ReasonReconciled, "Cloudflare Access policy reconciled")
}

func invalidPolicyIdentityProviderReference(err error) bool {
	return errors.Is(err, cloudflare.ErrNotFound) || errors.Is(err, cloudflare.ErrConflict) || errors.Is(err, cloudflare.ErrInvalid)
}

func policyIdentityProviderResolutionMessage(err error) string {
	switch {
	case errors.Is(err, cloudflare.ErrNotFound):
		return "A loginMethod identity provider could not be found in the Cloudflare account."
	case errors.Is(err, cloudflare.ErrConflict):
		return "A loginMethod name matches more than one Cloudflare identity provider. Select the provider by UUID."
	case errors.Is(err, cloudflare.ErrForbidden):
		return "The coordinator could not read Cloudflare identity providers. Check the site's authorization and the coordinator token's permissions."
	case errors.Is(err, cloudflare.ErrInvalid):
		return "The coordinator rejected the loginMethod identity provider lookup. Verify that it supports identity provider references."
	default:
		return "Cloudflare identity providers could not be resolved. The operator will retry."
	}
}

func (r *CloudflareAccessPolicyReconciler) unsafeManagedBypassUpdate(ctx context.Context, policy *cfztv1alpha1.CloudflareAccessPolicy, liveDecision string) (string, error) {
	if policy.Spec.Decision != cloudflare.AccessDecisionBypass {
		return "", nil
	}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	var exposures cfztv1alpha1.CloudflareExposureList
	if err := reader.List(ctx, &exposures); err != nil {
		return "", err
	}
	conditional := conditionalManagedBypass(policy)
	for i := range exposures.Items {
		exposure := &exposures.Items[i]
		if !protectedPathExposure(exposure) || !incompatibleBypassReference(exposure, policy, conditional) {
			continue
		}
		key := client.ObjectKeyFromObject(exposure)
		if conditional {
			if exposure.Spec.Failover != nil {
				return fmt.Sprintf("CloudflareExposure %s uses this policy in an unmarked binding on a shared conditional Bypass application. Remove or replace the binding across sites and wait for the primary to detach the policy before changing the decision to Bypass", key), nil
			}
			return fmt.Sprintf("CloudflareExposure %s uses this policy in an unmarked binding on an application with conditional Bypass. Mark the binding with bypass: true or remove the reference before changing the decision to Bypass", key), nil
		}
		return fmt.Sprintf("CloudflareExposure %s uses this policy in an application with conditional Bypass. The policy must be conditional Bypass to keep it attached with this decision", key), nil
	}
	return r.checkServingBypassReferences(ctx, reader, exposures.Items, policy, conditional, liveDecision)
}

func incompatibleBypassReference(exposure *cfztv1alpha1.CloudflareExposure, policy *cfztv1alpha1.CloudflareAccessPolicy, conditional bool) bool {
	for _, app := range effectiveAccessTargets(exposure) {
		if hasAccessBypass(app.Policies) && slices.ContainsFunc(app.Policies, func(binding cfztv1alpha1.AccessApplicationPolicyBinding) bool {
			return (!conditional || !binding.Bypass) && bindingReferencesPolicy(binding, policy)
		}) {
			return true
		}
	}
	return false
}

func bindingReferencesPolicy(binding cfztv1alpha1.AccessApplicationPolicyBinding, policy *cfztv1alpha1.CloudflareAccessPolicy) bool {
	return binding.PolicyRef.Name == policy.Name || binding.PolicyRef.UUID == policy.Status.PolicyId
}

// Check the applied ingress as well as current bindings. A spec edit can
// remove a policy before cloudflared has confirmed a blocked replacement.
func (r *CloudflareAccessPolicyReconciler) checkServingBypassReferences(ctx context.Context, reader client.Reader, exposures []cfztv1alpha1.CloudflareExposure, policy *cfztv1alpha1.CloudflareAccessPolicy, conditional bool, liveDecision string) (string, error) {
	tunnels := make(map[string]*cfztv1alpha1.CloudflareTunnel)
	retainsConditional := conditional && liveDecision == cloudflare.AccessDecisionBypass
	for i := range exposures {
		exposure := &exposures[i]
		if !protectedPathExposure(exposure) {
			continue
		}
		name := exposure.Spec.TunnelRef.Name
		tunnel, found := tunnels[name]
		if !found {
			tunnel = new(cfztv1alpha1.CloudflareTunnel)
			if err := reader.Get(ctx, client.ObjectKey{Name: name}, tunnel); err != nil && !apierrors.IsNotFound(err) {
				return "", err
			}
			tunnels[name] = tunnel
		}
		// Confirmed 503 on this tunnel leaves the shared application and the
		// peer tunnel unaffected. An unrestricted Bypass edit needs the policy
		// detached from shared applications even when this site is standby.
		shared := exposure.Spec.Failover != nil && !conditional && tunnel.Name != ""
		var ids map[string]bool
		if !shared {
			ids = possiblyServingBypassApps(ctx, reader, exposure, tunnel)
			if len(ids) == 0 {
				continue
			}
		}
		pending, err := r.liveBypassReference(ctx, reader, tunnel, exposure, ids, policy, shared, retainsConditional)
		if err != nil {
			return "", err
		}
		if pending {
			if shared {
				return fmt.Sprintf("Waiting for the policy to be detached from the shared Access applications for CloudflareExposure %s before updating it to unrestricted Bypass", client.ObjectKeyFromObject(exposure)), nil
			}
			return fmt.Sprintf("Waiting for CloudflareExposure %s to confirm the ingress and Access application changes before updating the Bypass policy", client.ObjectKeyFromObject(exposure)), nil
		}
	}
	return "", nil
}

func possiblyServingBypassApps(ctx context.Context, reader client.Reader, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel) map[string]bool {
	if tunnel.Status.TunnelId == "" {
		return nil
	}
	status := exposure.Status.Cloudflare
	route := tunnelRouteForExposure(tunnel, exposure)
	ids := make(map[string]bool)
	if route != nil && !route.AccessBlocked {
		if route.AccessBypass && route.AccessAppID != "" {
			ids[route.AccessAppID] = true
		}
		for _, path := range route.PathOrigins {
			if path.AccessBypass && path.AccessAppID != "" {
				ids[path.AccessAppID] = true
			}
		}
	}
	if tunnel.Status.PendingIngressDocHash != "" {
		// A pending write may already have opened an application even when the
		// accepted tunnel status still reports blocked ingress.
		for _, app := range status.AccessApplications {
			if app.AppID != "" {
				ids[app.AppID] = true
			}
		}
	}
	if len(ids) != 0 && route != nil && route.RoutesAccessHash != "" && status.RoutesAccessReady &&
		status.RoutesAccessTunnelID == tunnel.Status.TunnelId && status.RoutesAccessHash == route.RoutesAccessHash {
		if hash, err := routedAccessHash(ctx, reader, exposure); err == nil && hash == route.RoutesAccessHash {
			// Stable applications are covered by the current binding check.
			return nil
		}
	}
	return ids
}

func (r *CloudflareAccessPolicyReconciler) liveBypassReference(ctx context.Context, reader client.Reader, tunnel *cfztv1alpha1.CloudflareTunnel, exposure *cfztv1alpha1.CloudflareExposure, ids map[string]bool, policy *cfztv1alpha1.CloudflareAccessPolicy, shared, retainsConditional bool) (bool, error) {
	ref := credentialsRefFromTunnel(tunnel)
	if policyRef := credentialsRefFromAccessPolicy(policy); ref != policyRef {
		policyAccount, _, err := cloudflare.Load(ctx, reader, policyRef)
		if err != nil {
			return false, err
		}
		tunnelAccount, _, err := cloudflare.Load(ctx, reader, ref)
		if err != nil || tunnelAccount != policyAccount {
			return false, err
		}
	}
	ctx = cloudflare.WithScope(ctx, exposureScope(exposure, tunnel.Status.TunnelId))
	cfClient, err := r.CloudflareClient(ctx, ref)
	if err != nil {
		return false, err
	}
	apps, err := cfClient.AccessApplications().List(ctx, exposure.Spec.Hostname)
	if err != nil {
		return false, err
	}
	owner := exposureOwner(exposure)
	for _, app := range apps {
		if !shared && !ids[app.ID] {
			continue
		}
		if !owner.MatchesTags(app.Tags) || len(app.PolicyUUIDs) == 0 {
			// The coordinator omits live policy details when ownership cannot be confirmed.
			return true, nil
		}
		if slices.Contains(app.PolicyUUIDs, policy.Status.PolicyId) &&
			(!retainsConditional || !currentBypassBinding(exposure, app, policy)) {
			return true, nil
		}
	}
	return false, nil
}

func currentBypassBinding(exposure *cfztv1alpha1.CloudflareExposure, app cloudflare.AccessApplication, policy *cfztv1alpha1.CloudflareAccessPolicy) bool {
	for _, target := range effectiveAccessTargets(exposure) {
		if len(target.Domains) == 1 && len(app.Domains) == 1 && string(target.Domains[0]) == app.Domains[0] &&
			slices.ContainsFunc(target.Policies, func(binding cfztv1alpha1.AccessApplicationPolicyBinding) bool {
				return binding.Bypass && bindingReferencesPolicy(binding, policy)
			}) {
			return true
		}
	}
	return false
}

func (r *CloudflareAccessPolicyReconciler) reconcileUntrackedPolicy(ctx context.Context, policy *cfztv1alpha1.CloudflareAccessPolicy, policies cloudflare.AccessPolicies, desired cloudflare.AccessPolicyInput, desiredHash string, references []cfztv1alpha1.ReferencedExposure) error {
	name := desired.Name
	existing, err := policies.List(ctx)
	if err != nil {
		return err
	}
	for _, p := range existing {
		if p.Name != name {
			continue
		}
		cfPolicy, err := policies.Get(ctx, p.ID)
		if err != nil {
			if errors.Is(err, cloudflare.ErrConflict) {
				return r.setPolicyStatus(ctx, policy, "", "", references, false, ReasonForeignPolicy, fmt.Sprintf("Cloudflare Access policy %q already exists without a coordinator ownership binding", name))
			}
			if errors.Is(err, cloudflare.ErrUnsupportedAccessRule) {
				return r.setPolicyStatus(ctx, policy, "", "", references, false, ReasonForeignPolicy, fmt.Sprintf("Cloudflare Access policy %q already exists without local ownership record and has unsupported rules", name))
			}
			return err
		}
		if accessPolicyMatches(cfPolicy, desired) {
			if err := r.setPolicyStatus(ctx, policy, cfPolicy.ID, desiredHash, references, true, ReasonReconciled, "Cloudflare Access policy identity recovered"); err != nil {
				return err
			}
			r.Recorder.Eventf(policy, corev1.EventTypeNormal, EventRecoveredAccessPolicy, "Recovered Cloudflare Access policy %s from exact name and rules match", cfPolicy.ID)
			return nil
		}
		return r.setPolicyStatus(ctx, policy, "", "", references, false, ReasonForeignPolicy, fmt.Sprintf("Cloudflare Access policy %q already exists without local ownership record", name))
	}
	created, err := policies.Create(ctx, desired)
	if errors.Is(err, cloudflare.ErrConflict) {
		return r.setPolicyStatus(ctx, policy, "", "", references, false, ReasonForeignPolicy, err.Error())
	}
	if cloudflare.HasIdentitySelectors(desired.Include, desired.Exclude, desired.Require) && (errors.Is(err, cloudflare.ErrInvalid) || err == nil && !accessPolicyRulesMatch(created, desired)) {
		var id string
		if created != nil {
			id = created.ID
		}
		return r.setPolicyStatus(ctx, policy, id, "", references, false, reasonPolicyIdentitySelectorsPending, policyIdentitySelectorsPendingMessage)
	}
	if err != nil {
		return err
	}
	if err := r.setPolicyStatus(ctx, policy, created.ID, desiredHash, references, true, ReasonReconciled, "Cloudflare Access policy reconciled"); err != nil {
		return err
	}
	r.Recorder.Eventf(policy, corev1.EventTypeNormal, EventCreatedAccessPolicy, "Created Cloudflare Access policy %s", created.ID)
	logf.FromContext(ctx).V(1).Info("CloudflareAccessPolicy created", "policyID", created.ID)
	return nil
}

func (r *CloudflareAccessPolicyReconciler) reconcileDelete(ctx context.Context, policy *cfztv1alpha1.CloudflareAccessPolicy) (ctrl.Result, error) {
	if !hasCloudflareFinalizer(policy) {
		return ctrl.Result{}, nil
	}
	references, err := r.referencedBy(ctx, policy.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(references) > 0 {
		policy.Status.ReferencedBy = references
		policy.Status.ReferencedByCount = int32(len(references))
		setCondition(&policy.Status.Conditions, ConditionReady, metav1.ConditionFalse, ReasonBlockedByExposures, "CloudflareAccessPolicy still has referencing CloudflareExposures", policy.Generation)
		setCondition(&policy.Status.Conditions, ConditionProgressing, metav1.ConditionTrue, ReasonBlockedByExposures, "waiting for CloudflareExposures to stop referencing this policy", policy.Generation)
		if err := r.Status().Update(ctx, policy); err != nil {
			return ctrl.Result{}, err
		}
		r.Recorder.Eventf(policy, corev1.EventTypeWarning, EventBlockedByExposures, "Deletion blocked by %d CloudflareExposure resources", len(references))
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	needsCleanup := controllerutil.ContainsFinalizer(policy, coordinatorCleanupFinalizer)
	if policy.Status.PolicyId != "" || needsCleanup {
		cfClient, err := r.CloudflareClient(ctx, credentialsRefFromAccessPolicy(policy))
		if err != nil {
			if statusErr := r.setPolicyStatus(ctx, policy, policy.Status.PolicyId, policy.Status.ObservedRulesHash, references, false, ReasonCredentialsMissing, err.Error()); statusErr != nil {
				return ctrl.Result{}, statusErr
			}
			return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
		}
		if policy.Status.PolicyId != "" {
			err := r.deleteTrackedPolicy(ctx, policy, cfClient)
			if errors.Is(err, errForeignPolicy) {
				return ctrl.Result{RequeueAfter: 30 * time.Second}, r.SetReady(ctx, policy, &policy.Status.Conditions, policy.Generation, false, ReasonForeignPolicy, "deletion blocked because ownership of the Cloudflare Access policy could not be established")
			}
			if err != nil && !errors.Is(err, cloudflare.ErrNotFound) {
				return ctrl.Result{}, err
			}
			if err == nil {
				r.Recorder.Eventf(policy, corev1.EventTypeNormal, EventDeletedAccessPolicy, "Deleted Cloudflare Access policy %s", policy.Status.PolicyId)
			}
		}
		if needsCleanup {
			if err := cloudflare.CleanupPending(ctx, cfClient); err != nil && !errors.Is(err, cloudflare.ErrNotFound) {
				statusErr := r.setPolicyStatus(ctx, policy, policy.Status.PolicyId, policy.Status.ObservedRulesHash, references, false, reasonPolicyCleanupPending,
					"The coordinator could not confirm Access policy cleanup. The operator will retry. If this persists, ask the coordinator administrator to investigate the policy's ownership and Cloudflare API access.")
				return ctrl.Result{}, errors.Join(fmt.Errorf("clean up pending Cloudflare Access policy: %w", err), statusErr)
			}
		}
	}
	return ctrl.Result{}, r.removeCloudflareFinalizers(ctx, policy)
}

var errForeignPolicy = errors.New("foreign Cloudflare Access policy")

func (r *CloudflareAccessPolicyReconciler) deleteTrackedPolicy(ctx context.Context, policy *cfztv1alpha1.CloudflareAccessPolicy, cfClient cloudflare.Client) error {
	cfPolicy, err := cfClient.AccessPolicies().GetMetadata(ctx, policy.Status.PolicyId)
	if errors.Is(err, cloudflare.ErrConflict) {
		return errForeignPolicy
	}
	if err != nil {
		return err
	}
	if cfPolicy.Name != desiredPolicyName(policy) {
		return errForeignPolicy
	}
	return cfClient.AccessPolicies().Delete(ctx, policy.Status.PolicyId)
}

func (r *CloudflareAccessPolicyReconciler) setPolicyStatus(ctx context.Context, policy *cfztv1alpha1.CloudflareAccessPolicy, policyID, observedRulesHash string, referencedBy []cfztv1alpha1.ReferencedExposure, ready bool, reason, message string) error {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &cfztv1alpha1.CloudflareAccessPolicy{}
		if err := reader.Get(ctx, types.NamespacedName{Name: policy.Name}, latest); err != nil {
			return err
		}
		if latest.UID != policy.UID {
			return nil
		}
		if latest.Generation != policy.Generation {
			// Keep the ID of a newly created or recovered policy for the next reconcile.
			if policyID != "" && policy.Status.PolicyId == "" && latest.Status.PolicyId == "" {
				latest.Status.PolicyId = policyID
				return r.Status().Update(ctx, latest)
			}
			return nil
		}
		return r.setReady(ctx, latest, &latest.Status.Conditions, latest.Generation, ready, reason, message, func() {
			latest.Status.PolicyId = policyID
			latest.Status.ObservedRulesHash = observedRulesHash
			if referencedBy != nil {
				latest.Status.ReferencedBy = referencedBy
				latest.Status.ReferencedByCount = int32(len(referencedBy))
			}
		})
	})
}

// SetupWithManager wires the controller.
func (r *CloudflareAccessPolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// MaxConcurrentReconciles=1 per AGENTS.md ## Code Rules (mirror Tunnel + Exposure).
	return ctrl.NewControllerManagedBy(mgr).
		For(&cfztv1alpha1.CloudflareAccessPolicy{}).
		Watches(&cfztv1alpha1.CloudflareExposure{}, handler.EnqueueRequestsFromMapFunc(enqueueNamed(func(exposure *cfztv1alpha1.CloudflareExposure) []types.NamespacedName {
			names := exposurePolicyRefNames(exposure)
			requests := make([]types.NamespacedName, 0, len(names))
			for _, name := range names {
				requests = append(requests, types.NamespacedName{Name: name})
			}
			return requests
		})), builder.WithPredicates(exposureDependencyChanges)).
		Named("cloudflareaccesspolicy").
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(r)
}

func desiredPolicyName(policy *cfztv1alpha1.CloudflareAccessPolicy) string {
	base := policy.Name
	if policy.Spec.PolicyName != "" {
		base = policy.Spec.PolicyName
	}
	return base + "-cfzt"
}

func buildAccessPolicyInput(policy *cfztv1alpha1.CloudflareAccessPolicy, name string) cloudflare.AccessPolicyInput {
	return cloudflare.AccessPolicyInput{
		Name:                         name,
		Decision:                     policy.Spec.Decision,
		Include:                      translateRules(policy.Spec.Rules.Include),
		Exclude:                      translateRules(policy.Spec.Rules.Exclude),
		Require:                      translateRules(policy.Spec.Rules.Require),
		SessionDuration:              policy.Spec.SessionDuration,
		PurposeJustificationRequired: policy.Spec.PurposeJustification.Required,
		PurposeJustificationPrompt:   policy.Spec.PurposeJustification.Prompt,
	}
}

func accessPolicyHasIdentitySelectors(rules cfztv1alpha1.AccessRules) bool {
	hasIdentity := func(rule cfztv1alpha1.AccessRule) bool {
		return rule.LoginMethod != nil || rule.AuthenticationMethod != ""
	}
	return slices.ContainsFunc(rules.Include, hasIdentity) || slices.ContainsFunc(rules.Exclude, hasIdentity) || slices.ContainsFunc(rules.Require, hasIdentity)
}

func resolveAccessPolicyInput(ctx context.Context, policy *cfztv1alpha1.CloudflareAccessPolicy, cfClient cloudflare.Client) (cloudflare.AccessPolicyInput, error) {
	input := buildAccessPolicyInput(policy, desiredPolicyName(policy))
	if accessPolicyHasIdentitySelectors(policy.Spec.Rules) && input.Decision != "allow" && input.Decision != "deny" {
		return input, cloudflare.ErrInvalid
	}
	var refs []cloudflare.IdentityProviderRef
	var targets []*string
	rules := policy.Spec.Rules
	for _, list := range []struct {
		source []cfztv1alpha1.AccessRule
		target []cloudflare.AccessRule
	}{{rules.Include, input.Include}, {rules.Exclude, input.Exclude}, {rules.Require, input.Require}} {
		for i, rule := range list.source {
			if rule.LoginMethod != nil {
				ref := rule.LoginMethod
				refs = append(refs, cloudflare.IdentityProviderRef{Name: ref.Name, UUID: ref.UUID})
				targets = append(targets, &list.target[i].LoginMethod)
			}
		}
	}
	if len(refs) == 0 {
		return input, nil
	}
	ids, err := cfClient.IdentityProviders().Resolve(ctx, refs)
	if err != nil {
		return input, err
	}
	if len(ids) != len(targets) {
		return input, cloudflare.ErrUnavailable
	}
	for i, id := range ids {
		if !canonicalIdentityProviderID(id) || (refs[i].UUID != "" && refs[i].UUID != id) {
			return input, cloudflare.ErrUnavailable
		}
		*targets[i] = id
	}
	return input, nil
}

func accessPolicyMatches(cfPolicy *cloudflare.AccessPolicy, desired cloudflare.AccessPolicyInput) bool {
	if cfPolicy.Name != desired.Name ||
		cfPolicy.Decision != desired.Decision ||
		cfPolicy.SessionDuration != desired.SessionDuration ||
		cfPolicy.PurposeJustificationRequired != desired.PurposeJustificationRequired ||
		cfPolicy.PurposeJustificationPrompt != desired.PurposeJustificationPrompt {
		return false
	}
	return accessPolicyRulesMatch(cfPolicy, desired)
}

func accessPolicyRulesMatch(cfPolicy *cloudflare.AccessPolicy, desired cloudflare.AccessPolicyInput) bool {
	return cfPolicy != nil &&
		cloudflareRulesEqual(cfPolicy.Include, desired.Include) &&
		cloudflareRulesEqual(cfPolicy.Exclude, desired.Exclude) &&
		cloudflareRulesEqual(cfPolicy.Require, desired.Require)
}

func cloudflareRulesEqual(a, b []cloudflare.AccessRule) bool {
	ac := canonicalize(a)
	bc := canonicalize(b)
	return equality.Semantic.DeepEqual(ac, bc)
}

func (r *CloudflareAccessPolicyReconciler) referencedBy(ctx context.Context, policyName string) ([]cfztv1alpha1.ReferencedExposure, error) {
	exposures, err := listExposuresByPolicy(ctx, r.Client, policyName)
	if err != nil {
		return nil, err
	}
	refs := make([]cfztv1alpha1.ReferencedExposure, 0)
	for _, exposure := range exposures {
		refs = append(refs, cfztv1alpha1.ReferencedExposure{
			Namespace: exposure.Namespace,
			Name:      exposure.Name,
			Uid:       exposure.UID,
		})
	}
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].Namespace != refs[j].Namespace {
			return refs[i].Namespace < refs[j].Namespace
		}
		return refs[i].Name < refs[j].Name
	})
	return refs, nil
}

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
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/naming"
	"github.com/andrewreid/cfzt-operator/internal/tunnelconfig"
	"github.com/andrewreid/cfzt-operator/internal/workload"
)

const tunnelScopeKind = "Tunnel"

// CloudflareTunnelReconciler reconciles a CloudflareTunnel object
type CloudflareTunnelReconciler struct {
	Base
	APIReader       client.Reader
	ProbeImage      string
	GatewayAPI      GatewayAPIAvailability
	SiteID          string
	tunnelClock     func() time.Time
	remoteSchedules map[types.NamespacedName]*tunnelRemoteSchedule
}

func (r *CloudflareTunnelReconciler) tunnelReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// +kubebuilder:rbac:groups=cfzt.reid.ee,resources=cloudflaretunnels,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cfzt.reid.ee,resources=cloudflaretunnels/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=cfzt.reid.ee,resources=cloudflaretunnels/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=daemonsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

func (r *CloudflareTunnelReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, reconcileErr error) {
	defer func() {
		if reconcileErr != nil {
			delete(r.remoteSchedules, req.NamespacedName)
		}
	}()
	var tunnel cfztv1alpha1.CloudflareTunnel
	if err := r.tunnelReader().Get(ctx, req.NamespacedName, &tunnel); err != nil {
		delete(r.remoteSchedules, req.NamespacedName)
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	ctx = cloudflare.WithScope(ctx, cloudflare.Scope{Kind: tunnelScopeKind, UID: string(tunnel.UID)})

	if !tunnel.DeletionTimestamp.IsZero() {
		delete(r.remoteSchedules, req.NamespacedName)
		return r.reconcileDelete(ctx, &tunnel)
	}

	if controllerutil.AddFinalizer(&tunnel, naming.Finalizer) {
		if err := r.Update(ctx, &tunnel); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}
	if len(desiredCloudflareTunnelName(&tunnel)) > 120 {
		return ctrl.Result{}, r.setTunnelStatus(ctx, &tunnel, tunnel.Status.TunnelId, naming.TokenSecretName(tunnel.Name), false, ReasonTunnelNameInvalid, "generated Cloudflare tunnel name exceeds 120 characters; recreate the CloudflareTunnel with spec.tunnelName at most 106 characters")
	}

	cfClient, err := r.CloudflareClient(ctx, credentialsRefFromTunnel(&tunnel))
	if err != nil {
		delete(r.remoteSchedules, req.NamespacedName)
		if statusErr := r.setTunnelStatus(ctx, &tunnel, tunnel.Status.TunnelId, naming.TokenSecretName(tunnel.Name), false, ReasonCredentialsMissing, err.Error()); statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	if err := r.protectCoordinatorCleanup(ctx, &tunnel); err != nil {
		return ctrl.Result{}, err
	}

	schedule := r.tunnelRemoteSchedule(&tunnel, cfClient)
	if token := r.scheduledTunnelToken(ctx, &tunnel, schedule); token != "" {
		cloudflare.RecordCoordinatorCacheHit(cloudflare.CoordinatorCacheTunnelRemoteIdentity, tunnelScopeKind, r.SiteID)
		return r.reconcileTunnelOnSchedule(ctx, &tunnel, cfClient, schedule, token)
	}
	cloudflare.RecordCoordinatorCacheMiss(cloudflare.CoordinatorCacheTunnelRemoteIdentity, tunnelScopeKind, r.SiteID)
	cfTunnel, action, err := r.reconcileCloudflareTunnel(ctx, &tunnel, cfClient)
	if err != nil {
		delete(r.remoteSchedules, req.NamespacedName)
		if errors.Is(err, cloudflare.ErrConflict) {
			return ctrl.Result{RequeueAfter: 30 * time.Second}, r.setTunnelStatus(ctx, &tunnel, tunnel.Status.TunnelId, naming.TokenSecretName(tunnel.Name), false, ReasonForeignTunnel, err.Error())
		}
		if errors.Is(err, errForeignTunnel) {
			return ctrl.Result{}, r.setTunnelStatus(ctx, &tunnel, tunnel.Status.TunnelId, naming.TokenSecretName(tunnel.Name), false, ReasonForeignTunnel, err.Error())
		}
		return ctrl.Result{}, err
	}
	if tunnel.Status.TunnelId != cfTunnel.ID {
		if err := r.setTunnelStatus(ctx, &tunnel, cfTunnel.ID, naming.TokenSecretName(tunnel.Name), false, ReasonTunnelCreating, "Cloudflare tunnel identity reconciled"); err != nil {
			return ctrl.Result{}, err
		}
	}
	switch action {
	case tunnelActionCreated:
		r.Recorder.Eventf(&tunnel, corev1.EventTypeNormal, EventCreatedTunnel, "Created Cloudflare tunnel %s", cfTunnel.ID)
	case tunnelActionRecovered:
		r.Recorder.Eventf(&tunnel, corev1.EventTypeNormal, EventRecoveredTunnel, "Recovered Cloudflare tunnel %s from generated name %s", cfTunnel.ID, cfTunnel.Name)
	}

	token, err := cfClient.Tunnels().Token(ctx, cfTunnel.ID)
	if err != nil {
		if statusErr := r.setTunnelStatus(ctx, &tunnel, cfTunnel.ID, naming.TokenSecretName(tunnel.Name), false, ReasonTokenFetchFailed, err.Error()); statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{}, fmt.Errorf("%s: %w", ReasonTokenFetchFailed, err)
	}

	if err := r.upsertTokenSecret(ctx, &tunnel, token); err != nil {
		return ctrl.Result{}, err
	}
	schedule = r.tunnelRemoteSchedule(&tunnel, cfClient)
	schedule.tokenChecksum = workload.TokenChecksum(token)
	schedule.refreshAt = r.tunnelTime().Add(publicationRefreshInterval)
	return r.reconcileTunnelOnSchedule(ctx, &tunnel, cfClient, schedule, token)
}

func (r *CloudflareTunnelReconciler) reconcileDelete(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel) (ctrl.Result, error) {
	if !hasCloudflareFinalizer(tunnel) {
		return ctrl.Result{}, nil
	}
	exposures, err := r.referencingExposures(ctx, tunnel.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(exposures) > 0 {
		if err := r.withdrawTerminatingPathExposures(ctx, tunnel, exposures); err != nil {
			return ctrl.Result{}, err
		}
		setCondition(&tunnel.Status.Conditions, ConditionReady, metav1.ConditionFalse, ReasonBlockedByExposures, "CloudflareTunnel still has referencing CloudflareExposures", tunnel.Generation)
		setCondition(&tunnel.Status.Conditions, ConditionProgressing, metav1.ConditionTrue, ReasonBlockedByExposures, "waiting for CloudflareExposures to be deleted", tunnel.Generation)
		if err := r.Status().Update(ctx, tunnel); err != nil {
			return ctrl.Result{}, err
		}
		r.Recorder.Eventf(tunnel, corev1.EventTypeWarning, EventBlockedByExposures, "Deletion blocked by %d CloudflareExposure resources", len(exposures))
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	routes, err := r.referencingRoutes(ctx, tunnel.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(routes) > 0 {
		setCondition(&tunnel.Status.Conditions, ConditionReady, metav1.ConditionFalse, ReasonBlockedByRoutes, "CloudflareTunnel still has referencing CloudflareTunnelRoutes", tunnel.Generation)
		setCondition(&tunnel.Status.Conditions, ConditionProgressing, metav1.ConditionTrue, ReasonBlockedByRoutes, "waiting for CloudflareTunnelRoutes to be deleted", tunnel.Generation)
		if err := r.Status().Update(ctx, tunnel); err != nil {
			return ctrl.Result{}, err
		}
		r.Recorder.Eventf(tunnel, corev1.EventTypeWarning, EventBlockedByRoutes, "Deletion blocked by %d CloudflareTunnelRoute resources", len(routes))
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	waitingForWorkload, err := r.ensureCloudflaredStopped(ctx, tunnel)
	if err != nil {
		return ctrl.Result{}, err
	}
	if waitingForWorkload {
		if err := r.SetReady(ctx, tunnel, &tunnel.Status.Conditions, tunnel.Generation, false, ReasonWorkloadNotReady, "waiting for cloudflared DaemonSet to terminate before deleting Cloudflare tunnel"); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}
	if err := r.deleteTunnelProbeSecret(ctx, tunnel); err != nil {
		return ctrl.Result{}, err
	}
	needsCleanup := controllerutil.ContainsFinalizer(tunnel, coordinatorCleanupFinalizer)
	if tunnel.Status.TunnelId != "" || needsCleanup {
		cfClient, err := r.CloudflareClient(ctx, credentialsRefFromTunnel(tunnel))
		if err != nil {
			if statusErr := r.setTunnelStatus(ctx, tunnel, tunnel.Status.TunnelId, naming.TokenSecretName(tunnel.Name), false, ReasonCredentialsMissing, err.Error()); statusErr != nil {
				return ctrl.Result{}, statusErr
			}
			return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
		}
		if tunnel.Status.TunnelId != "" {
			err := r.deleteTrackedTunnel(ctx, tunnel, cfClient)
			if errors.Is(err, errForeignTunnel) {
				return ctrl.Result{RequeueAfter: 30 * time.Second}, r.SetReady(ctx, tunnel, &tunnel.Status.Conditions, tunnel.Generation, false, ReasonForeignTunnel, "deletion blocked because ownership of the Cloudflare tunnel could not be established")
			}
			if err != nil && !errors.Is(err, cloudflare.ErrNotFound) {
				return ctrl.Result{}, err
			}
			if err == nil {
				r.Recorder.Eventf(tunnel, corev1.EventTypeNormal, EventDeletedTunnel, "Deleted Cloudflare tunnel %s", tunnel.Status.TunnelId)
			}
		}
		if needsCleanup {
			if err := cloudflare.CleanupPending(ctx, cfClient); err != nil && !errors.Is(err, cloudflare.ErrNotFound) {
				return ctrl.Result{}, fmt.Errorf("clean up pending Cloudflare tunnel: %w", err)
			}
		}
	}
	if err := r.deleteNamespaced(ctx, &corev1.Secret{}, tunnel.Spec.Cloudflared.Namespace, naming.TokenSecretName(tunnel.Name)); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, r.removeCloudflareFinalizers(ctx, tunnel)
}

// A terminating protected Exposure retains its finalizer until ingress is
// withdrawn. Allow that withdrawal even when the tunnel is also terminating.
func (r *CloudflareTunnelReconciler) withdrawTerminatingPathExposures(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, exposures []cfztv1alpha1.CloudflareExposure) error {
	if tunnel.Status.TunnelId == "" {
		return nil
	}
	current, err := r.currentBoundExposures(ctx, tunnel.Name, exposures)
	if err != nil {
		return err
	}
	withdrawn := make(map[types.UID]bool)
	for i := range current {
		exposure := &current[i]
		if protectedPathExposure(exposure) && !exposure.DeletionTimestamp.IsZero() && !pathExposureWithdrawn(tunnel, exposure) {
			withdrawn[exposure.UID] = true
		}
	}
	if len(withdrawn) == 0 {
		return nil
	}
	cfClient, err := r.CloudflareClient(ctx, credentialsRefFromTunnel(tunnel))
	if err != nil {
		return err
	}
	return r.publishRouteWithdrawals(ctx, tunnel, cfClient, current, tunnelconfig.PlanOptions{Withdrawn: withdrawn})
}

func (r *CloudflareTunnelReconciler) deleteTrackedTunnel(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client) error {
	cfTunnel, err := cfClient.Tunnels().Get(ctx, tunnel.Status.TunnelId)
	if errors.Is(err, cloudflare.ErrConflict) {
		return errForeignTunnel
	}
	if err != nil {
		return err
	}
	if cfTunnel.Name != desiredCloudflareTunnelName(tunnel) && cfTunnel.Name != tunnel.Spec.TunnelName {
		return errForeignTunnel
	}
	return cfClient.Tunnels().Delete(ctx, tunnel.Status.TunnelId)
}

func (r *CloudflareTunnelReconciler) ensureCloudflaredStopped(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel) (bool, error) {
	var ds appsv1.DaemonSet
	key := types.NamespacedName{Namespace: tunnel.Spec.Cloudflared.Namespace, Name: naming.DaemonSetName(tunnel.Name)}
	if err := r.tunnelReader().Get(ctx, key, &ds); err == nil {
		if isTunnelWorkloadOwned(&ds, tunnel) {
			if ds.DeletionTimestamp.IsZero() {
				if err := r.Delete(ctx, &ds, client.Preconditions{UID: &ds.UID, ResourceVersion: &ds.ResourceVersion}); client.IgnoreNotFound(err) != nil {
					return false, err
				}
			}
			return true, nil
		}
	} else if !apierrors.IsNotFound(err) {
		return false, err
	}

	var pods corev1.PodList
	if err := r.tunnelReader().List(ctx, &pods, client.InNamespace(tunnel.Spec.Cloudflared.Namespace), client.MatchingLabels(workload.Labels(tunnel.Name))); err != nil {
		return false, err
	}
	return len(pods.Items) > 0, nil
}

func (r *CloudflareTunnelReconciler) referencingExposures(ctx context.Context, tunnelName string) ([]cfztv1alpha1.CloudflareExposure, error) {
	return listExposuresByTunnel(ctx, r.Client, tunnelName)
}

func (r *CloudflareTunnelReconciler) referencingRoutes(ctx context.Context, tunnelName string) ([]cfztv1alpha1.CloudflareTunnelRoute, error) {
	return listRoutesByTunnel(ctx, r.Client, tunnelName)
}

func (r *CloudflareTunnelReconciler) deleteNamespaced(ctx context.Context, obj client.Object, namespace, name string) error {
	obj.SetNamespace(namespace)
	obj.SetName(name)
	if err := r.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

var errForeignTunnel = errors.New("foreign tunnel")

const (
	tunnelActionNone      = ""
	tunnelActionCreated   = "created"
	tunnelActionRecovered = "recovered"
)

func (r *CloudflareTunnelReconciler) reconcileCloudflareTunnel(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client) (*cloudflare.Tunnel, string, error) {
	desiredName := desiredCloudflareTunnelName(tunnel)
	if tunnel.Status.TunnelId != "" {
		cfTunnel, err := cfClient.Tunnels().Get(ctx, tunnel.Status.TunnelId)
		switch {
		case errors.Is(err, cloudflare.ErrNotFound):
			// Recover or recreate the tunnel by name while retaining the old ID
			// until the status write can also reset its accepted configuration.
		case err != nil:
			return nil, tunnelActionNone, err
		case cfTunnel.Name == desiredName:
			return cfTunnel, tunnelActionNone, nil
		case cfTunnel.Name == tunnel.Spec.TunnelName:
			renamed, err := cfClient.Tunnels().Rename(ctx, cfTunnel.ID, cloudflare.RenameTunnelInput{Name: desiredName})
			if err != nil {
				return nil, tunnelActionNone, err
			}
			r.Recorder.Eventf(tunnel, corev1.EventTypeNormal, EventRenamedTunnel, "Renamed Cloudflare tunnel %s from %s to %s", renamed.ID, tunnel.Spec.TunnelName, desiredName)
			return renamed, tunnelActionNone, nil
		default:
			return nil, tunnelActionNone, fmt.Errorf("%w: tracked Cloudflare tunnel %s has name %q, want %q", errForeignTunnel, cfTunnel.ID, cfTunnel.Name, desiredName)
		}
	}

	existing, err := cfClient.Tunnels().List(ctx, desiredName)
	if err != nil {
		return nil, tunnelActionNone, err
	}
	if len(existing) == 1 {
		return &existing[0], tunnelActionRecovered, nil
	}
	if len(existing) > 1 {
		return nil, tunnelActionNone, fmt.Errorf("%w: multiple Cloudflare tunnels named %q exist without local ownership record", errForeignTunnel, desiredName)
	}

	legacyExisting, err := cfClient.Tunnels().List(ctx, tunnel.Spec.TunnelName)
	if err != nil {
		return nil, tunnelActionNone, err
	}
	if len(legacyExisting) > 0 {
		return nil, tunnelActionNone, fmt.Errorf("%w: legacy Cloudflare tunnel name %q exists without local ownership record; patch status.tunnelId or delete the remote tunnel", errForeignTunnel, tunnel.Spec.TunnelName)
	}

	cfTunnel, err := cfClient.Tunnels().Create(ctx, cloudflare.CreateTunnelInput{Name: desiredName, ConfigSrc: "cloudflare"})
	if err != nil {
		return nil, tunnelActionNone, err
	}
	return cfTunnel, tunnelActionCreated, nil
}

func desiredCloudflareTunnelName(tunnel *cfztv1alpha1.CloudflareTunnel) string {
	sum := sha256.Sum256([]byte(string(tunnel.UID)))
	return fmt.Sprintf("%s-cfzt-%x", tunnel.Spec.TunnelName, sum[:4])
}

func (r *CloudflareTunnelReconciler) upsertTokenSecret(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, token string) error {
	var secret corev1.Secret
	key := types.NamespacedName{Namespace: tunnel.Spec.Cloudflared.Namespace, Name: naming.TokenSecretName(tunnel.Name)}
	if err := r.Get(ctx, key, &secret); err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
		secret = *workload.TokenSecret(tunnel, token)
		if err := controllerutil.SetControllerReference(tunnel, &secret, r.Scheme); err != nil {
			return err
		}
		return r.Create(ctx, &secret)
	}
	before := secret.DeepCopy()
	workload.ApplyTokenSecret(&secret, tunnel, token)
	if err := controllerutil.SetControllerReference(tunnel, &secret, r.Scheme); err != nil {
		return err
	}
	if equality.Semantic.DeepEqual(before.Labels, secret.Labels) &&
		equality.Semantic.DeepEqual(before.OwnerReferences, secret.OwnerReferences) &&
		equality.Semantic.DeepEqual(before.Type, secret.Type) &&
		equality.Semantic.DeepEqual(before.Data, secret.Data) {
		return nil
	}
	return r.Update(ctx, &secret)
}

func (r *CloudflareTunnelReconciler) daemonSetReady(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel) (bool, error) {
	var ds appsv1.DaemonSet
	key := types.NamespacedName{Namespace: tunnel.Spec.Cloudflared.Namespace, Name: naming.DaemonSetName(tunnel.Name)}
	if err := r.tunnelReader().Get(ctx, key, &ds); err != nil {
		return false, err
	}
	return ds.Status.NumberReady > 0, nil
}

func (r *CloudflareTunnelReconciler) setTunnelStatus(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, tunnelID, tokenSecretName string, ready bool, reason, message string) error {
	return r.setReady(ctx, tunnel, &tunnel.Status.Conditions, tunnel.Generation, ready, reason, message, func() {
		if tunnel.Status.TunnelId != tunnelID {
			tunnel.Status.IngressDocHash = ""
			tunnel.Status.IngressObservedGeneration = 0
			tunnel.Status.PendingIngressDocHash = ""
			tunnel.Status.Routes = nil
		}
		tunnel.Status.TunnelId = tunnelID
		tunnel.Status.TokenSecretRef.Name = tokenSecretName
		if tunnel.Spec.Dns.Manage {
			tunnel.Status.DnsMode = "managed"
		} else {
			tunnel.Status.DnsMode = "external"
		}
	})
}

// SetupWithManager sets up the controller with the Manager.
var tunnelExposureChanges = predicate.Or(exposureDependencyChanges, predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		before := e.ObjectOld.(*cfztv1alpha1.CloudflareExposure)
		after := e.ObjectNew.(*cfztv1alpha1.CloudflareExposure)
		if len(after.Spec.Routes) == 0 || !after.Spec.Access.Enabled {
			return false
		}
		old, current := before.Status.Cloudflare, after.Status.Cloudflare
		return old.RoutesAccessHash != current.RoutesAccessHash || old.RoutesAccessReady != current.RoutesAccessReady ||
			old.RoutesAccessObservedGeneration != current.RoutesAccessObservedGeneration || old.RoutesAccessRouteHash != current.RoutesAccessRouteHash ||
			old.RoutesAccessTunnelID != current.RoutesAccessTunnelID || old.RoutesAccessLeaseGeneration != current.RoutesAccessLeaseGeneration ||
			!equality.Semantic.DeepEqual(old.AccessApplications, current.AccessApplications)
	},
})

func (r *CloudflareTunnelReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// D19: MaxConcurrentReconciles=1 — Tunnel controller is the single writer of
	// the tunnel-config doc per D11. Combined with leader election (D12) this
	// guarantees one writer per tunnel-config doc per cluster.
	b := ctrl.NewControllerManagedBy(mgr).
		For(&cfztv1alpha1.CloudflareTunnel{}).
		Owns(&corev1.Secret{}).
		Owns(&corev1.ConfigMap{}).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.requestsForCAConfigMap)).
		Watches(&cfztv1alpha1.CloudflareExposureProfile{}, handler.EnqueueRequestsFromMapFunc(r.requestsForProfile), builder.WithPredicates(profileDependencyChanges)).
		Watches(&cfztv1alpha1.CloudflareAccessPolicy{}, handler.EnqueueRequestsFromMapFunc(r.requestsForProfilePolicy)).
		Owns(&appsv1.DaemonSet{}).
		Watches(&cfztv1alpha1.CloudflareExposure{}, handler.EnqueueRequestsFromMapFunc(enqueueNamed(func(exposure *cfztv1alpha1.CloudflareExposure) []types.NamespacedName {
			if exposure.Spec.TunnelRef.Name == "" {
				return nil
			}
			return []types.NamespacedName{{Name: exposure.Spec.TunnelRef.Name}}
		})), builder.WithPredicates(tunnelExposureChanges)).
		Watches(&cfztv1alpha1.CloudflareTunnelRoute{}, handler.EnqueueRequestsFromMapFunc(enqueueNamed(func(route *cfztv1alpha1.CloudflareTunnelRoute) []types.NamespacedName {
			if route.Spec.TunnelRef.Name == "" {
				return nil
			}
			return []types.NamespacedName{{Name: route.Spec.TunnelRef.Name}}
		}))).
		Named("cloudflaretunnel").
		WithOptions(controller.Options{MaxConcurrentReconciles: 1})
	return watchGatewayAPIDependencies(b, mgr.GetCache(), r.GatewayAPI, func(exposure *cfztv1alpha1.CloudflareExposure) types.NamespacedName {
		return types.NamespacedName{Name: exposure.Spec.TunnelRef.Name}
	}).Complete(r)
}

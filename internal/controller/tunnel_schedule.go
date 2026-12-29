package controller

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/naming"
	"github.com/andrewreid/cfzt-operator/internal/workload"
)

type tunnelRemoteSchedule struct {
	binding       coordinatorBinding
	tokenChecksum string
	refreshAt     time.Time
	identity      identityLookupResults
}

type tunnelRemoteScheduleKey struct{}

func (r *CloudflareTunnelReconciler) tunnelTime() time.Time {
	if r.tunnelClock != nil {
		return r.tunnelClock()
	}
	return time.Now()
}

func (r *CloudflareTunnelReconciler) tunnelRemoteSchedule(tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client) *tunnelRemoteSchedule {
	key := client.ObjectKeyFromObject(tunnel)
	binding := currentCoordinatorBinding(tunnel, cfClient)
	if r.remoteSchedules == nil {
		r.remoteSchedules = make(map[types.NamespacedName]*tunnelRemoteSchedule)
	}
	schedule := r.remoteSchedules[key]
	if schedule == nil || schedule.binding != binding {
		schedule = &tunnelRemoteSchedule{binding: binding}
		r.remoteSchedules[key] = schedule
	}
	return schedule
}

func (r *CloudflareTunnelReconciler) scheduledTunnelToken(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, schedule *tunnelRemoteSchedule) string {
	if tunnel.Status.PendingIngressDocHash != "" || tunnel.Status.TunnelId == "" ||
		schedule.tokenChecksum == "" || !r.tunnelTime().Before(schedule.refreshAt) {
		return ""
	}
	if meta.IsStatusConditionTrue(tunnel.Status.Conditions, ConditionReady) {
		if ready, err := r.daemonSetReady(ctx, tunnel); err != nil || !ready {
			return ""
		}
	}
	var secret corev1.Secret
	key := types.NamespacedName{Namespace: tunnel.Spec.Cloudflared.Namespace, Name: naming.TokenSecretName(tunnel.Name)}
	if err := r.tunnelReader().Get(ctx, key, &secret); err != nil || !ownedTokenSecret(&secret, tunnel) ||
		secret.Type != corev1.SecretTypeOpaque || !equality.Semantic.DeepEqual(secret.Labels, workload.Labels(tunnel.Name)) {
		return ""
	}
	token := string(secret.Data[naming.TokenSecretKey])
	if token == "" || workload.TokenChecksum(token) != schedule.tokenChecksum {
		return ""
	}
	return token
}

func ownedTokenSecret(secret *corev1.Secret, tunnel *cfztv1alpha1.CloudflareTunnel) bool {
	owner := metav1.GetControllerOfNoCopy(secret)
	return owner != nil && owner.UID == tunnel.UID && owner.Name == tunnel.Name &&
		owner.APIVersion == cfztv1alpha1.GroupVersion.String() && owner.Kind == "CloudflareTunnel"
}

func (r *CloudflareTunnelReconciler) reconcileTunnelOnSchedule(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, cfClient cloudflare.Client, schedule *tunnelRemoteSchedule, token string) (ctrl.Result, error) {
	ctx = context.WithValue(ctx, tunnelRemoteScheduleKey{}, schedule)
	// Provider reads in a tunnel reconcile use an Exposure scope.
	ctx = withIdentityLookups(ctx, &schedule.identity, r.tunnelTime, r.SiteID)
	result, err := r.reconcileTunnelConfig(ctx, tunnel, cfClient, token)
	if err == nil {
		now := r.tunnelTime()
		delay := publicationRefreshInterval
		if !schedule.refreshAt.IsZero() {
			delay = max(immediateRequeueDelay, schedule.refreshAt.Sub(now))
		}
		if condition := meta.FindStatusCondition(tunnel.Status.Conditions, ConditionReady); condition != nil &&
			condition.Reason == ReasonWorkloadNotReady && delay > 30*time.Second {
			delay = 30 * time.Second
			if !schedule.refreshAt.IsZero() {
				schedule.refreshAt = now.Add(delay)
			}
		}
		result = exposureRequeue(result, ctrl.Result{RequeueAfter: delay})
	}
	return result, err
}

func invalidateTunnelRemoteSchedule(ctx context.Context) {
	if schedule, _ := ctx.Value(tunnelRemoteScheduleKey{}).(*tunnelRemoteSchedule); schedule != nil {
		schedule.refreshAt = time.Time{}
		clear(schedule.identity)
	}
}

package controller

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/health"
	"github.com/andrewreid/cfzt-operator/internal/workload"
)

const (
	probeCredentialCheckInterval = 24 * time.Hour
	probeWorkloadRetryInterval   = 30 * time.Second
	reasonProbeImageMissing      = "ProbeImageMissing"
	reasonProbeSecretConflict    = "ProbeSecretConflict"
	reasonProbeSecretUnavailable = "ProbeSecretUnavailable"
	reasonProbeSecretCleanup     = "ProbeSecretCleanupPending"
)

var errForeignProbeSecret = errors.New("origin probe Secret is not owned by this tunnel")

func tunnelProbeEnabled(exposures []cfztv1alpha1.CloudflareExposure, withdrawn map[types.UID]bool) bool {
	return slices.ContainsFunc(exposures, func(exposure cfztv1alpha1.CloudflareExposure) bool {
		return exposure.DeletionTimestamp.IsZero() && !withdrawn[exposure.UID] &&
			(exposure.Spec.HealthCheck != nil || slices.ContainsFunc(exposure.Spec.Routes, func(route cfztv1alpha1.ExposureRoute) bool { return route.HealthCheck != nil }))
	})
}

func (r *CloudflareTunnelReconciler) tunnelProbeInstalled(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel) (bool, error) {
	ds, err := r.getTunnelDaemonSet(ctx, tunnel)
	if err != nil || ds == nil {
		return false, err
	}
	return slices.ContainsFunc(ds.Spec.Template.Spec.Containers, func(container corev1.Container) bool {
		return container.Name == workload.ProbeContainerName
	}), nil
}

func probeSecretName(tunnelName string) string {
	return tunnelName + "-origin-probe"
}

func probeSecretKey(tunnel *cfztv1alpha1.CloudflareTunnel) types.NamespacedName {
	return types.NamespacedName{Namespace: tunnel.Spec.Cloudflared.Namespace, Name: probeSecretName(tunnel.Name)}
}

func (r *CloudflareTunnelReconciler) reconcileTunnelProbe(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, enabled bool) (*workload.OriginProbe, time.Duration) {
	if !enabled {
		return nil, 0
	}
	if r.ProbeImage == "" {
		r.Recorder.Eventf(tunnel, corev1.EventTypeWarning, reasonProbeImageMissing, "Origin health checks require the operator's --probe-image setting")
		return nil, probeWorkloadRetryInterval
	}
	probe, err := r.ensureTunnelProbe(ctx, tunnel)
	if errors.Is(err, errForeignProbeSecret) {
		r.Recorder.Eventf(tunnel, corev1.EventTypeWarning, reasonProbeSecretConflict, "Origin probe Secret %s is not owned by this tunnel", probeSecretName(tunnel.Name))
		return nil, probeWorkloadRetryInterval
	}
	if err != nil {
		r.Recorder.Eventf(tunnel, corev1.EventTypeWarning, reasonProbeSecretUnavailable, "Could not reconcile origin probe credentials")
		return probe, probeWorkloadRetryInterval
	}
	return probe, probeCredentialCheckInterval
}

func (r *CloudflareTunnelReconciler) ensureTunnelProbe(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel) (*workload.OriginProbe, error) {
	key := probeSecretKey(tunnel)
	var secret corev1.Secret
	err := r.tunnelReader().Get(ctx, key, &secret)
	now := time.Now()
	switch {
	case apierrors.IsNotFound(err):
		secret = corev1.Secret{
			Name: key.Name, Namespace: key.Namespace, Type: corev1.SecretTypeOpaque,
			Labels: workload.Labels(tunnel.Name),
		}
		secret.Data, err = health.NewCredentials(now)
		if err != nil {
			return nil, err
		}
		if err := controllerutil.SetControllerReference(tunnel, &secret, r.Scheme); err != nil {
			return nil, err
		}
		if err := r.Create(ctx, &secret); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	case !isTunnelWorkloadOwned(&secret, tunnel):
		return nil, errForeignProbeSecret
	case !secret.DeletionTimestamp.IsZero():
		return nil, fmt.Errorf("origin probe Secret %s is being deleted", key)
	case !health.CredentialsValid(secret.Data, now):
		if err := r.renewTunnelProbeSecret(ctx, &secret, now); err != nil {
			// A failed write may have changed the object. Retain the sidecar
			// only after checking current ownership and certificate validity.
			var current corev1.Secret
			if r.tunnelReader().Get(ctx, key, &current) == nil && isTunnelWorkloadOwned(&current, tunnel) &&
				current.DeletionTimestamp.IsZero() && health.CredentialsUsable(current.Data, now) {
				return r.tunnelProbeSpec(&current), err
			}
			return nil, err
		}
	}
	return r.tunnelProbeSpec(&secret), nil
}

func (r *CloudflareTunnelReconciler) renewTunnelProbeSecret(ctx context.Context, secret *corev1.Secret, now time.Time) error {
	data, err := health.NewCredentials(now)
	if err != nil {
		return err
	}
	secret.Data = data
	return r.Update(ctx, secret)
}

func (r *CloudflareTunnelReconciler) tunnelProbeSpec(secret *corev1.Secret) *workload.OriginProbe {
	// Certificates are public. The pod template only needs a checksum of the
	// server certificate to roll when the bundled credentials are renewed.
	return &workload.OriginProbe{
		Image: r.ProbeImage, SecretName: secret.Name,
		Checksum: fmt.Sprintf("%x", sha256.Sum256(secret.Data["server.crt"])),
	}
}

func (r *CloudflareTunnelReconciler) deleteTunnelProbeSecret(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel) error {
	key := probeSecretKey(tunnel)
	var secret corev1.Secret
	if err := r.tunnelReader().Get(ctx, key, &secret); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !isTunnelWorkloadOwned(&secret, tunnel) || !secret.DeletionTimestamp.IsZero() {
		return nil
	}
	return client.IgnoreNotFound(r.Delete(ctx, &secret, client.Preconditions{UID: &secret.UID, ResourceVersion: &secret.ResourceVersion}))
}

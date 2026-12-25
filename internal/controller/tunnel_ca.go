package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/naming"
	"github.com/andrewreid/cfzt-operator/internal/origin"
	"github.com/andrewreid/cfzt-operator/internal/workload"
)

const (
	tunnelCALabel = "cfzt.reid.ee/origin-ca"
	tunnelCAValue = "true"
)

var errTunnelCAPruningPending = errors.New("waiting for cloudflared pods to release obsolete origin CA bundles")

// stageTunnelCAs keeps live projections until the new ingress document is
// accepted. An extra projection can belong to an ambiguously successful PUT.
func (r *CloudflareTunnelReconciler) stageTunnelCAs(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, token string, desired map[string][]byte, probe *workload.OriginProbe) (rotated, ready, hasExtraPaths bool, err error) {
	bundles := make(map[string][]byte, len(desired))
	for _, route := range tunnel.Status.Routes {
		if route.AccessBlocked {
			continue
		}
		if route.CAHash != "" {
			bundles[route.CAHash] = nil
		}
		for _, path := range route.PathOrigins {
			if path.CAHash != "" {
				bundles[path.CAHash] = nil
			}
		}
	}
	if len(desired) != 0 || len(bundles) != 0 {
		if err := r.checkTunnelCANamespace(ctx, tunnel); err != nil {
			return false, false, false, err
		}
	}
	ds, err := r.getTunnelDaemonSet(ctx, tunnel)
	if err != nil {
		return false, false, false, err
	}
	if ds != nil {
		for _, digest := range projectedTunnelCAs(ds, tunnel) {
			bundles[digest] = nil
		}
	}
	if (ds == nil && tunnel.Status.IngressDocHash != "") || tunnel.Status.PendingIngressDocHash != "" {
		// Repair missing projections after DaemonSet loss or drift when a previous
		// write might have made any staged path live.
		replicas, err := r.tunnelCAReplicas(ctx, tunnel)
		if err != nil {
			return false, false, false, err
		}
		for digest := range replicas {
			bundles[digest] = nil
		}
	}
	maps.Copy(bundles, desired)
	sources := make(map[string]string, len(bundles))
	for _, digest := range slices.Sorted(maps.Keys(bundles)) {
		if err := r.ensureTunnelCAReplica(ctx, tunnel, digest, bundles[digest]); err != nil {
			return false, false, false, err
		}
		sources[digest] = tunnelCAReplicaName(tunnel, digest)
	}
	ds, rotated, err = r.syncTunnelDaemonSet(ctx, tunnel, ds, token, sources, probe)
	if err != nil || len(desired) == 0 {
		return rotated, err == nil, len(bundles) > len(desired), err
	}
	ready, err = r.tunnelCARolloutComplete(ctx, ds, true)
	return rotated, ready, len(bundles) > len(desired), err
}

// pruneTunnelCAs removes projections after publication is confirmed and waits
// for the connector pods to release them before deleting their ConfigMaps.
func (r *CloudflareTunnelReconciler) pruneTunnelCAs(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, token string, desired map[string][]byte, probe *workload.OriginProbe) error {
	replicas, err := r.tunnelCAReplicas(ctx, tunnel)
	if err != nil {
		return err
	}
	obsolete := make([]metav1.PartialObjectMetadata, 0)
	for digest, replica := range replicas {
		if _, keep := desired[digest]; !keep {
			obsolete = append(obsolete, replica)
		}
	}
	if len(obsolete) == 0 {
		return nil
	}
	ds, err := r.getTunnelDaemonSet(ctx, tunnel)
	if err != nil {
		return err
	}
	if ds == nil {
		return errTunnelCAPruningPending
	}
	sources := make(map[string]string, len(desired))
	for digest := range desired {
		sources[digest] = tunnelCAReplicaName(tunnel, digest)
	}
	ds, _, err = r.syncTunnelDaemonSet(ctx, tunnel, ds, token, sources, probe)
	if err != nil {
		return err
	}
	complete, err := r.tunnelCARolloutComplete(ctx, ds, len(desired) != 0)
	if err != nil {
		return err
	}
	if !complete {
		return errTunnelCAPruningPending
	}
	for _, replica := range obsolete {
		cm := &corev1.ConfigMap{Name: replica.Name, Namespace: replica.Namespace}
		if err := r.Delete(ctx, cm, client.Preconditions{UID: &replica.UID, ResourceVersion: &replica.ResourceVersion}); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

func (r *CloudflareTunnelReconciler) checkTunnelCANamespace(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel) error {
	var daemonSets appsv1.DaemonSetList
	if err := r.tunnelReader().List(ctx, &daemonSets, client.MatchingLabels(workload.Labels(tunnel.Name))); err != nil {
		return err
	}
	for _, ds := range daemonSets.Items {
		if ds.Namespace != tunnel.Spec.Cloudflared.Namespace && isTunnelWorkloadOwned(&ds, tunnel) {
			return fmt.Errorf("cloudflared DaemonSet %s/%s still exists in the previous connector namespace and cannot mount origin CAs from %s", ds.Namespace, ds.Name, tunnel.Spec.Cloudflared.Namespace)
		}
	}
	return nil
}

func (r *CloudflareTunnelReconciler) getTunnelDaemonSet(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel) (*appsv1.DaemonSet, error) {
	key := types.NamespacedName{Namespace: tunnel.Spec.Cloudflared.Namespace, Name: naming.DaemonSetName(tunnel.Name)}
	var ds appsv1.DaemonSet
	if err := r.tunnelReader().Get(ctx, key, &ds); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if !isTunnelWorkloadOwned(&ds, tunnel) {
		return nil, fmt.Errorf("cloudflared DaemonSet %s is not owned by this tunnel", key)
	}
	return &ds, nil
}

func (r *CloudflareTunnelReconciler) syncTunnelDaemonSet(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, ds *appsv1.DaemonSet, token string, sources map[string]string, probe *workload.OriginProbe) (*appsv1.DaemonSet, bool, error) {
	if ds == nil {
		ds = workload.DaemonSet(tunnel, token)
		workload.ApplyOriginProbe(ds, probe)
		workload.ApplyCAProjections(ds, sources)
		if err := controllerutil.SetControllerReference(tunnel, ds, r.Scheme); err != nil {
			return nil, false, err
		}
		return ds, false, r.Create(ctx, ds)
	}
	before := ds.DeepCopy()
	workload.ApplyDaemonSet(ds, tunnel, token)
	workload.ApplyOriginProbe(ds, probe)
	workload.ApplyCAProjections(ds, sources)
	if equality.Semantic.DeepEqual(before.Labels, ds.Labels) && equality.Semantic.DeepEqual(before.Spec, ds.Spec) {
		return ds, false, nil
	}
	oldChecksum := before.Spec.Template.Annotations[workload.TokenChecksumAnnotation]
	rotated := oldChecksum != "" && oldChecksum != workload.TokenChecksum(token)
	return ds, rotated, r.Update(ctx, ds)
}

func (r *CloudflareTunnelReconciler) tunnelCARolloutComplete(ctx context.Context, ds *appsv1.DaemonSet, requirePods bool) (bool, error) {
	status := ds.Status
	desired := status.DesiredNumberScheduled
	if !ds.DeletionTimestamp.IsZero() || status.ObservedGeneration != ds.Generation || (requirePods && desired == 0) ||
		status.UpdatedNumberScheduled != desired || status.NumberReady != desired || status.NumberAvailable != desired {
		return false, nil
	}
	var pods corev1.PodList
	if err := r.tunnelReader().List(ctx, &pods, client.InNamespace(ds.Namespace), client.MatchingLabels(ds.Spec.Selector.MatchLabels)); err != nil {
		return false, err
	}
	template := &ds.Spec.Template.Spec
	volume, mount := podCAProjection(template)
	probeMount := podCAMount(template, workload.ProbeContainerName)
	ready := int32(0)
	for _, pod := range pods.Items {
		owner := metav1.GetControllerOfNoCopy(&pod)
		if owner == nil || owner.Kind != "DaemonSet" || owner.APIVersion != appsv1.SchemeGroupVersion.String() || owner.Name != ds.Name {
			continue
		}
		podVolume, podMount := podCAProjection(&pod.Spec)
		if owner.UID != ds.UID || !pod.DeletionTimestamp.IsZero() ||
			!equality.Semantic.DeepEqual(podVolume, volume) || !equality.Semantic.DeepEqual(podMount, mount) ||
			!equality.Semantic.DeepEqual(podCAMount(&pod.Spec, workload.ProbeContainerName), probeMount) || !isTunnelCAPodReady(&pod) {
			return false, nil
		}
		ready++
	}
	return ready == desired, nil
}

func podCAProjection(spec *corev1.PodSpec) (*corev1.Volume, *corev1.VolumeMount) {
	var volume *corev1.Volume
	for i := range spec.Volumes {
		if spec.Volumes[i].Name == workload.CAVolumeName {
			volume = &spec.Volumes[i]
			break
		}
	}
	return volume, podCAMount(spec, workload.CloudflaredContainerName)
}

func podCAMount(spec *corev1.PodSpec, containerName string) *corev1.VolumeMount {
	for i := range spec.Containers {
		container := &spec.Containers[i]
		if container.Name != containerName {
			continue
		}
		for j := range container.VolumeMounts {
			mount := &container.VolumeMounts[j]
			if mount.MountPath == workload.CAMountPath {
				return mount
			}
		}
	}
	return nil
}

func isTunnelCAPodReady(pod *corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

func projectedTunnelCAs(ds *appsv1.DaemonSet, tunnel *cfztv1alpha1.CloudflareTunnel) []string {
	volume, _ := podCAProjection(&ds.Spec.Template.Spec)
	if volume == nil || volume.Projected == nil {
		return nil
	}
	digests := make([]string, 0, len(volume.Projected.Sources))
	for _, projection := range volume.Projected.Sources {
		if projection.ConfigMap != nil {
			if digest, ok := tunnelCAReplicaDigest(tunnel, projection.ConfigMap.Name); ok {
				digests = append(digests, digest)
			}
		}
	}
	return digests
}

func tunnelCAReplicaName(tunnel *cfztv1alpha1.CloudflareTunnel, digest string) string {
	return tunnelCAReplicaPrefix(tunnel) + digest[:32] + "." + digest[32:]
}

func tunnelCAReplicaPrefix(tunnel *cfztv1alpha1.CloudflareTunnel) string {
	return "cfzt-ca-" + string(tunnel.UID) + "."
}

func tunnelCAReplicaDigest(tunnel *cfztv1alpha1.CloudflareTunnel, name string) (string, bool) {
	suffix, ok := strings.CutPrefix(name, tunnelCAReplicaPrefix(tunnel))
	if !ok || len(suffix) != sha256.Size*2+1 || suffix[32] != '.' {
		return "", false
	}
	digest := suffix[:32] + suffix[33:]
	return digest, validTunnelCADigest(digest)
}

func validTunnelCADigest(digest string) bool {
	return len(digest) == sha256.Size*2 && strings.IndexFunc(digest, func(r rune) bool {
		return !strings.ContainsRune("0123456789abcdef", r)
	}) == -1
}

func isTunnelWorkloadOwned(obj client.Object, tunnel *cfztv1alpha1.CloudflareTunnel) bool {
	ref := metav1.GetControllerOfNoCopy(obj)
	return ref != nil && ref.APIVersion == cfztv1alpha1.GroupVersion.String() && ref.Kind == "CloudflareTunnel" && ref.Name == tunnel.Name && ref.UID == tunnel.UID
}

func (r *CloudflareTunnelReconciler) ensureTunnelCAReplica(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, digest string, expected []byte) error {
	if !validTunnelCADigest(digest) {
		return errors.New("invalid origin CA bundle digest")
	}
	key := types.NamespacedName{Namespace: tunnel.Spec.Cloudflared.Namespace, Name: tunnelCAReplicaName(tunnel, digest)}
	var replica corev1.ConfigMap
	err := r.tunnelReader().Get(ctx, key, &replica)
	if err == nil {
		if !isTunnelWorkloadOwned(&replica, tunnel) {
			return fmt.Errorf("origin CA ConfigMap %s is not owned by this tunnel", key)
		}
		contents := []byte(replica.Data[workload.CABundleKey])
		if !replica.DeletionTimestamp.IsZero() || replica.Immutable == nil || !*replica.Immutable || len(replica.Data) != 1 || len(replica.BinaryData) != 0 ||
			(expected != nil && !bytes.Equal(contents, expected)) || !validTunnelCAContents(digest, contents) {
			return fmt.Errorf("origin CA ConfigMap %s does not contain the expected immutable CA bundle", key)
		}
		return nil
	}
	if !apierrors.IsNotFound(err) || expected == nil {
		return fmt.Errorf("read origin CA ConfigMap %s: %w", key, err)
	}
	if !validTunnelCAContents(digest, expected) {
		return fmt.Errorf("origin CA bundle %s failed validation", digest)
	}
	immutable := true
	labels := workload.Labels(tunnel.Name)
	labels[tunnelCALabel] = tunnelCAValue
	replica = corev1.ConfigMap{
		Name: key.Name, Namespace: key.Namespace, Labels: labels,
		Immutable: &immutable,
		Data:      map[string]string{workload.CABundleKey: string(expected)},
	}
	if err := controllerutil.SetControllerReference(tunnel, &replica, r.Scheme); err != nil {
		return err
	}
	return r.Create(ctx, &replica)
}

func validTunnelCAContents(digest string, contents []byte) bool {
	return fmt.Sprintf("%x", sha256.Sum256(contents)) == digest && origin.ValidateCA(contents) == nil
}

func (r *CloudflareTunnelReconciler) tunnelCAReplicas(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel) (map[string]metav1.PartialObjectMetadata, error) {
	var replicas metav1.PartialObjectMetadataList
	replicas.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("ConfigMapList"))
	if err := r.tunnelReader().List(ctx, &replicas, client.InNamespace(tunnel.Spec.Cloudflared.Namespace)); err != nil {
		return nil, err
	}
	owned := make(map[string]metav1.PartialObjectMetadata)
	for _, replica := range replicas.Items {
		if digest, ok := tunnelCAReplicaDigest(tunnel, replica.Name); ok && isTunnelWorkloadOwned(&replica, tunnel) {
			owned[digest] = replica
		}
	}
	return owned, nil
}

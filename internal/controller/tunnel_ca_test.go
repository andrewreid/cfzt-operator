package controller

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"math/big"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/workload"
)

var _ = Describe("Tunnel CA lifecycle", func() {
	const token = "ca-test-token"
	var (
		ctx        context.Context
		reconciler *CloudflareTunnelReconciler
	)
	BeforeEach(func() {
		ctx = context.Background()
		ensureNamespace(ctx, testCredsNamespace)
		reconciler = &CloudflareTunnelReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
	})

	It("stages, recovers, and retires CA files without pruning on an unconfirmed write", func() {
		tunnel := createTunnel(ctx, "ca-lifecycle", "ca-lifecycle")
		probe := &workload.OriginProbe{Image: "operator:test", SecretName: probeSecretName(tunnel.Name), Checksum: "test"}
		oldDigest, oldCA := testTunnelCABundle()
		newDigest, newCA := testTunnelCABundle()
		old := map[string][]byte{oldDigest: oldCA}
		rotated := map[string][]byte{newDigest: newCA}
		_, ready, extra, err := reconciler.stageTunnelCAs(ctx, tunnel, token, old, probe)
		Expect(err).NotTo(HaveOccurred())
		Expect(ready).To(BeFalse())
		Expect(extra).To(BeFalse())
		ds := fetchCATestDaemonSet(ctx, reconciler, tunnel)
		Expect(projectedTunnelCAs(ds, tunnel)).To(ConsistOf(oldDigest))
		oldReplica := checkTunnelCATestReplica(ctx, tunnel, oldDigest, oldCA)
		oldReplica.Labels = nil
		Expect(k8sClient.Update(ctx, oldReplica)).To(Succeed())
		volume, mount := podCAProjection(&ds.Spec.Template.Spec)
		Expect(mount).To(HaveValue(Equal(corev1.VolumeMount{Name: workload.CAVolumeName, MountPath: workload.CAMountPath, ReadOnly: true})))
		Expect(podCAMount(&ds.Spec.Template.Spec, workload.ProbeContainerName)).To(HaveValue(Equal(*mount)))
		Expect(volume.Projected.DefaultMode).To(HaveValue(Equal(int32(0o444))))
		Expect(volume.Projected.Sources[0].ConfigMap.Items).To(Equal([]corev1.KeyToPath{{Key: workload.CABundleKey, Path: oldDigest + ".pem"}}))
		setCATestDaemonSetReady(ctx, ds)
		_, ready, _, err = reconciler.stageTunnelCAs(ctx, tunnel, token, old, probe)
		Expect(err).NotTo(HaveOccurred())
		Expect(ready).To(BeFalse(), "status counters cannot replace a pod with the actual CA projection")
		withoutProbeCA := ds.DeepCopy()
		withoutProbeCA.Spec.Template.Spec.Containers[1].VolumeMounts = withoutProbeCA.Spec.Template.Spec.Containers[1].VolumeMounts[:1]
		driftedPod := createCATestPod(ctx, withoutProbeCA, "without-probe-ca")
		_, ready, _, err = reconciler.stageTunnelCAs(ctx, tunnel, token, old, probe)
		Expect(err).NotTo(HaveOccurred())
		Expect(ready).To(BeFalse(), "the probe must receive the same CA projection as the connector")
		Expect(k8sClient.Delete(ctx, driftedPod)).To(Succeed())
		oldPod := createCATestPod(ctx, ds, "old")
		_, ready, _, err = reconciler.stageTunnelCAs(ctx, tunnel, token, old, probe)
		Expect(err).NotTo(HaveOccurred())
		Expect(ready).To(BeTrue())

		ds = fetchCATestDaemonSet(ctx, reconciler, tunnel)
		generation, version := ds.Generation, ds.ResourceVersion
		_, ready, _, err = reconciler.stageTunnelCAs(ctx, tunnel, token, old, probe)
		Expect(err).NotTo(HaveOccurred())
		Expect(ready).To(BeTrue())
		ds = fetchCATestDaemonSet(ctx, reconciler, tunnel)
		Expect(ds.Generation).To(Equal(generation))
		Expect(ds.ResourceVersion).To(Equal(version))
		Expect(checkTunnelCATestReplica(ctx, tunnel, oldDigest, oldCA).ResourceVersion).To(Equal(oldReplica.ResourceVersion))

		tunnel.Status.Routes = []cfztv1alpha1.RouteStatus{{CAHash: oldDigest}}
		workload.ApplyDaemonSet(ds, tunnel, token)
		Expect(k8sClient.Update(ctx, ds)).To(Succeed())
		_, ready, extra, err = reconciler.stageTunnelCAs(ctx, tunnel, token, rotated, probe)
		Expect(err).NotTo(HaveOccurred())
		Expect(ready).To(BeFalse())
		Expect(extra).To(BeTrue())
		ds = fetchCATestDaemonSet(ctx, reconciler, tunnel)
		Expect(projectedTunnelCAs(ds, tunnel)).To(ConsistOf(oldDigest, newDigest))
		checkTunnelCATestReplica(ctx, tunnel, oldDigest, oldCA)
		newReplica := checkTunnelCATestReplica(ctx, tunnel, newDigest, newCA)
		newReplica.Labels = nil
		Expect(k8sClient.Update(ctx, newReplica)).To(Succeed())
		setCATestDaemonSetReady(ctx, ds)
		_, ready, _, err = reconciler.stageTunnelCAs(ctx, tunnel, token, rotated, probe)
		Expect(err).NotTo(HaveOccurred())
		Expect(ready).To(BeFalse(), "the old pod is still missing the new CA path")
		Expect(k8sClient.Delete(ctx, oldPod)).To(Succeed())
		stagedPod := createCATestPod(ctx, ds, "staged")

		tunnel.Status.PendingIngressDocHash = "sha256:unconfirmed"
		workload.ApplyDaemonSet(ds, tunnel, token)
		Expect(k8sClient.Update(ctx, ds)).To(Succeed())
		restarted := &CloudflareTunnelReconciler{Base: reconciler.Base}
		_, ready, extra, err = restarted.stageTunnelCAs(ctx, tunnel, token, map[string][]byte{oldDigest: nil}, probe)
		Expect(err).NotTo(HaveOccurred())
		Expect(ready).To(BeFalse(), "repairing lost projections requires observing the repaired generation")
		Expect(extra).To(BeTrue(), "the restart must recognize an extra possibly published path")
		ds = fetchCATestDaemonSet(ctx, restarted, tunnel)
		Expect(projectedTunnelCAs(ds, tunnel)).To(ConsistOf(oldDigest, newDigest))
		setCATestDaemonSetReady(ctx, ds)
		_, ready, extra, err = restarted.stageTunnelCAs(ctx, tunnel, token, map[string][]byte{oldDigest: nil}, probe)
		Expect(err).NotTo(HaveOccurred())
		Expect(ready).To(BeTrue())
		Expect(extra).To(BeTrue())

		tunnel.Status.PendingIngressDocHash = ""
		tunnel.Status.Routes = []cfztv1alpha1.RouteStatus{{CAHash: newDigest}}
		Expect(restarted.pruneTunnelCAs(ctx, tunnel, token, rotated, probe)).To(MatchError(errTunnelCAPruningPending))
		ds = fetchCATestDaemonSet(ctx, restarted, tunnel)
		Expect(projectedTunnelCAs(ds, tunnel)).To(ConsistOf(newDigest))
		checkTunnelCATestReplica(ctx, tunnel, oldDigest, oldCA)
		setCATestDaemonSetReady(ctx, ds)
		Expect(restarted.pruneTunnelCAs(ctx, tunnel, token, rotated, probe)).To(MatchError(errTunnelCAPruningPending))
		stagedPod.Finalizers = []string{"cfzt.reid.ee/test-retain"}
		Expect(k8sClient.Update(ctx, stagedPod)).To(Succeed())
		Expect(k8sClient.Delete(ctx, stagedPod)).To(Succeed())
		createCATestPod(ctx, ds, "current")
		Expect(restarted.pruneTunnelCAs(ctx, tunnel, token, rotated, probe)).To(MatchError(errTunnelCAPruningPending))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: stagedPod.Namespace, Name: stagedPod.Name}, stagedPod)).To(Succeed())
		Expect(stagedPod.DeletionTimestamp.IsZero()).To(BeFalse())
		stagedPod.Finalizers = nil
		Expect(k8sClient.Update(ctx, stagedPod)).To(Succeed())
		Expect(restarted.pruneTunnelCAs(ctx, tunnel, token, rotated, probe)).To(Succeed())
		key := types.NamespacedName{Namespace: ds.Namespace, Name: tunnelCAReplicaName(tunnel, oldDigest)}
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.ConfigMap{}))).To(BeTrue())
		checkTunnelCATestReplica(ctx, tunnel, newDigest, newCA)
	})

	It("refuses to mount a foreign or corrupt replacement CA replica", func() {
		tunnel := createTunnel(ctx, "ca-conflict", "ca-conflict")
		digest, ca := testTunnelCABundle()
		immutable := true
		labels := workload.Labels(tunnel.Name)
		labels[tunnelCALabel] = tunnelCAValue
		collision := &corev1.ConfigMap{
			Name:      tunnelCAReplicaName(tunnel, digest),
			Namespace: tunnel.Spec.Cloudflared.Namespace,
			Labels:    labels,
			Immutable: &immutable,
			Data:      map[string]string{workload.CABundleKey: string(ca)},
		}
		Expect(k8sClient.Create(ctx, collision)).To(Succeed())
		_, _, _, err := reconciler.stageTunnelCAs(ctx, tunnel, token, map[string][]byte{digest: ca}, nil)
		Expect(err).To(MatchError(ContainSubstring("is not owned by this tunnel")))
		Expect(reconciler.pruneTunnelCAs(ctx, tunnel, token, nil, nil)).To(Succeed())
		key := types.NamespacedName{Namespace: collision.Namespace, Name: collision.Name}
		foreign := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, key, foreign)).To(Succeed())
		Expect(foreign.UID).To(Equal(collision.UID))

		Expect(k8sClient.Delete(ctx, collision)).To(Succeed())
		corrupt := &corev1.ConfigMap{
			Name: collision.Name, Namespace: collision.Namespace, Labels: labels, Immutable: &immutable,
			Data: map[string]string{workload.CABundleKey: "corrupt"},
		}
		Expect(controllerutil.SetControllerReference(tunnel, corrupt, reconciler.Scheme)).To(Succeed())
		Expect(k8sClient.Create(ctx, corrupt)).To(Succeed())
		_, _, _, err = reconciler.stageTunnelCAs(ctx, tunnel, token, map[string][]byte{digest: nil}, nil)
		Expect(err).To(MatchError(ContainSubstring("does not contain the expected immutable CA bundle")))
	})
})

func fetchCATestDaemonSet(ctx context.Context, reconciler *CloudflareTunnelReconciler, tunnel *cfztv1alpha1.CloudflareTunnel) *appsv1.DaemonSet {
	ds, err := reconciler.getTunnelDaemonSet(ctx, tunnel)
	Expect(err).NotTo(HaveOccurred())
	Expect(ds).NotTo(BeNil())
	return ds
}

func checkTunnelCATestReplica(ctx context.Context, tunnel *cfztv1alpha1.CloudflareTunnel, digest string, ca []byte) *corev1.ConfigMap {
	key := types.NamespacedName{Namespace: tunnel.Spec.Cloudflared.Namespace, Name: tunnelCAReplicaName(tunnel, digest)}
	var replica corev1.ConfigMap
	Expect(k8sClient.Get(ctx, key, &replica)).To(Succeed())
	Expect(isTunnelWorkloadOwned(&replica, tunnel)).To(BeTrue())
	Expect(replica.Immutable).To(HaveValue(BeTrue()))
	Expect(replica.Data).To(Equal(map[string]string{workload.CABundleKey: string(ca)}))
	return &replica
}

func setCATestDaemonSetReady(ctx context.Context, ds *appsv1.DaemonSet) {
	ds.Status = appsv1.DaemonSetStatus{
		ObservedGeneration:     ds.Generation,
		DesiredNumberScheduled: 1,
		CurrentNumberScheduled: 1,
		UpdatedNumberScheduled: 1,
		NumberReady:            1,
		NumberAvailable:        1,
	}
	Expect(k8sClient.Status().Update(ctx, ds)).To(Succeed())
}

func createCATestPod(ctx context.Context, ds *appsv1.DaemonSet, suffix string) *corev1.Pod {
	pod := &corev1.Pod{
		Name: ds.Name + "-" + suffix, Namespace: ds.Namespace,
		Labels:          ds.Spec.Template.Labels,
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(ds, appsv1.SchemeGroupVersion.WithKind("DaemonSet"))},
		Spec:            *ds.Spec.Template.Spec.DeepCopy(),
	}
	Expect(k8sClient.Create(ctx, pod)).To(Succeed())
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	return pod
}

func testTunnelCABundle() (string, []byte) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
	Expect(err).NotTo(HaveOccurred())
	bundle := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return fmt.Sprintf("%x", sha256.Sum256(bundle)), bundle
}

package workload

import (
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/andrewreid/cfzt-operator/internal/health"
)

const (
	ProbeContainerName      = "origin-probe"
	ProbeMountPath          = "/etc/cfzt/probe"
	ProbeChecksumAnnotation = "cfzt.reid.ee/probe-checksum"
)

// OriginProbe configures the probe server on a tunnel's connector pods.
type OriginProbe struct {
	Image      string
	SecretName string
	Checksum   string
}

// ApplyOriginProbe adds the server sidecar to the desired DaemonSet. Apply CA
// projections afterward so both the connector and the probe can read them.
func ApplyOriginProbe(ds *appsv1.DaemonSet, probe *OriginProbe) {
	if probe == nil {
		return
	}
	ds.Spec.Template.Annotations[ProbeChecksumAnnotation] = probe.Checksum
	mode := int32(0o444)
	spec := &ds.Spec.Template.Spec
	spec.Volumes = append(spec.Volumes, corev1.Volume{
		Name: ProbeContainerName,
		Secret: &corev1.SecretVolumeSource{
			SecretName:  probe.SecretName,
			DefaultMode: &mode,
			Items: []corev1.KeyToPath{
				{Key: "ca.crt", Path: "ca.crt"},
				{Key: "server.crt", Path: "server.crt"},
				{Key: "server.key", Path: "server.key"},
			},
		},
	})
	spec.Containers = append(spec.Containers, corev1.Container{
		Name:            ProbeContainerName,
		Image:           probe.Image,
		Args:            []string{"--origin-probe"},
		Ports:           []corev1.ContainerPort{{Name: ProbeContainerName, ContainerPort: health.Port}},
		SecurityContext: hardenedSecurityContext(),
		VolumeMounts:    []corev1.VolumeMount{{Name: ProbeContainerName, MountPath: ProbeMountPath, ReadOnly: true}},
	})
}

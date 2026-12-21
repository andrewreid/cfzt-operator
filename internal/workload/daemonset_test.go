package workload

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/health"
	"github.com/andrewreid/cfzt-operator/internal/naming"
)

func TestConnectorAdvisoryUsesDefaultImage(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("Bash is required for the connector advisory script")
	}
	dir := t.TempDir()
	trivy := filepath.Join(dir, "trivy")
	const stub = `#!/usr/bin/env bash
case "$1" in
  --version) printf 'Version: %s\n' "$TRIVY_VERSION" ;;
  image) printf '%s\n' "${@: -1}" ;;
  convert) [[ " $* " == *' --exit-code 0 '* ]] ;;
  *) exit 2 ;;
esac
`
	if err := os.WriteFile(trivy, []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), bash, "hack/security.sh", "connector")
	cmd.Dir = filepath.Join("..", "..")
	cmd.Env = append(cmd.Environ(), "TRIVY="+trivy, "TRIVY_VERSION=0.75.0",
		"SECURITY_REPORT_DIR="+dir, "GITHUB_STEP_SUMMARY=")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("connector advisory script: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != DefaultCloudflaredImage {
		t.Fatalf("scanned image = %q, want %q", got, DefaultCloudflaredImage)
	}
}

func TestDaemonSetSpecMatchesSpec(t *testing.T) {
	tunnel := testTunnel()
	tunnel.Spec.Cloudflared.Image = "cloudflare/cloudflared:2025.2.0"
	tunnel.Spec.Cloudflared.Resources = corev1.ResourceRequirements{
		Requests: corev1.ResourceList{"cpu": resource.MustParse("10m")},
	}

	ds := DaemonSet(tunnel, "token-1")

	if ds.Name != naming.DaemonSetName(tunnel.Name) {
		t.Fatalf("DaemonSet name = %q", ds.Name)
	}
	if ds.Spec.UpdateStrategy.Type != appsv1.RollingUpdateDaemonSetStrategyType {
		t.Fatalf("update strategy = %q", ds.Spec.UpdateStrategy.Type)
	}
	if got := ds.Spec.UpdateStrategy.RollingUpdate.MaxUnavailable.IntVal; got != 1 {
		t.Fatalf("maxUnavailable = %d", got)
	}
	container := ds.Spec.Template.Spec.Containers[0]
	if container.Name != "cloudflared" || container.Image != tunnel.Spec.Cloudflared.Image {
		t.Fatalf("container = %#v", container)
	}
	if got := container.Env[0].ValueFrom.SecretKeyRef.Name; got != naming.TokenSecretName(tunnel.Name) {
		t.Fatalf("token secret ref = %q", got)
	}
	if got := container.Env[0].ValueFrom.SecretKeyRef.Key; got != naming.TokenSecretKey {
		t.Fatalf("token secret key = %q", got)
	}
	if container.SecurityContext == nil || len(container.SecurityContext.Capabilities.Drop) != 1 || container.SecurityContext.Capabilities.Drop[0] != "ALL" {
		t.Fatalf("missing hardened security context")
	}
	if ds.Spec.Template.Spec.AutomountServiceAccountToken == nil || *ds.Spec.Template.Spec.AutomountServiceAccountToken {
		t.Fatalf("automountServiceAccountToken = %#v, want false", ds.Spec.Template.Spec.AutomountServiceAccountToken)
	}
	if ds.Spec.Template.Spec.SecurityContext == nil || ds.Spec.Template.Spec.SecurityContext.SeccompProfile == nil || ds.Spec.Template.Spec.SecurityContext.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Fatalf("missing RuntimeDefault seccomp profile")
	}
	if container.ReadinessProbe.PeriodSeconds != 5 {
		t.Fatalf("readiness period = %d, want 5", container.ReadinessProbe.PeriodSeconds)
	}
	if container.ReadinessProbe.InitialDelaySeconds != 0 {
		t.Fatalf("readiness initial delay = %d, want 0", container.ReadinessProbe.InitialDelaySeconds)
	}
	if container.LivenessProbe.PeriodSeconds != 10 {
		t.Fatalf("liveness period = %d, want 10", container.LivenessProbe.PeriodSeconds)
	}
}

func TestTokenChecksumAnnotation(t *testing.T) {
	tunnel := testTunnel()

	ds := DaemonSet(tunnel, "token-1")
	got := ds.Spec.Template.Annotations[TokenChecksumAnnotation]
	if got != TokenChecksum("token-1") {
		t.Fatalf("checksum = %q, want %q", got, TokenChecksum("token-1"))
	}

	ApplyDaemonSet(ds, tunnel, "token-2")
	got = ds.Spec.Template.Annotations[TokenChecksumAnnotation]
	if got != TokenChecksum("token-2") {
		t.Fatalf("rotated checksum = %q, want %q", got, TokenChecksum("token-2"))
	}
}

func TestHostNetworkPropagates(t *testing.T) {
	tunnel := testTunnel()
	tunnel.Spec.Cloudflared.HostNetwork = true

	ds := DaemonSet(tunnel, "token")

	if !ds.Spec.Template.Spec.HostNetwork {
		t.Fatalf("hostNetwork not propagated")
	}
	if ds.Spec.Template.Spec.DNSPolicy != corev1.DNSClusterFirstWithHostNet {
		t.Fatalf("dnsPolicy = %q, want %q", ds.Spec.Template.Spec.DNSPolicy, corev1.DNSClusterFirstWithHostNet)
	}
}

func TestOriginProbeSpec(t *testing.T) {
	tunnel := testTunnel()
	tunnel.Spec.Cloudflared.HostNetwork = true
	ds := DaemonSet(tunnel, "token")
	probe := &OriginProbe{Image: "operator:test", SecretName: "probe-secret", Checksum: "probe-checksum"}
	ApplyOriginProbe(ds, probe)
	ApplyCAProjections(ds, map[string]string{"ca-digest": "ca-configmap"})

	template := ds.Spec.Template
	spec := template.Spec
	if !spec.HostNetwork || spec.DNSPolicy != corev1.DNSClusterFirstWithHostNet {
		t.Fatal("probe must share the connector pod network and DNS policy")
	}
	if spec.AutomountServiceAccountToken == nil || *spec.AutomountServiceAccountToken || spec.ShareProcessNamespace != nil {
		t.Fatal("probe pod must disable service account token automount and leave the process namespaces isolated")
	}
	if template.Annotations[ProbeChecksumAnnotation] != probe.Checksum || template.Annotations[TokenChecksumAnnotation] != TokenChecksum("token") {
		t.Fatal("both the probe credentials and tunnel token must trigger restarts")
	}
	if len(spec.Containers) != 2 {
		t.Fatalf("got %d containers, want connector and probe", len(spec.Containers))
	}
	connector, sidecar := spec.Containers[0], spec.Containers[1]
	if sidecar.Name != ProbeContainerName || sidecar.Image != probe.Image || !reflect.DeepEqual(sidecar.Args, []string{"--origin-probe"}) {
		t.Fatal("probe container has unexpected name, image or arguments")
	}
	if len(sidecar.Env) != 0 || len(sidecar.EnvFrom) != 0 || sidecar.ReadinessProbe != nil || sidecar.LivenessProbe != nil || sidecar.StartupProbe != nil {
		t.Fatal("probe container must have no credential environment variables or Kubernetes health probes")
	}
	if len(sidecar.Ports) != 1 || sidecar.Ports[0].ContainerPort != health.Port {
		t.Fatal("probe container port must match the probe server")
	}
	if !reflect.DeepEqual(sidecar.SecurityContext, hardenedSecurityContext()) {
		t.Fatal("probe container must use the hardened security context")
	}
	caMount := corev1.VolumeMount{Name: CAVolumeName, MountPath: CAMountPath, ReadOnly: true}
	probeMount := corev1.VolumeMount{Name: ProbeContainerName, MountPath: ProbeMountPath, ReadOnly: true}
	if !reflect.DeepEqual(connector.VolumeMounts, []corev1.VolumeMount{caMount}) ||
		!reflect.DeepEqual(sidecar.VolumeMounts, []corev1.VolumeMount{probeMount, caMount}) {
		t.Fatal("containers must share the CA projection and only the probe may mount server credentials")
	}
	if len(spec.Volumes) != 2 || spec.Volumes[0].Secret == nil || spec.Volumes[0].Secret.SecretName != probe.SecretName {
		t.Fatal("expected a probe Secret and CA projection")
	}
	wanted := []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}, {Key: "server.crt", Path: "server.crt"}, {Key: "server.key", Path: "server.key"}}
	if !reflect.DeepEqual(spec.Volumes[0].Secret.Items, wanted) {
		t.Fatal("only the CA and server keys may be projected from the probe Secret")
	}
	if connector.ReadinessProbe == nil || connector.LivenessProbe == nil || len(connector.Env) != 1 || connector.Env[0].Name != "TUNNEL_TOKEN" {
		t.Fatal("connector must retain its readiness, liveness and tunnel token configuration")
	}
}

func testTunnel() *cfztv1alpha1.CloudflareTunnel {
	return &cfztv1alpha1.CloudflareTunnel{
		Name: "homelab",
		Spec: cfztv1alpha1.CloudflareTunnelSpec{
			TunnelName: "homelab-rke2",
			Cloudflared: cfztv1alpha1.CloudflaredSpec{
				Namespace: "cfzt-system",
			},
		},
	}
}

//go:build live

package live

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/health"
	"github.com/andrewreid/cfzt-operator/internal/origin"
	"github.com/cloudflare/cloudflare-go/v4/option"
	"github.com/cloudflare/cloudflare-go/v4/zero_trust"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	envLifecycleFeatures     = "CF_SMOKE_FEATURES"
	featureGatewayConditions = "conditions"
	featureGatewayFieldName  = "name"
	featureListener          = "https"
	featureOriginPort        = 8443
	featureStatusPath        = "/smoke-ready"
	featureCAKey             = "ca.crt"
	featurePublicationReady  = "PublicationReady"
	featureProbeInterval     = 5 * time.Second
	featureProbeTimeout      = 3 * time.Second
)

func requireFeatureGatewayAPI(h *smokeHarness) {
	h.t.Helper()
	for _, kind := range []string{origin.GatewayClassKind, origin.GatewayKind} {
		_, err := h.k8s.RESTMapper().RESTMapping(schema.GroupKind{Group: origin.GatewayAPIGroup, Kind: kind}, "v1")
		must(h.t, err, envLifecycleFeatures+" requires the official Gateway API v1 "+kind+" CRD")
	}
}

func runFeatureLifecycle(h *smokeHarness, tunnelID string) {
	name := "features-" + h.cfg.runSuffix
	hostname := name + "." + strings.ToLower(strings.TrimSuffix(h.cfg.testZone, "."))
	if records := mustListDNS(h.t, h.ctx, h.cf, h.cfg.zoneID, hostname); len(records) != 0 {
		h.t.Fatalf("expected unused feature smoke hostname %s", hostname)
	}
	h.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), cleanupWaitTimeout)
		defer cancel()
		h.waitDNSAbsent(ctx, "feature smoke CNAME", hostname, cleanupWaitTimeout)
	})

	h.t.Log("creating a Gateway fixture and private-CA HTTPS backend in kind")
	originCA, expiry := deployFeatureOrigin(h, name, hostname)
	gateway := createFeatureGateway(h, name, hostname)
	bundle := &corev1.ConfigMap{
		Name:      name,
		Namespace: h.cfg.smokeNamespace,
		Data:      map[string]string{featureCAKey: originCA},
	}
	createFeatureObject(h, bundle)
	profile := createFeatureProfile(h, name)
	declaredOrigin := cfztv1alpha1.OriginSpec{RoutingMode: cfztv1alpha1.RoutingModeGateway, Protocol: featureListener}
	exposure := &cfztv1alpha1.CloudflareExposure{
		Name:      name,
		Namespace: h.cfg.smokeNamespace,
		Spec: cfztv1alpha1.CloudflareExposureSpec{
			TunnelRef: cfztv1alpha1.TunnelRef{Name: h.cfg.tunnelName},
			SourceRef: &cfztv1alpha1.SourceRef{
				ApiVersion: gateway.GetAPIVersion(), Kind: gateway.GetKind(), Name: name, SectionName: featureListener,
			},
			ProfileRef: &cfztv1alpha1.ExposureProfileRef{Name: name},
			Origin:     &declaredOrigin,
		},
	}
	createFeatureObject(h, exposure)

	reader := zero_trust.NewTunnelCloudflaredConfigurationService(
		option.WithEnvironmentProduction(), option.WithAPIToken(h.cfg.apiToken),
	)
	want := &cloudflare.IngressRule{
		Hostname: hostname,
		Service:  fmt.Sprintf("https://%s.%s.svc.cluster.local:%d", name, h.cfg.smokeNamespace, featureOriginPort),
		OriginRequest: &cloudflare.OriginRequest{
			OriginServerName: hostname, HTTPHostHeader: hostname, CAPool: featureCAPath(originCA),
			ConnectTimeout: 7, TLSTimeout: 3,
		},
	}
	version := waitFeatureIngress(h, reader, tunnelID, hostname, 0, want)
	healthy := waitFeatureProbe(h, exposure, "", expiry)
	assertEqual(h.t, "derived Gateway hostname", hostname, healthy.Spec.Hostname)
	waitFeatureEdgeResponse(h, hostname, name)

	h.t.Log("rotating the trusted ConfigMap to an unrelated CA")
	_, _, unrelatedCA := newFeatureCA(h.t)
	updateFeatureObject(h, bundle, func() { bundle.Data[featureCAKey] = unrelatedCA })
	want.OriginRequest.CAPool = featureCAPath(unrelatedCA)
	version = waitFeatureIngress(h, reader, tunnelID, hostname, version, want)
	rejected := waitFeatureProbe(h, exposure, healthy.Status.HealthCheck.RouteHash, time.Time{})

	h.t.Log("restoring trust and updating the referenced profile's connect timeout")
	updateFeatureObject(h, bundle, func() { bundle.Data[featureCAKey] = originCA })
	updateFeatureObject(h, profile, func() { profile.Spec.Origin.Timeouts.Connect.Duration = 11 * time.Second })
	want.OriginRequest.CAPool = featureCAPath(originCA)
	want.OriginRequest.ConnectTimeout = 11
	version = waitFeatureIngress(h, reader, tunnelID, hostname, version, want)
	recovered := waitFeatureProbe(h, exposure, rejected.Status.HealthCheck.RouteHash, expiry)
	assertFeatureProfileIsRuntimeOnly(h.t, healthy, recovered, name, declaredOrigin)

	h.t.Log("revoking the Gateway's Programmed condition")
	setFeatureGatewayStatus(h, gateway, metav1.ConditionFalse)
	version = waitFeatureIngress(h, reader, tunnelID, hostname, version, nil)
	waitFeatureWithdrawal(h, exposure, "OriginInvalid")

	h.t.Log("restoring Gateway programming and checking withdrawal when the profile is deleted")
	setFeatureGatewayStatus(h, gateway, metav1.ConditionTrue)
	version = waitFeatureIngress(h, reader, tunnelID, hostname, version, want)
	err := h.k8s.Delete(h.ctx, profile, client.Preconditions{UID: &profile.UID})
	must(h.t, err, "delete referenced CloudflareExposureProfile")
	waitFeatureIngress(h, reader, tunnelID, hostname, version, nil)
	waitFeatureWithdrawal(h, exposure, "ProfileInvalid")
}

func createFeatureObject(h *smokeHarness, obj client.Object) {
	h.t.Helper()
	key := client.ObjectKeyFromObject(obj)
	must(h.t, h.fixtureError(h.k8s.Create(h.ctx, obj)), fmt.Sprintf("create %T %s", obj, key))
	created := obj.DeepCopyObject().(client.Object)
	uid := created.GetUID()
	h.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), cleanupWaitTimeout)
		defer cancel()
		if err := client.IgnoreNotFound(h.k8s.Delete(ctx, created, client.Preconditions{UID: &uid})); err != nil {
			h.t.Errorf("delete feature fixture %T %s: %v", created, key, h.fixtureError(err))
			return
		}
		err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
			err := h.k8s.Get(ctx, key, created)
			return apierrors.IsNotFound(err) || (err == nil && created.GetUID() != uid), client.IgnoreNotFound(err)
		})
		if err != nil {
			h.t.Errorf("waiting for feature fixture %T %s deletion: %v", created, key, h.fixtureError(err))
		}
	})
}

func updateFeatureObject(h *smokeHarness, obj client.Object, change func()) {
	h.t.Helper()
	key := client.ObjectKeyFromObject(obj)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := h.k8s.Get(h.ctx, key, obj); err != nil {
			return err
		}
		change()
		return h.k8s.Update(h.ctx, obj)
	})
	must(h.t, h.fixtureError(err), fmt.Sprintf("update %T %s", obj, key))
}

func createFeatureGateway(h *smokeHarness, name, hostname string) *unstructured.Unstructured {
	h.t.Helper()
	version := schema.GroupVersion{Group: origin.GatewayAPIGroup, Version: "v1"}
	class := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{"controllerName": "gateway.example.com/smoke"},
	}}
	class.SetGroupVersionKind(version.WithKind(origin.GatewayClassKind))
	class.SetName(name)
	createFeatureObject(h, class)
	class.Object["status"] = map[string]any{
		featureGatewayConditions: []any{featureGatewayCondition(class, "Accepted", metav1.ConditionTrue)},
	}
	must(h.t, h.k8s.Status().Update(h.ctx, class), "write simulated GatewayClass acceptance")

	gateway := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"gatewayClassName": name,
			"listeners": []any{map[string]any{
				featureGatewayFieldName: featureListener,
				"hostname":              hostname,
				"port":                  int64(featureOriginPort),
				"protocol":              "HTTPS",
				"tls": map[string]any{
					"mode": "Terminate", "certificateRefs": []any{map[string]any{featureGatewayFieldName: name}},
				},
			}},
		},
	}}
	gateway.SetGroupVersionKind(version.WithKind(origin.GatewayKind))
	gateway.SetName(name)
	gateway.SetNamespace(h.cfg.smokeNamespace)
	createFeatureObject(h, gateway)
	setFeatureGatewayStatus(h, gateway, metav1.ConditionTrue)
	return gateway
}

// The test supplies Gateway controller status. The Service, endpoints, TLS and
// Cloudflare connector data path are live.
func setFeatureGatewayStatus(h *smokeHarness, gateway *unstructured.Unstructured, status metav1.ConditionStatus) {
	h.t.Helper()
	key := client.ObjectKeyFromObject(gateway)
	must(h.t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := h.k8s.Get(h.ctx, key, gateway); err != nil {
			return err
		}
		accepted := featureGatewayCondition(gateway, "Accepted", metav1.ConditionTrue)
		programmed := featureGatewayCondition(gateway, "Programmed", status)
		resolved := featureGatewayCondition(gateway, "ResolvedRefs", metav1.ConditionTrue)
		gateway.Object["status"] = map[string]any{
			featureGatewayConditions: []any{accepted, programmed},
			"listeners": []any{map[string]any{
				featureGatewayFieldName: featureListener, "attachedRoutes": int64(0),
				"supportedKinds":         []any{map[string]any{"group": origin.GatewayAPIGroup, "kind": origin.HTTPRouteKind}},
				featureGatewayConditions: []any{accepted, programmed, resolved},
			}},
		}
		return h.k8s.Status().Update(h.ctx, gateway)
	}), "update simulated Gateway and listener programming")
}

func featureGatewayCondition(obj *unstructured.Unstructured, kind string,
	status metav1.ConditionStatus,
) map[string]any {
	return map[string]any{
		"type": kind, "status": string(status), "observedGeneration": obj.GetGeneration(),
		"reason": "SmokeTest", "message": "Gateway status supplied by the live smoke test",
		"lastTransitionTime": time.Now().UTC().Format(time.RFC3339),
	}
}

func deployFeatureOrigin(h *smokeHarness, name, hostname string) (string, time.Time) {
	h.t.Helper()
	root, rootKey, caPEM := newFeatureCA(h.t)
	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(h.t, err, "generate disposable test server key")
	certificate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		DNSNames:     []string{hostname},
		NotBefore:    root.NotBefore,
		NotAfter:     root.NotAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, certificate, root, &serverKey.PublicKey, rootKey)
	must(h.t, err, "sign disposable test server certificate")
	keyDER, err := x509.MarshalPKCS8PrivateKey(serverKey)
	must(h.t, err, "encode disposable test server key")
	const certVolume = "origin-tls"
	const certDirectory = "/etc/smoke-tls"
	createFeatureObject(h, &corev1.Secret{
		Name:      name,
		Namespace: h.cfg.smokeNamespace,
		Type:      corev1.SecretTypeTLS,
		Data: map[string][]byte{
			corev1.TLSCertKey:       pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			corev1.TLSPrivateKeyKey: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
		},
	})
	labels := map[string]string{"app": name}
	createFeatureObject(h, &appsv1.Deployment{
		Name:      name,
		Namespace: h.cfg.smokeNamespace,
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				Labels: labels,
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: new(false),
					Volumes: []corev1.Volume{{
						Name: certVolume, Secret: &corev1.SecretVolumeSource{SecretName: name},
					}},
					Containers: []corev1.Container{{
						Name: "agnhost", Image: "registry.k8s.io/e2e-test-images/agnhost:2.53", Args: []string{"porter"},
						Env: []corev1.EnvVar{
							{Name: "SERVE_TLS_PORT_" + strconv.Itoa(featureOriginPort), Value: name},
							{Name: "CERT_FILE", Value: certDirectory + "/" + corev1.TLSCertKey},
							{Name: "KEY_FILE", Value: certDirectory + "/" + corev1.TLSPrivateKeyKey},
						},
						VolumeMounts: []corev1.VolumeMount{{Name: certVolume, MountPath: certDirectory, ReadOnly: true}},
					}},
				},
			},
		},
	})
	createFeatureObject(h, &corev1.Service{
		Name:      name,
		Namespace: h.cfg.smokeNamespace,
		Labels:    map[string]string{origin.GatewayAPIGroup + "/gateway-name": name},
		Spec: corev1.ServiceSpec{
			Selector: labels,
			Ports:    []corev1.ServicePort{{Name: featureListener, Port: featureOriginPort, Protocol: corev1.ProtocolTCP}},
		},
	})
	h.waitDeploymentAvailable(h.cfg.smokeNamespace, name, echoReadyTimeout)
	return caPEM, certificate.NotAfter
}

func newFeatureCA(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err, "generate disposable origin CA key")
	now := time.Now().UTC().Truncate(time.Second)
	root := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "cfzt live origin smoke CA"},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour),
		BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, root, root, &key.PublicKey, key)
	must(t, err, "self-sign disposable origin CA")
	parsed, err := x509.ParseCertificate(der)
	must(t, err, "parse disposable origin CA")
	return parsed, key, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func createFeatureProfile(h *smokeHarness, name string) *cfztv1alpha1.CloudflareExposureProfile {
	h.t.Helper()
	profile := &cfztv1alpha1.CloudflareExposureProfile{
		Name:      name,
		Namespace: h.cfg.smokeNamespace,
		Spec: cfztv1alpha1.CloudflareExposureProfileSpec{
			Origin: &cfztv1alpha1.ExposureProfileOrigin{
				TLS: &cfztv1alpha1.ExposureProfileTLS{CABundleRef: &cfztv1alpha1.CABundleRef{Name: name}},
				Timeouts: &cfztv1alpha1.OriginTimeouts{
					Connect:      &metav1.Duration{Duration: 7 * time.Second},
					TLSHandshake: &metav1.Duration{Duration: 3 * time.Second},
				},
			},
			HealthCheck: &cfztv1alpha1.ExposureProfileHealthCheck{
				HTTPGet:  cfztv1alpha1.HTTPGetHealthCheck{Path: featureStatusPath, ExpectedStatusCodes: []int32{200}},
				Interval: metav1.Duration{Duration: featureProbeInterval}, Timeout: metav1.Duration{Duration: featureProbeTimeout},
				SuccessThreshold: 2, FailureThreshold: 2,
			},
		},
	}
	createFeatureObject(h, profile)
	h.waitFor("current CloudflareExposureProfile readiness", resourceReadyTimeout, func() (bool, error) {
		err := h.k8s.Get(h.ctx, client.ObjectKeyFromObject(profile), profile)
		ready := meta.FindStatusCondition(profile.Status.Conditions, conditionReady)
		return ready != nil && ready.ObservedGeneration == profile.Generation && ready.Status == metav1.ConditionTrue, err
	})
	return profile
}

func featureCAPath(ca string) string {
	return fmt.Sprintf("/etc/cfzt/ca/%x.pem", sha256.Sum256([]byte(ca)))
}

// Compare the scenario's rule without depending on the order of sibling routes
// in the shared tunnel. Its existing public route must survive every change.
func waitFeatureIngress(h *smokeHarness, reader *zero_trust.TunnelCloudflaredConfigurationService,
	tunnelID, hostname string, previousVersion int64, want *cloudflare.IngressRule,
) int64 {
	h.t.Helper()
	var version int64
	var found *cloudflare.IngressRule
	check := func(ctx context.Context) (bool, error) {
		config, observedVersion, err := readRemoteTunnelConfiguration(ctx, reader, h.cfg.accountID, tunnelID)
		version = observedVersion
		found = nil
		siblingPresent := false
		for i := range config.Ingress {
			rule := &config.Ingress[i]
			if rule.Hostname == hostname {
				found = rule
			}
			if rule.Hostname == h.cfg.publicHostname && strings.HasPrefix(rule.Service, "http://"+echoName+".") {
				siblingPresent = true
			}
		}
		return version > previousVersion && siblingPresent && reflect.DeepEqual(found, want), err
	}
	err := wait.PollUntilContextTimeout(h.ctx, 3*time.Second, resourceReadyTimeout, true, check)
	if err != nil {
		h.dumpDiagnostics("Cloudflare feature ingress for " + hostname)
		gotJSON, _ := json.Marshal(found)
		wantJSON, _ := json.Marshal(want)
		h.t.Fatalf("wait for Cloudflare feature ingress at version %d newer than %d: %v\ngot  %s\nwant %s",
			version, previousVersion, err, gotJSON, wantJSON)
	}
	h.t.Logf("verified Cloudflare feature ingress at version %d", version)
	return version
}

func waitFeatureProbe(h *smokeHarness, exposure *cfztv1alpha1.CloudflareExposure,
	previousHash string, expiry time.Time,
) *cfztv1alpha1.CloudflareExposure {
	h.t.Helper()
	evidenceStatus, reason := metav1.ConditionTrue, health.ReasonExpectedStatusCode
	description := "verified HTTPS origin health"
	if expiry.IsZero() {
		evidenceStatus, reason = metav1.ConditionFalse, health.ReasonOriginTLSFailed
		description = "origin certificate rejection"
	}
	current := &cfztv1alpha1.CloudflareExposure{}
	h.waitFor("fresh connector evidence for "+description, resourceReadyTimeout, func() (bool, error) {
		if err := h.k8s.Get(h.ctx, client.ObjectKeyFromObject(exposure), current); err != nil {
			return false, err
		}
		check := current.Status.HealthCheck
		if check == nil || check.ObservedGeneration != current.Generation || check.RouteHash == "" ||
			check.RouteHash == previousHash || check.RouteHash != current.Status.Cloudflare.PublicHostnameRouteHash ||
			check.LastProbeTime == nil || time.Since(check.LastProbeTime.Time) > 2*featureProbeInterval+featureProbeTimeout ||
			check.ReadyConnectors == 0 || check.RespondingConnectors != check.ReadyConnectors {
			return false, nil
		}
		passed := check.ConsecutiveSuccesses >= 2 && check.HealthyConnectors == check.ReadyConnectors &&
			check.TLSExpiryTime != nil && check.TLSExpiryTime.Time.Equal(expiry)
		rejected := check.ConsecutiveFailures >= 2 && check.HealthyConnectors == 0 && check.TLSExpiryTime == nil
		return (passed || (expiry.IsZero() && rejected)) &&
			featureCondition(current, featurePublicationReady, metav1.ConditionTrue, "") &&
			featureCondition(current, "TunnelReady", metav1.ConditionTrue, "") &&
			featureCondition(current, "OriginResolved", metav1.ConditionTrue, "") &&
			featureCondition(current, "OriginReachable", metav1.ConditionTrue, "") &&
			featureCondition(current, "OriginTLSValid", evidenceStatus, "") &&
			featureCondition(current, "OriginHealthy", evidenceStatus, reason) &&
			featureCondition(current, conditionReady, evidenceStatus, ""), nil
	})
	h.t.Logf("verified %s from %d connector(s)", description, current.Status.HealthCheck.RespondingConnectors)
	return current
}

func featureCondition(exposure *cfztv1alpha1.CloudflareExposure, name string,
	status metav1.ConditionStatus, reason string,
) bool {
	condition := meta.FindStatusCondition(exposure.Status.Conditions, name)
	return condition != nil && condition.ObservedGeneration == exposure.Generation &&
		condition.Status == status && (reason == "" || condition.Reason == reason)
}

func assertFeatureProfileIsRuntimeOnly(t *testing.T, initial, current *cfztv1alpha1.CloudflareExposure,
	profileName string, declaredOrigin cfztv1alpha1.OriginSpec,
) {
	t.Helper()
	assertEqual(t, "Exposure generation after profile and CA changes", initial.Generation, current.Generation)
	if !reflect.DeepEqual(current.Spec.Origin, &declaredOrigin) || current.Spec.HealthCheck != nil ||
		current.Spec.ProfileRef == nil || current.Spec.ProfileRef.Name != profileName {
		t.Fatalf("persisted Exposure differs from declared Gateway origin, health check or profile reference")
	}
}

func waitFeatureWithdrawal(h *smokeHarness, exposure *cfztv1alpha1.CloudflareExposure, reason string) {
	h.t.Helper()
	h.waitFor("Exposure withdrawal with "+reason, resourceReadyTimeout, func() (bool, error) {
		current := &cfztv1alpha1.CloudflareExposure{}
		err := h.k8s.Get(h.ctx, client.ObjectKeyFromObject(exposure), current)
		return featureCondition(current, conditionReady, metav1.ConditionFalse, reason) &&
			current.Status.Cloudflare.PublicHostnameRouteHash == "" && current.Status.HealthCheck == nil, err
	})
}

func waitFeatureEdgeResponse(h *smokeHarness, hostname, expectedBody string) {
	h.t.Helper()
	httpClient := smokeHTTPClient(true)
	defer httpClient.CloseIdleConnections()
	h.waitFor("HTTPS response from the feature origin through Cloudflare", hostnameHTTPTimeout, func() (bool, error) {
		req, err := http.NewRequestWithContext(h.ctx, http.MethodGet, "https://"+hostname+featureStatusPath, nil)
		if err != nil {
			return false, err
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			return false, nil
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
		_ = resp.Body.Close()
		return err == nil && resp.StatusCode == http.StatusOK && string(body) == expectedBody, nil
	})
}

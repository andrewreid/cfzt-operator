//go:build live

package live

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	cf "github.com/cloudflare/cloudflare-go/v4"
	"github.com/cloudflare/cloudflare-go/v4/option"
	"github.com/cloudflare/cloudflare-go/v4/zero_trust"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/health"
)

const (
	testPrefix       = "/test"
	poopPrefix       = "/poop"
	pathLookalike    = "/testing"
	testRoute        = "test"
	poopRoute        = "poop"
	pathFallback     = "http_status:404"
	pathHTTPPort     = 8080
	pathHTTPResponse = "plain path origin"
)

type pathIngressRule struct {
	Path, Service, CAPool, OriginServerName string
	NoTLSVerify, AccessRequired             bool
	AccessTeam                              string
	AccessAUDs                              []string
}

func runPathLifecycle(h *smokeHarness, tunnelID, defaultPolicyID string) {
	publicName := "path-public-" + h.cfg.runSuffix
	protectedName := "path-access-" + h.cfg.runSuffix
	zone := strings.ToLower(strings.TrimSuffix(h.cfg.testZone, "."))
	publicHost, protectedHost := publicName+"."+zone, protectedName+"."+zone
	checkUnusedPathHost(h, publicHost)
	checkUnusedPathHost(h, protectedHost)

	h.t.Log("creating HTTP and private-CA HTTPS path origins")
	deployPathHTTPOrigin(h, publicName)
	tlsName := publicName + "-tls"
	ca, expiry := deployFeatureOrigin(h, tlsName, publicHost)
	createFeatureObject(h, &corev1.ConfigMap{
		Name: tlsName, Namespace: h.cfg.smokeNamespace,
		Data: map[string]string{featureCAKey: ca},
	})
	httpOrigin := cfztv1alpha1.OriginSpec{Protocol: "http", Host: pathServiceHost(h, publicName), Port: pathHTTPPort}
	tlsOrigin := cfztv1alpha1.OriginSpec{
		Protocol: "https", Host: pathServiceHost(h, tlsName), Port: featureOriginPort,
		TLS: &cfztv1alpha1.OriginTLS{ServerName: publicHost, CABundleRef: &cfztv1alpha1.CABundleRef{Name: tlsName}},
	}
	plainIngress := pathIngressRule{Service: fmt.Sprintf("http://%s:%d", httpOrigin.Host, httpOrigin.Port)}
	tlsIngress := pathIngressRule{
		Service: fmt.Sprintf("https://%s:%d", tlsOrigin.Host, tlsOrigin.Port),
		CAPool:  featureCAPath(ca), OriginServerName: publicHost,
	}
	reader := zero_trust.NewTunnelCloudflaredConfigurationService(
		option.WithEnvironmentProduction(), option.WithAPIToken(h.cfg.apiToken),
	)
	plainRoute := cfztv1alpha1.ExposureRoute{
		Name: testRoute, Match: cfztv1alpha1.RouteMatch{PathPrefix: testPrefix}, Origin: httpOrigin,
	}
	tlsRoute := cfztv1alpha1.ExposureRoute{
		Name: poopRoute, Match: cfztv1alpha1.RouteMatch{PathPrefix: poopPrefix}, Origin: tlsOrigin,
	}
	public := &cfztv1alpha1.CloudflareExposure{
		Name: publicName, Namespace: h.cfg.smokeNamespace,
		Spec: cfztv1alpha1.CloudflareExposureSpec{
			Hostname: publicHost, TunnelRef: cfztv1alpha1.TunnelRef{Name: h.cfg.tunnelName},
			Routes: []cfztv1alpha1.ExposureRoute{plainRoute, tlsRoute},
		},
	}
	for i := range public.Spec.Routes {
		public.Spec.Routes[i].HealthCheck = &cfztv1alpha1.HealthCheckSpec{
			HTTPGet:  cfztv1alpha1.HTTPGetHealthCheck{Path: featureStatusPath, ExpectedStatusCodes: []int32{http.StatusOK}},
			Interval: metav1.Duration{Duration: featureProbeInterval}, Timeout: metav1.Duration{Duration: featureProbeTimeout},
			SuccessThreshold: 2, FailureThreshold: 2,
		}
	}

	h.t.Log("verifying public path routing and health from the live connectors")
	createFeatureObject(h, public)
	ready := waitHealthyPaths(h, public, expiry)
	record := h.waitDNSCNAME(h.ctx, "public path CNAME", publicHost, tunnelID+".cfargotunnel.com", resourceReadyTimeout)
	assertEqual(h.t, "public path CNAME status ID", record.ID, ready.Status.Cloudflare.DnsRecordId)
	assertEqual(h.t, "public path CNAME proxied", true, record.Proxied)
	wantIngress := map[string][]pathIngressRule{
		publicHost: {
			tlsIngress.withPath(poopPrefix, false), plainIngress.withPath(testPrefix, false), {Service: pathFallback},
		},
	}
	version := waitPathIngress(h, reader, tunnelID, 0, wantIngress)
	waitPublicPathResponses(h, publicHost, tlsName)

	version = verifyProtectedPaths(h, reader, tunnelID, version, protectedName, protectedHost, defaultPolicyID,
		plainRoute, tlsRoute, plainIngress, tlsIngress, wantIngress)
	verifyConditionalBypassPaths(h, reader, tunnelID, version, publicHost, tlsName, defaultPolicyID,
		plainRoute, tlsRoute, plainIngress, tlsIngress, wantIngress)
	waitPublicPathResponses(h, publicHost, tlsName)
}

func checkUnusedPathHost(h *smokeHarness, hostname string) {
	h.t.Helper()
	if records := mustListDNS(h.t, h.ctx, h.cf, h.cfg.zoneID, hostname); len(records) != 0 {
		h.t.Fatalf("expected unused path smoke hostname %s", hostname)
	}
	apps, err := h.cf.AccessApplications().List(h.ctx, hostname)
	must(h.t, err, "check unused Access hostname")
	if len(apps) != 0 {
		h.t.Fatalf("expected no Access applications for path smoke hostname %s", hostname)
	}
	h.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), cleanupWaitTimeout)
		defer cancel()
		h.waitDNSAbsent(ctx, "path smoke CNAME", hostname, cleanupWaitTimeout)
		h.waitAccessApplicationsAbsentFor(ctx, hostname, cleanupWaitTimeout)
	})
}

func pathServiceHost(h *smokeHarness, name string) string {
	return name + "." + h.cfg.smokeNamespace + ".svc.cluster.local"
}

func deployPathHTTPOrigin(h *smokeHarness, name string) {
	h.t.Helper()
	labels := map[string]string{"app": name}
	createFeatureObject(h, &appsv1.Deployment{
		Name: name, Namespace: h.cfg.smokeNamespace,
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				Labels: labels,
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: new(false),
					Containers: []corev1.Container{{
						Name: "agnhost", Image: "registry.k8s.io/e2e-test-images/agnhost:2.53", Args: []string{"porter"},
						Env: []corev1.EnvVar{{Name: "SERVE_PORT_" + strconv.Itoa(pathHTTPPort), Value: pathHTTPResponse}},
					}},
				},
			},
		},
	})
	createFeatureObject(h, &corev1.Service{
		Name: name, Namespace: h.cfg.smokeNamespace,
		Spec: corev1.ServiceSpec{
			Selector: labels,
			Ports:    []corev1.ServicePort{{Name: "http", Port: pathHTTPPort}},
		},
	})
	h.waitDeploymentAvailable(h.cfg.smokeNamespace, name, echoReadyTimeout)
}

func waitHealthyPaths(h *smokeHarness, exposure *cfztv1alpha1.CloudflareExposure,
	tlsExpiry time.Time,
) *cfztv1alpha1.CloudflareExposure {
	h.t.Helper()
	var current cfztv1alpha1.CloudflareExposure
	h.waitFor("fresh healthy connector evidence for both native paths", resourceReadyTimeout, func() (bool, error) {
		if err := h.k8s.Get(h.ctx, client.ObjectKeyFromObject(exposure), &current); err != nil {
			return false, err
		}
		if !featureCondition(&current, conditionReady, metav1.ConditionTrue, "") || len(current.Status.RouteHealth) != 2 {
			return false, nil
		}
		for _, evidence := range current.Status.RouteHealth {
			if !healthyPathEvidence(&current, evidence) {
				return false, nil
			}
			expiry := evidence.HealthCheck.TLSExpiryTime
			switch evidence.Name {
			case testRoute:
				if expiry != nil {
					return false, nil
				}
			case poopRoute:
				if expiry == nil || !expiry.Time.Equal(tlsExpiry) {
					return false, nil
				}
			default:
				return false, nil
			}
		}
		return true, nil
	})
	return &current
}

func healthyPathEvidence(exposure *cfztv1alpha1.CloudflareExposure, evidence cfztv1alpha1.RouteHealthStatus) bool {
	check := evidence.HealthCheck
	return evidence.Status == metav1.ConditionTrue && evidence.Reason == health.ReasonExpectedStatusCode &&
		check.ObservedGeneration == exposure.Generation && check.RouteHash != "" &&
		check.RouteHash == exposure.Status.Cloudflare.PublicHostnameRouteHash && evidence.ExpiresAt != nil &&
		evidence.ExpiresAt.After(time.Now()) && check.LastProbeTime != nil && check.ReadyConnectors > 0 &&
		check.RespondingConnectors == check.ReadyConnectors && check.HealthyConnectors == check.ReadyConnectors &&
		check.ConsecutiveSuccesses >= 2
}

func (r pathIngressRule) withPath(path string, exact bool) pathIngressRule {
	r.Path = cloudflare.IngressPath(path, exact)
	return r
}

func waitPathIngress(h *smokeHarness, reader *zero_trust.TunnelCloudflaredConfigurationService,
	tunnelID string, previousVersion int64, want map[string][]pathIngressRule,
) int64 {
	h.t.Helper()
	var version int64
	var found map[string][]pathIngressRule
	params := zero_trust.TunnelCloudflaredConfigurationGetParams{AccountID: cf.F(h.cfg.accountID)}
	check := func(ctx context.Context) (bool, error) {
		config, err := reader.Get(ctx, tunnelID, params)
		if err != nil {
			return false, errors.New("independent Cloudflare path ingress read failed")
		}
		version = config.Version
		found = make(map[string][]pathIngressRule, len(want))
		for _, rule := range config.Config.Ingress {
			if _, watched := want[rule.Hostname]; !watched {
				continue
			}
			origin := rule.OriginRequest
			found[rule.Hostname] = append(found[rule.Hostname], pathIngressRule{
				Path: rule.Path, Service: rule.Service, CAPool: origin.CAPool, OriginServerName: origin.OriginServerName,
				NoTLSVerify: origin.NoTLSVerify, AccessRequired: origin.Access.Required,
				AccessTeam: origin.Access.TeamName, AccessAUDs: append([]string(nil), origin.Access.AUDTag...),
			})
		}
		remote := config.Source == zero_trust.TunnelCloudflaredConfigurationGetResponseSourceCloudflare
		return remote && config.TunnelID == tunnelID && version > previousVersion && reflect.DeepEqual(found, want), nil
	}
	err := wait.PollUntilContextTimeout(h.ctx, 3*time.Second, resourceReadyTimeout, true, check)
	if err != nil {
		h.dumpDiagnostics("Cloudflare path ingress")
		h.t.Fatalf("verify Cloudflare path ingress at version %d newer than %d: %v\ngot  %+v\nwant %+v",
			version, previousVersion, err, found, want)
	}
	h.t.Logf("verified Cloudflare path ingress at version %d", version)
	return version
}

func waitPublicPathResponses(h *smokeHarness, hostname, tlsBody string) {
	h.t.Helper()
	targets := []struct {
		path, body string
		status     int
	}{
		{testPrefix, pathHTTPResponse, http.StatusOK},
		{testPrefix + "/", pathHTTPResponse, http.StatusOK},
		{testPrefix + "/child", pathHTTPResponse, http.StatusOK},
		{poopPrefix, tlsBody, http.StatusOK},
		{poopPrefix + "/child", tlsBody, http.StatusOK},
		{pathLookalike, "", http.StatusNotFound},
		{"/", "", http.StatusNotFound},
		{"/unmatched", "", http.StatusNotFound},
	}
	httpClient := smokeHTTPClient(false)
	httpClient.Timeout = 5 * time.Second
	defer httpClient.CloseIdleConnections()
	var last string
	check := func(ctx context.Context) (bool, error) {
		for _, target := range targets {
			resp, err := requestPath(ctx, httpClient, hostname, target.path)
			if err != nil {
				last = fmt.Sprintf("%s request failed", target.path)
				return false, nil
			}
			body, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
			_ = resp.Body.Close()
			if err != nil || resp.StatusCode != target.status || target.body != "" && string(body) != target.body {
				last = fmt.Sprintf("%s returned HTTP %d (wanted HTTP %d and body %q)",
					target.path, resp.StatusCode, target.status, target.body)
				return false, nil
			}
		}
		return true, nil
	}
	err := wait.PollUntilContextTimeout(h.ctx, 3*time.Second, hostnameHTTPTimeout, true, check)
	if err != nil {
		h.dumpDiagnostics("public path responses for " + hostname)
		h.t.Fatalf("verify public path responses for %s: %v (%s)", hostname, err, last)
	}
}

func requestPath(ctx context.Context, httpClient *http.Client, hostname, path string) (*http.Response, error) {
	uri := "https://" + hostname + path + "?cfzt-live-path=" + strconv.FormatInt(time.Now().UnixNano(), 10)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, uri, nil)
	if err != nil {
		return nil, err
	}
	return httpClient.Do(req)
}

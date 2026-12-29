package controller

import (
	"errors"
	"regexp"
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

const (
	testReplicaAPIVersion = "replica.example.com/v1"
	testReplicaName       = "replica-local"
)

func TestConfigurationFingerprintEquivalence(t *testing.T) {
	r := &CloudflareExposureReconciler{}
	first := fingerprintExposure()
	second := first.DeepCopy()
	second.Name, second.Namespace, second.UID = "peer", "standby", "peer-uid"
	second.Annotations = map[string]string{annotationForcePromote: "site-token"}
	second.Spec.TunnelRef.Name = "standby-tunnel"
	second.Spec.DisplayName = "Standby display"
	second.Spec.Origin.Host, second.Spec.Origin.Port = "origin.standby.test", 9443
	second.Spec.Origin.TLS = &cfztv1alpha1.OriginTLS{ServerName: "standby.test", Verify: new(true)}
	second.Spec.HealthCheck = &cfztv1alpha1.HealthCheckSpec{}
	second.Spec.Access.Applications[0].Name = "different-name"
	rootDomains := second.Spec.Access.Applications[0].Domains
	rootDomains[1], rootDomains[2] = rootDomains[2], rootDomains[1]
	slices.Reverse(second.Spec.Access.Applications)
	second.Spec.Failover.LeaseSeconds = 60
	second.Spec.Failover.PromotionPolicy = cfztv1alpha1.PromotionAutomatic
	second.Spec.Failover.ConfigurationPolicy = cfztv1alpha1.ConfigurationObserve
	second.Spec.Failover.ReadinessGates[0].Name = "replica-peer"
	second.Spec.Failover.ReadinessGates[0].Status = string(metav1.ConditionTrue)
	second.Spec.Failover.ReadinessGates[0].MaxAge.Duration = 5 * time.Minute
	slices.Reverse(second.Spec.Failover.ReadinessGates)

	want := mustConfigurationFingerprint(t, r, first)
	if !regexp.MustCompile(`^v1:[0-9a-f]{64}$`).MatchString(want) {
		t.Fatalf("malformed fingerprint %q", want)
	}
	if got := mustConfigurationFingerprint(t, r, second); got != want {
		t.Fatalf("different site-specific settings produced %q, want %q", got, want)
	}

	first.Spec.Origin.TLS = &cfztv1alpha1.OriginTLS{CABundleRef: &cfztv1alpha1.CABundleRef{Name: "local-ca"}}
	second.Spec.Origin.TLS.CABundleRef = &cfztv1alpha1.CABundleRef{Name: "peer-ca", Key: "bundle.pem"}
	if got := mustConfigurationFingerprint(t, r, second); got != mustConfigurationFingerprint(t, r, first) {
		t.Fatal("local CA bundle name or key changed the fingerprint")
	}

	first.Spec.Access.Enabled = false
	second.Spec.Access.Enabled = false
	second.Spec.Hostname = "FOO.EXAMPLE.COM."
	second.Spec.Access.Applications = nil
	if got := mustConfigurationFingerprint(t, r, second); got != mustConfigurationFingerprint(t, r, first) {
		t.Fatal("equivalent DNS host and disabled Access settings changed the fingerprint")
	}
	second.Spec.Hostname = testChangedHostname
	if got := mustConfigurationFingerprint(t, r, second); got == mustConfigurationFingerprint(t, r, first) {
		t.Fatal("a different DNS hostname left the fingerprint unchanged")
	}
}

func TestConfigurationFingerprintLegacyHealthObservation(t *testing.T) {
	r := &CloudflareExposureReconciler{}
	for policy, want := range map[cfztv1alpha1.PromotionPolicy]string{
		cfztv1alpha1.PromotionAutomatic: "v1:f6dac487eb82276c7606197796ba6698b3f084f90b542c0a916e8e77f607370e",
		cfztv1alpha1.PromotionManual:    "v1:e2d0c8d4024219e46b4f9648b8de58fdbbe0dab49c350123d94f5e39a743d3ed",
	} {
		t.Run(string(policy), func(t *testing.T) {
			exposure := fingerprintExposure()
			exposure.Spec.Failover.PromotionPolicy = policy
			exposure.Spec.Failover.Health = &cfztv1alpha1.FailoverHealthSpec{}
			exposure.Spec.HealthCheck = &cfztv1alpha1.HealthCheckSpec{}
			if got := mustConfigurationFingerprint(t, r, exposure); got != want {
				t.Fatalf("legacy fingerprint = %q, want %q", got, want)
			}
		})
	}
}

func TestConfigurationFingerprintHealthAwareEquivalence(t *testing.T) {
	r := &CloudflareExposureReconciler{}
	exposure := fingerprintExposure()
	exposure.Spec.Failover.PromotionPolicy = cfztv1alpha1.PromotionHealthAware
	exposure.Spec.HealthCheck = &cfztv1alpha1.HealthCheckSpec{}

	peer := exposure.DeepCopy()
	peer.Spec.Failover.ConfigurationPolicy = cfztv1alpha1.ConfigurationRequireMatch
	peer.Spec.Failover.Priority = 1000
	peer.Spec.Failover.Maintenance = true
	peer.Spec.Failover.Health = &cfztv1alpha1.FailoverHealthSpec{
		HealthyFor:   metav1.Duration{Duration: 30 * time.Second},
		UnhealthyFor: metav1.Duration{Duration: time.Minute},
	}
	peer.Spec.Failover.Failback = &cfztv1alpha1.FailbackSpec{
		Policy: cfztv1alpha1.FailbackManual,
	}
	peer.Spec.Failover.Cooldown.Duration = 10 * time.Minute
	*peer.Spec.HealthCheck = peer.Spec.HealthCheck.Effective()
	if want, got := mustConfigurationFingerprint(t, r, exposure), mustConfigurationFingerprint(t, r, peer); got != want {
		t.Fatalf("explicit defaults or local HealthAware settings changed the fingerprint from %q to %q", want, got)
	}

	exposure.Spec.HealthCheck.HTTPGet.ExpectedStatusCodes = []int32{204, 200}
	peer.Spec.HealthCheck.HTTPGet.ExpectedStatusCodes = []int32{200, 204}
	if want, got := mustConfigurationFingerprint(t, r, exposure), mustConfigurationFingerprint(t, r, peer); got != want {
		t.Fatalf("reordered HealthAware probe status codes changed the fingerprint from %q to %q", want, got)
	}
	if got := exposure.Spec.HealthCheck.HTTPGet.ExpectedStatusCodes[0]; got != 204 {
		t.Fatalf("fingerprinting reordered the configured status codes: first = %d, want 204", got)
	}
}

func TestConfigurationFingerprintHealthAwareChanges(t *testing.T) {
	r := &CloudflareExposureReconciler{}
	exposure := fingerprintExposure()
	exposure.Spec.Failover.PromotionPolicy = cfztv1alpha1.PromotionHealthAware
	exposure.Spec.Failover.Health = &cfztv1alpha1.FailoverHealthSpec{}
	exposure.Spec.Failover.Failback = &cfztv1alpha1.FailbackSpec{}
	exposure.Spec.HealthCheck = &cfztv1alpha1.HealthCheckSpec{}
	want := mustConfigurationFingerprint(t, r, exposure)

	for _, tc := range []struct {
		name   string
		change func(*cfztv1alpha1.CloudflareExposureSpec)
	}{
		{"healthy hold", func(s *cfztv1alpha1.CloudflareExposureSpec) {
			s.Failover.Health.HealthyFor.Duration = time.Minute
		}},
		{"unhealthy hold", func(s *cfztv1alpha1.CloudflareExposureSpec) {
			s.Failover.Health.UnhealthyFor.Duration = 2 * time.Minute
		}},
		{"cooldown", func(s *cfztv1alpha1.CloudflareExposureSpec) {
			s.Failover.Cooldown.Duration = time.Minute
		}},
		{"failback policy", func(s *cfztv1alpha1.CloudflareExposureSpec) {
			s.Failover.Failback.Policy = "FuturePolicy"
		}},
		{"probe path", func(s *cfztv1alpha1.CloudflareExposureSpec) {
			s.HealthCheck.HTTPGet.Path = "/ready-health"
		}},
		{"probe status codes", func(s *cfztv1alpha1.CloudflareExposureSpec) {
			s.HealthCheck.HTTPGet.ExpectedStatusCodes = []int32{204}
		}},
		{"probe interval", func(s *cfztv1alpha1.CloudflareExposureSpec) {
			s.HealthCheck.Interval.Duration = time.Minute
		}},
		{"probe timeout", func(s *cfztv1alpha1.CloudflareExposureSpec) {
			s.HealthCheck.Timeout.Duration = time.Second
		}},
		{"failure threshold", func(s *cfztv1alpha1.CloudflareExposureSpec) {
			s.HealthCheck.FailureThreshold = 1
		}},
		{"success threshold", func(s *cfztv1alpha1.CloudflareExposureSpec) {
			s.HealthCheck.SuccessThreshold = 1
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := exposure.DeepCopy()
			tc.change(&changed.Spec)
			if got := mustConfigurationFingerprint(t, r, changed); got == want {
				t.Fatalf("changed %s left the HealthAware fingerprint unchanged at %q", tc.name, got)
			}
		})
	}

	exposure.Spec.HealthCheck = nil
	if got, err := r.configurationFingerprint(t.Context(), nil, exposure); got != "" || err == nil {
		t.Fatalf("HealthAware fingerprint without a probe = %q, %v", got, err)
	}
}

func TestConfigurationFingerprintSecurityChanges(t *testing.T) {
	r := &CloudflareExposureReconciler{}
	exposure := fingerprintExposure()
	want := mustConfigurationFingerprint(t, r, exposure)
	for _, tc := range []struct {
		name   string
		change func(*cfztv1alpha1.CloudflareExposureSpec)
	}{
		{"public access", func(s *cfztv1alpha1.CloudflareExposureSpec) { s.Access.Enabled = false }},
		{"primary domain", func(s *cfztv1alpha1.CloudflareExposureSpec) { slices.Reverse(s.Access.Applications[0].Domains) }},
		{"path coverage", func(s *cfztv1alpha1.CloudflareExposureSpec) {
			s.Access.Applications[0].Domains[1] = testFooHostname + "/Images"
		}},
		{"app grouping", func(s *cfztv1alpha1.CloudflareExposureSpec) {
			root, admin := &s.Access.Applications[0], &s.Access.Applications[1]
			admin.Domains = append(admin.Domains, root.Domains[2])
			root.Domains = root.Domains[:2]
		}},
		{"policy order", func(s *cfztv1alpha1.CloudflareExposureSpec) { slices.Reverse(s.Access.Applications[0].Policies) }},
		{"policy multiplicity", func(s *cfztv1alpha1.CloudflareExposureSpec) {
			app := &s.Access.Applications[0]
			app.Policies = append(app.Policies, app.Policies[0])
		}},
		{"TLS verification", func(s *cfztv1alpha1.CloudflareExposureSpec) {
			s.Origin.TLS = &cfztv1alpha1.OriginTLS{Verify: new(false)}
		}},
		{"TLS CA reference", func(s *cfztv1alpha1.CloudflareExposureSpec) {
			s.Origin.TLS = &cfztv1alpha1.OriginTLS{CABundleRef: &cfztv1alpha1.CABundleRef{Name: "ca"}}
		}},
		{"origin protocol", func(s *cfztv1alpha1.CloudflareExposureSpec) { s.Origin.Protocol = testProtocolHTTP }},
		{"failover group", func(s *cfztv1alpha1.CloudflareExposureSpec) { s.Failover.Group = "other-group" }},
		{"lease duration", func(s *cfztv1alpha1.CloudflareExposureSpec) { s.Failover.LeaseSeconds = 90 }},
		{"promotion policy", func(s *cfztv1alpha1.CloudflareExposureSpec) {
			s.Failover.PromotionPolicy = cfztv1alpha1.PromotionManual
		}},
		{"configuration policy", func(s *cfztv1alpha1.CloudflareExposureSpec) {
			s.Failover.ConfigurationPolicy = cfztv1alpha1.ConfigurationRequireMatch
		}},
		{"gate version", func(s *cfztv1alpha1.CloudflareExposureSpec) {
			s.Failover.ReadinessGates[0].APIVersion = "replica.example.com/v2"
		}},
		{"gate kind", func(s *cfztv1alpha1.CloudflareExposureSpec) { s.Failover.ReadinessGates[0].Kind = "OtherReplica" }},
		{"gate condition", func(s *cfztv1alpha1.CloudflareExposureSpec) { s.Failover.ReadinessGates[0].Condition = "Healthy" }},
		{"gate status", func(s *cfztv1alpha1.CloudflareExposureSpec) {
			s.Failover.ReadinessGates[0].Status = string(metav1.ConditionFalse)
		}},
		{"gate freshness", func(s *cfztv1alpha1.CloudflareExposureSpec) {
			s.Failover.ReadinessGates[0].MaxAge.Duration = 2 * time.Minute
		}},
		{"gate data age", func(s *cfztv1alpha1.CloudflareExposureSpec) {
			s.Failover.ReadinessGates[0].MaxDataAge = &metav1.Duration{Duration: time.Hour}
		}},
		{"gate multiplicity", func(s *cfztv1alpha1.CloudflareExposureSpec) {
			peer := s.Failover.ReadinessGates[0]
			peer.Name = "additional-replica"
			s.Failover.ReadinessGates = append(s.Failover.ReadinessGates, peer)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := exposure.DeepCopy()
			tc.change(&changed.Spec)
			if got := mustConfigurationFingerprint(t, r, changed); got == want {
				t.Fatalf("%s left fingerprint unchanged at %q", tc.name, got)
			}
		})
	}
}

func TestConfigurationFingerprintRejectsDuplicateCoverage(t *testing.T) {
	r := &CloudflareExposureReconciler{}
	exposure := fingerprintExposure()
	exposure.Spec.Access.Applications[1].Domains[0] = testFooHostname + "/*"
	got, err := r.configurationFingerprint(t.Context(), nil, exposure)
	if got != "" || !errors.Is(err, errHostnameConflict) {
		t.Fatalf("fingerprint for duplicate coverage = %q, %v", got, err)
	}
}

func TestConfigurationFingerprintResolvesCurrentNamedPolicy(t *testing.T) {
	const policyName = "security-policy"
	policy := &cfztv1alpha1.CloudflareAccessPolicy{Name: policyName, Generation: 2}
	policy.Status.PolicyId = testUUID1
	policy.Status.Conditions = []metav1.Condition{{Type: ConditionReady, Status: metav1.ConditionTrue, ObservedGeneration: 1}}
	scheme := runtime.NewScheme()
	if err := cfztv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(policy).WithObjects(policy).Build()
	r := &CloudflareExposureReconciler{Client: kube}
	exposure := fingerprintExposure()
	want := mustConfigurationFingerprint(t, r, exposure)
	exposure.Spec.Access.Applications[0].Policies[0].PolicyRef = cfztv1alpha1.AccessPolicyRef{Name: policyName}
	if got, err := r.configurationFingerprint(t.Context(), nil, exposure); got != "" || !errors.Is(err, errPolicyNotReady) {
		t.Fatalf("fingerprint for stale named policy = %q, %v", got, err)
	}
	policy.Status.Conditions[0].ObservedGeneration = policy.Generation
	if err := kube.Status().Update(t.Context(), policy); err != nil {
		t.Fatal(err)
	}
	if got := mustConfigurationFingerprint(t, r, exposure); got != want {
		t.Fatalf("named policy with matching UUID = %q, want %q", got, want)
	}
	policy.Status.PolicyId = testUUID2
	if err := kube.Status().Update(t.Context(), policy); err != nil {
		t.Fatal(err)
	}
	if got := mustConfigurationFingerprint(t, r, exposure); got == want {
		t.Fatal("named policy UUID change left fingerprint unchanged")
	}
}

func fingerprintExposure() *cfztv1alpha1.CloudflareExposure {
	rootPolicy := cfztv1alpha1.AccessApplicationPolicyBinding{PolicyRef: cfztv1alpha1.AccessPolicyRef{UUID: testUUID1}}
	secondPolicy := cfztv1alpha1.AccessApplicationPolicyBinding{PolicyRef: cfztv1alpha1.AccessPolicyRef{UUID: testUUID2}}
	return &cfztv1alpha1.CloudflareExposure{
		Namespace: testDefaultNamespace,
		Name:      testFailoverExposureName,
		Spec: cfztv1alpha1.CloudflareExposureSpec{
			Hostname:  testFooHostname,
			TunnelRef: cfztv1alpha1.TunnelRef{Name: testTunnelName},
			Origin:    &cfztv1alpha1.OriginSpec{Protocol: testHTTPSProtocol, Host: "local.test", Port: 443},
			Access: cfztv1alpha1.AccessSpec{Enabled: true, Applications: []cfztv1alpha1.AccessApplicationTarget{
				{Name: testRootName, Domains: []cfztv1alpha1.AccessApplicationDomain{testFooHostname, testFooHostname + "/images", testFooHostname + "/api"},
					Policies: []cfztv1alpha1.AccessApplicationPolicyBinding{rootPolicy, secondPolicy}},
				{Name: testAdminName, Domains: []cfztv1alpha1.AccessApplicationDomain{testFooHostname + "/admin"},
					Policies: []cfztv1alpha1.AccessApplicationPolicyBinding{rootPolicy, secondPolicy}},
			}},
			Failover: &cfztv1alpha1.FailoverSpec{Group: testFailoverExposureName, ReadinessGates: []cfztv1alpha1.ReadinessGate{
				{APIVersion: testReplicaAPIVersion, Kind: "Replica", Name: testReplicaName, Condition: "Synced"},
				{APIVersion: testReplicaAPIVersion, Kind: "Replica", Name: testReplicaName, Condition: "Degraded", Status: string(metav1.ConditionFalse)},
			}},
		},
	}
}

func mustConfigurationFingerprint(t *testing.T, r *CloudflareExposureReconciler, exposure *cfztv1alpha1.CloudflareExposure) string {
	t.Helper()
	fingerprint, err := r.configurationFingerprint(t.Context(), nil, exposure)
	if err != nil {
		t.Fatal(err)
	}
	return fingerprint
}

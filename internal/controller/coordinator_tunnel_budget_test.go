package controller

import (
	"context"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/naming"
)

const (
	budgetTunnelGetOp   = "Tunnels.Get"
	budgetTunnelTokenOp = "Tunnels.Token"
)

func simulateProfiledTunnelDay(t *testing.T) int {
	t.Helper()
	const name = "budget-tunnel"
	backend := cloudflare.NewFake()
	tunnel := &cfztv1alpha1.CloudflareTunnel{
		Name: name, UID: name, Generation: 1, Finalizers: []string{naming.Finalizer},
		Spec: cfztv1alpha1.CloudflareTunnelSpec{
			TunnelName: name, Cloudflared: cfztv1alpha1.CloudflaredSpec{Namespace: budgetPrimarySite},
		},
	}
	scope := cloudflare.Scope{Kind: tunnelScopeKind, UID: string(tunnel.UID)}
	remote, err := backend.Tunnels().Create(cloudflare.WithScope(t.Context(), scope), cloudflare.CreateTunnelInput{
		Name: desiredCloudflareTunnelName(tunnel), ConfigSrc: testConfigSrcCloudflare,
	})
	if err != nil {
		t.Fatal(err)
	}
	tunnel.Status.TunnelId = remote.ID

	profile := &cfztv1alpha1.CloudflareExposureProfile{
		Name: "budget-tunnel-profile", UID: "budget-tunnel-profile", Generation: 1,
		Spec: cfztv1alpha1.CloudflareExposureProfileSpec{
			Origin: &cfztv1alpha1.ExposureProfileOrigin{Timeouts: &cfztv1alpha1.OriginTimeouts{
				Connect: &metav1.Duration{Duration: 5 * time.Second},
			}},
		},
	}
	exposure := &cfztv1alpha1.CloudflareExposure{
		Namespace: budgetPrimarySite, Name: "budget-tunnel-exposure", UID: "budget-tunnel-exposure", Generation: 1,
		Spec: cfztv1alpha1.CloudflareExposureSpec{
			Hostname: "tunnel." + budgetDNSZone, TunnelRef: cfztv1alpha1.TunnelRef{Name: tunnel.Name},
			ProfileRef: &cfztv1alpha1.ExposureProfileRef{Name: profile.Name},
			Origin:     &cfztv1alpha1.OriginSpec{Protocol: testHTTPSProtocol, Host: "service.example.com", Port: 443},
		},
	}
	scheme := runtime.NewScheme()
	for _, addToScheme := range []func(*runtime.Scheme) error{cfztv1alpha1.AddToScheme, corev1.AddToScheme, appsv1.AddToScheme} {
		if err := addToScheme(scheme); err != nil {
			t.Fatal(err)
		}
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tunnel, profile, exposure).
		WithStatusSubresource(tunnel, &appsv1.DaemonSet{}).
		WithIndex(exposure, exposureIndexTunnelRefName, func(obj client.Object) []string {
			return []string{obj.(*cfztv1alpha1.CloudflareExposure).Spec.TunnelRef.Name}
		}).Build()

	now := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	start := now
	window, windows := budgetSimulationWindows()
	end := start.Add(window * time.Duration(windows))
	calls := budgetOperationCounts{}
	endpoint := budgetCoordinator{backend: backend, calls: calls}
	base := Base{
		Client: kube, Scheme: scheme, Recorder: budgetEventRecorder{}, NewCloudflareClient: func(context.Context, CredentialsRef) (cloudflare.Client, error) {
			return endpoint, nil
		},
	}
	reconciler := &CloudflareTunnelReconciler{
		Base:      base,
		APIReader: kube, SiteID: budgetPrimarySite, tunnelClock: func() time.Time { return now },
	}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tunnel)}
	reconciles := 0
	var projection budgetProjection
	for windowEnd := start.Add(window); !windowEnd.After(end); windowEnd = windowEnd.Add(window) {
		for now.Before(windowEnd) {
			reconciles++
			result, err := reconciler.Reconcile(t.Context(), request)
			if err != nil {
				t.Fatalf("Tunnel at %v: %v", now, err)
			}
			if reconciles == 1 {
				var ds appsv1.DaemonSet
				key := client.ObjectKey{Namespace: budgetPrimarySite, Name: naming.DaemonSetName(name)}
				if err := kube.Get(t.Context(), key, &ds); err != nil {
					t.Fatal(err)
				}
				ds.Status.NumberReady = 1
				if err := kube.Status().Update(t.Context(), &ds); err != nil {
					t.Fatal(err)
				}
			}
			if result.RequeueAfter <= 0 || result.RequeueAfter > time.Minute || (reconciles > 2 && result.RequeueAfter < time.Second) {
				t.Fatalf("profiled Tunnel requeued after %v, want a bounded local refresh", result.RequeueAfter)
			}
			now = now.Add(result.RequeueAfter)
		}
		projection.recordWindow(calls)
	}
	if err := kube.Get(t.Context(), request.NamespacedName, tunnel); err != nil {
		t.Fatal(err)
	}
	if !meta.IsStatusConditionTrue(tunnel.Status.Conditions, ConditionReady) || len(tunnel.Status.Routes) != 1 {
		t.Errorf("Tunnel lost its accepted configuration: %+v", tunnel.Status)
	}
	if calls["Configurations.UpdateV2"] != 1 || calls[budgetTunnelGetOp] < 2 || calls[budgetTunnelTokenOp] < 2 {
		t.Errorf("expected one initial ingress write and periodic remote identity refreshes, got %v", calls)
	}
	if calls[budgetTunnelGetOp] >= reconciles || calls[budgetTunnelTokenOp] >= reconciles {
		t.Errorf("remote identity calls did not skip stable minute ticks: %v in %d reconciliations", calls, reconciles)
	}
	return projection.report(t, "profile-bound Tunnel", window, reconciles)
}

func (c budgetCoordinator) Tunnels() cloudflare.Tunnels {
	return budgetTunnels{Tunnels: c.backend.Tunnels(), calls: c.calls}
}

func (c budgetCoordinator) Configurations() cloudflare.Configurations { return c }

func (c budgetCoordinator) Update(ctx context.Context, id string, config cloudflare.TunnelConfiguration) error {
	op := "Configurations.Update"
	for _, rule := range config.Ingress {
		if rule.Path != "" {
			op = "Configurations.UpdateV3"
			break
		}
		if rule.OriginRequest != nil {
			op = "Configurations.UpdateV2"
		}
	}
	c.calls[op]++
	return c.backend.Configurations().Update(ctx, id, config)
}

type budgetTunnels struct {
	cloudflare.Tunnels
	calls budgetOperationCounts
}

func (c budgetTunnels) Get(ctx context.Context, id string) (*cloudflare.Tunnel, error) {
	c.calls[budgetTunnelGetOp]++
	return c.Tunnels.Get(ctx, id)
}

func (c budgetTunnels) Token(ctx context.Context, id string) (string, error) {
	c.calls[budgetTunnelTokenOp]++
	return c.Tunnels.Token(ctx, id)
}

package origin

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

const (
	originGatewayNamespace = "gateways"
	originGatewayName      = "provider-gateway"
	originGatewayHostname  = "demo.example.com"
	originGatewayService   = "provider-ingress"
	originGatewayPort      = 8443
	originGatewaySection   = "https.public"
)

func TestResolveGatewayListenerOrigin(t *testing.T) {
	gateway := originGateway()
	svc := newOriginService(originGatewayNamespace, originGatewayService, originGatewayPort)
	svc.Labels = map[string]string{GatewayNameLabel: gateway.GetName()}
	verify := true
	exposure := &cfztv1alpha1.CloudflareExposure{
		Namespace: gateway.GetNamespace(),
		Spec: cfztv1alpha1.CloudflareExposureSpec{
			SourceRef: &cfztv1alpha1.SourceRef{ApiVersion: HTTPRouteAPIVersion, Kind: GatewayKind, Name: gateway.GetName(), SectionName: originGatewaySection},
			Origin: &cfztv1alpha1.OriginSpec{
				Protocol: httpsProtocol, RoutingMode: cfztv1alpha1.RoutingModeGateway,
				TLS:      &cfztv1alpha1.OriginTLS{Verify: &verify, CABundleRef: &cfztv1alpha1.CABundleRef{Name: "trust"}},
				HTTP:     &cfztv1alpha1.OriginHTTP{HTTP2: true},
				Timeouts: &cfztv1alpha1.OriginTimeouts{Connect: &metav1.Duration{Duration: 2 * time.Second}},
			},
		},
	}
	before := exposure.DeepCopy()
	hostname, resolved, sourceHash, err := ResolveGateway(t.Context(), testGatewayReader(t, svc), exposure, gateway)
	if err != nil {
		t.Fatal(err)
	}
	if hostname != originGatewayHostname || resolved.Host != serviceDNSName(svc) || resolved.Port != originGatewayPort || resolved.RoutingMode != "" || sourceHash == "" {
		t.Fatalf("unexpected resolution for %q: %#v", hostname, resolved)
	}
	if resolved.TLS.ServerName != hostname || !*resolved.TLS.Verify || resolved.TLS.CABundleRef.Name != "trust" ||
		resolved.HTTP.HostHeader != hostname || !resolved.HTTP.HTTP2 || resolved.Timeouts.Connect.Duration != 2*time.Second {
		t.Fatalf("unexpected origin options: TLS=%+v HTTP=%+v timeouts=%+v", resolved.TLS, resolved.HTTP, resolved.Timeouts)
	}
	if !reflect.DeepEqual(exposure, before) {
		t.Fatal("origin resolution modified exposure")
	}
}

func TestGatewayListenerOriginOverrides(t *testing.T) {
	selected := &GatewaySelection{Gateway: originGateway(), Port: originGatewayPort, Hostname: originGatewayHostname}
	for _, test := range []struct {
		name string
		edit func(*cfztv1alpha1.OriginSpec)
		bad  string
	}{
		{name: "custom address", edit: func(o *cfztv1alpha1.OriginSpec) {
			o.HTTP = &cfztv1alpha1.OriginHTTP{HostHeader: "DEMO.example.com:8443"}
			o.TLS = &cfztv1alpha1.OriginTLS{ServerName: "DEMO.example.com"}
		}},
		{name: "different physical port", edit: func(o *cfztv1alpha1.OriginSpec) { o.Port = 9443 }, bad: "origin.port"},
		{name: "different SNI", edit: func(o *cfztv1alpha1.OriginSpec) {
			o.TLS = &cfztv1alpha1.OriginTLS{ServerName: "other-origin.example.com"}
		}, bad: "origin.tls.serverName"},
		{name: "different Host", edit: func(o *cfztv1alpha1.OriginSpec) {
			o.HTTP = &cfztv1alpha1.OriginHTTP{HostHeader: "other-origin.example.com"}
		}, bad: "origin.http.hostHeader"},
		{name: "different authority port", edit: func(o *cfztv1alpha1.OriginSpec) {
			o.HTTP = &cfztv1alpha1.OriginHTTP{HostHeader: originGatewayHostname + ":9443"}
		}, bad: "origin.http.hostHeader"},
	} {
		t.Run(test.name, func(t *testing.T) {
			resolved := &cfztv1alpha1.OriginSpec{Protocol: httpsProtocol, Host: "192.0.2.60"}
			test.edit(resolved)
			_, err := resolveGatewayOrigin(t.Context(), nil, resolved, selected)
			if test.bad != "" {
				if !errors.Is(err, ErrInvalidOrigin) || !strings.Contains(err.Error(), test.bad) {
					t.Fatalf("expected invalid %s, got %v", test.bad, err)
				}
				return
			}
			if err != nil || resolved.Host != "192.0.2.60" || resolved.Port != originGatewayPort ||
				resolved.TLS.ServerName != "DEMO.example.com" || resolved.HTTP.HostHeader != "DEMO.example.com:8443" {
				t.Fatalf("expected preserved overrides and defaulted port, got %#v, %v", resolved, err)
			}
		})
	}
}

func TestGatewayOriginServiceAssociation(t *testing.T) {
	gateway := originGateway()
	labeled := newOriginService(originGatewayNamespace, originGatewayService, originGatewayPort)
	labeled.Labels = map[string]string{GatewayNameLabel: gateway.GetName()}
	owned := newOriginService(originGatewayNamespace, "owned", originGatewayPort)
	owned.OwnerReferences = []metav1.OwnerReference{{APIVersion: GatewayAPIGroup + "/v1beta1", Kind: GatewayKind, Name: gateway.GetName(), UID: gateway.GetUID()}}
	stale := labeled.DeepCopy()
	stale.OwnerReferences = []metav1.OwnerReference{{APIVersion: HTTPRouteAPIVersion, Kind: GatewayKind, Name: gateway.GetName(), UID: "old-uid"}}
	contradictory := owned.DeepCopy()
	contradictory.Labels = map[string]string{GatewayNameLabel: "other-gateway"}
	udp := labeled.DeepCopy()
	udp.Name = "udp"
	udp.Spec.Ports[0].Protocol = corev1.ProtocolUDP
	externalName := labeled.DeepCopy()
	externalName.Name = "external"
	externalName.Spec.Type = corev1.ServiceTypeExternalName
	deleting := labeled.DeepCopy()
	deleting.Name = "deleting"
	deleting.Finalizers = []string{"example.com/hold"}
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	wrongPort := labeled.DeepCopy()
	wrongPort.Name = "wrong-port"
	wrongPort.Spec.Ports[0].Port = 9443
	wrongNamespace := labeled.DeepCopy()
	wrongNamespace.Namespace = "other-namespace"
	for _, test := range []struct {
		name     string
		services []client.Object
		want     string
		reason   string
	}{
		{name: "label", services: []client.Object{labeled, udp, externalName, deleting, wrongPort, wrongNamespace}, want: labeled.Name},
		{name: "owner UID", services: []client.Object{owned}, want: owned.Name},
		{name: "ambiguity", services: []client.Object{labeled, owned}, reason: "multiple Services"},
		{name: "no eligible Service", services: []client.Object{udp, externalName, deleting, wrongPort, wrongNamespace}, reason: "no Service"},
		{name: "stale owner", services: []client.Object{stale}, reason: "conflicting ownership"},
		{name: "contradictory label", services: []client.Object{contradictory}, reason: "conflicting ownership"},
	} {
		t.Run(test.name, func(t *testing.T) {
			svc, err := gatewayService(t.Context(), testGatewayReader(t, test.services...), &GatewaySelection{Gateway: gateway, Port: originGatewayPort})
			if test.reason != "" {
				if !errors.Is(err, ErrInvalidOrigin) || !strings.Contains(err.Error(), test.reason) {
					t.Fatalf("expected %q, got %v", test.reason, err)
				}
				return
			}
			if err != nil || svc.Name != test.want {
				t.Fatalf("gatewayService returned %v, %v, want %s", svc, err, test.want)
			}
		})
	}
}

func TestGatewayOriginServiceReaderErrors(t *testing.T) {
	transient := errors.New("read timed out")
	for _, test := range []struct {
		name    string
		err     error
		invalid bool
	}{
		{name: "transient", err: transient},
		{name: "forbidden", err: apierrors.NewForbidden(schema.GroupResource{Resource: "services"}, originGatewayService, errors.New("denied")), invalid: true},
		{name: "missing", err: apierrors.NewNotFound(schema.GroupResource{Resource: "services"}, originGatewayService), invalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			selected := &GatewaySelection{Gateway: originGateway(), Port: originGatewayPort}
			_, err := gatewayService(t.Context(), failedOriginServiceReader{err: test.err}, selected)
			if !errors.Is(err, test.err) || errors.Is(err, ErrInvalidOrigin) != test.invalid {
				t.Fatalf("error classification for %v: %v", test.err, err)
			}
			resolved := &cfztv1alpha1.OriginSpec{Protocol: DefaultProtocol}
			_, err = resolveBackendOrigin(t.Context(), failedOriginServiceReader{err: test.err}, resolved, newBackendOriginRoute(HTTPRouteKind, nil))
			if !errors.Is(err, test.err) || errors.Is(err, ErrInvalidOrigin) != test.invalid {
				t.Fatalf("backend error classification for %v: %v", test.err, err)
			}
		})
	}
}

func TestGatewayOriginSourceHash(t *testing.T) {
	const appSelector = "app"
	for _, test := range []struct {
		name      string
		edit      func(*unstructured.Unstructured, *GatewaySelection, *corev1.Service)
		unchanged bool
	}{
		{name: "route generation", edit: func(route *unstructured.Unstructured, _ *GatewaySelection, _ *corev1.Service) {
			route.SetGeneration(route.GetGeneration() + 1)
		}},
		{name: "Gateway UID", edit: func(_ *unstructured.Unstructured, selected *GatewaySelection, _ *corev1.Service) {
			selected.Gateway.SetUID("new-gateway-uid")
		}},
		{name: "listener section", edit: func(_ *unstructured.Unstructured, selected *GatewaySelection, _ *corev1.Service) {
			selected.SectionName = "alternate-https"
		}},
		{name: "Service generation", edit: func(_ *unstructured.Unstructured, _ *GatewaySelection, svc *corev1.Service) {
			svc.SetGeneration(svc.GetGeneration() + 1)
		}},
		{name: "Service replacement", edit: func(_ *unstructured.Unstructured, _ *GatewaySelection, svc *corev1.Service) {
			svc.SetUID("replacement-service-uid")
		}},
		{name: "Service selector with unchanged generation", edit: func(_ *unstructured.Unstructured, _ *GatewaySelection, svc *corev1.Service) {
			svc.Spec.Selector[appSelector] = "replacement"
		}},
		{name: "Service selector entry order", unchanged: true, edit: func(_ *unstructured.Unstructured, _ *GatewaySelection, svc *corev1.Service) {
			svc.Spec.Selector = map[string]string{"team": "platform", appSelector: "demo"}
		}},
		{name: "resourceVersions and status", unchanged: true, edit: func(route *unstructured.Unstructured, selected *GatewaySelection, svc *corev1.Service) {
			route.SetResourceVersion("3")
			selected.Gateway.SetResourceVersion("4")
			svc.SetResourceVersion("5")
			delete(selected.Gateway.Object, testGatewayStatusField)
			svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "203.0.113.23"}}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			route := testGatewayRoute(HTTPRouteKind)
			selected := &GatewaySelection{Gateway: originGateway(), Port: originGatewayPort, Protocol: httpsListener, SectionName: originGatewaySection}
			svc := newOriginService(originGatewayNamespace, originGatewayService, originGatewayPort)
			svc.SetUID("service-uid")
			svc.Spec.Selector = map[string]string{appSelector: "demo", "team": "platform"}
			before, err := gatewayOriginSourceHash(route, selected, svc)
			if err != nil {
				t.Fatal(err)
			}
			test.edit(route, selected, svc)
			after, err := gatewayOriginSourceHash(route, selected, svc)
			if err != nil {
				t.Fatal(err)
			}
			if (before == after) != test.unchanged {
				t.Fatalf("hash changed from %s to %s with unchanged expectation %t", before, after, test.unchanged)
			}
		})
	}
}

func originGateway() *unstructured.Unstructured {
	gateway := testGatewayWithListener(originGatewaySection, httpsListener, originGatewayHostname, originGatewayPort)
	gateway.SetName(originGatewayName)
	gateway.SetNamespace(originGatewayNamespace)
	return gateway
}

func newOriginService(namespace, name string, port int32) *corev1.Service {
	return &corev1.Service{
		Namespace: namespace,
		Name:      name,
		Spec:      corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: port, Protocol: corev1.ProtocolTCP}}},
	}
}

type failedOriginServiceReader struct{ err error }

func (r failedOriginServiceReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return r.err
}

func (r failedOriginServiceReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return r.err
}

package tunnelconfig

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/types"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
)

func TestPathPlanReplaysAcceptedAccessAndBlocksChangedIntent(t *testing.T) {
	owner := exposure("path", testAppHostname, "fallback.svc", "path-owner")
	owner.Spec.Access.Enabled = true
	owner.Spec.Routes = []cfztv1alpha1.ExposureRoute{
		{Name: "api", Match: cfztv1alpha1.RouteMatch{PathPrefix: "/api"}, Origin: cfztv1alpha1.OriginSpec{Protocol: "http", Host: "api.svc", Port: 80}},
	}
	access := map[types.UID]PathAccess{
		owner.UID: {Hash: "old-access", ApplicationIDs: map[string]string{"api": "api-app", "default": "default-app"}},
	}
	initial, err := Plan([]cfztv1alpha1.CloudflareExposure{owner}, nil, PlanOptions{PathAccess: access})
	if err != nil {
		t.Fatal(err)
	}
	if initial.Config.Ingress[0].AccessAppID != "api-app" || initial.Config.Ingress[1].AccessAppID != "default-app" {
		t.Fatalf("ingress is missing Access applications: %+v", initial.Config.Ingress)
	}
	accepted := record(initial.Routes[0])
	accepted.PathOrigins = initial.Routes[0].PathOrigins
	accepted.AccessAppID = initial.Routes[0].AccessAppID
	accepted.RoutesAccessHash = initial.Routes[0].RoutesAccessHash
	status := []cfztv1alpha1.RouteStatus{accepted}
	invalid := map[types.UID]bool{owner.UID: true}
	replay, err := Plan([]cfztv1alpha1.CloudflareExposure{owner}, status, PlanOptions{Invalid: invalid})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(replay.Config.Ingress, initial.Config.Ingress) {
		t.Fatalf("replayed ingress = %+v, want %+v", replay.Config.Ingress, initial.Config.Ingress)
	}

	access[owner.UID] = PathAccess{Blocked: true, Hash: "new-access"}
	blocked, err := Plan([]cfztv1alpha1.CloudflareExposure{owner}, status, PlanOptions{PathAccess: access})
	if err != nil {
		t.Fatal(err)
	}
	want := []cloudflare.IngressRule{{Hostname: owner.Spec.Hostname, Service: cloudflare.UnavailableService}, {Service: CatchAllService}}
	if !reflect.DeepEqual(blocked.Config.Ingress, want) {
		t.Fatalf("blocked ingress = %+v, want %+v", blocked.Config.Ingress, want)
	}
	route := blocked.Routes[0]
	if route.Hash != accepted.Hash || !route.AccessBlocked || route.RoutesAccessHash != "new-access" {
		t.Fatalf("blocked snapshot does not preserve the desired route hash and Access intent: %+v", route)
	}
}

package cloudflare

// Shared fixture values used across cloudflare package tests.
const (
	testAppID             = "app-1"
	testKeyURI            = "uri"
	testKeyType           = "type"
	testDestinationPublic = "public"
	testAppName           = "jellyfin-cfzt"
	testAdminDomain       = "jellyfin.example.com/admin"
	testHostname          = "jellyfin.example.com"
	testManagedTag        = "managed-by=cfzt-operator"
	testPolicy1ID         = "policy-1"
	testPolicy2ID         = "policy-2"
	testZoneID            = "zone-1"
	testSiteHome          = "home"
	testSitePeer          = "peer"
	testFailoverHostname  = "app.example.com"
	testFailoverGroup     = "group"
	testTunnelUID         = "tunnel-uid"
	testLocalSite         = "fake-only"
	testRouteUID          = "route-uid"
	testNullResult        = "null"
	testOriginServerName  = "origin.internal"
)

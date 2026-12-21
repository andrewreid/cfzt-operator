package cloudflare_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
)

func TestFakeTunnelsCreateGetDelete(t *testing.T) {
	ctx := context.Background()
	fc := cloudflare.NewFake()
	tuns := fc.Tunnels()

	tun, err := tuns.Create(ctx, cloudflare.CreateTunnelInput{Name: "test-tunnel", ConfigSrc: testConfigSrcCloudflare})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if tun.ID == "" {
		t.Fatal("expected non-empty ID")
	}
	if tun.Name != "test-tunnel" {
		t.Fatalf("Name: got %q want %q", tun.Name, "test-tunnel")
	}

	got, err := tuns.Get(ctx, tun.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.ID != tun.ID || got.Name != tun.Name {
		t.Fatalf("Get returned wrong tunnel: %+v", got)
	}

	if err := tuns.Delete(ctx, tun.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	_, err = tuns.Get(ctx, tun.ID)
	if !errors.Is(err, cloudflare.ErrNotFound) {
		t.Fatalf("Get after Delete: want ErrNotFound, got %v", err)
	}
}

func TestTunnelsListString(t *testing.T) {
	ctx := context.Background()
	fc := cloudflare.NewFake()
	tuns := fc.Tunnels()

	_, err := tuns.Create(ctx, cloudflare.CreateTunnelInput{Name: testTunnelName, ConfigSrc: testConfigSrcCloudflare})
	if err != nil {
		t.Fatalf("Create homelab: %v", err)
	}
	_, err = tuns.Create(ctx, cloudflare.CreateTunnelInput{Name: "other", ConfigSrc: testConfigSrcCloudflare})
	if err != nil {
		t.Fatalf("Create other: %v", err)
	}

	got, err := tuns.List(ctx, testTunnelName)
	if err != nil {
		t.Fatalf("List by name: %v", err)
	}
	if len(got) != 1 || got[0].Name != testTunnelName {
		t.Fatalf("List by name = %#v, want only homelab", got)
	}

	all, err := tuns.List(ctx, "")
	if err != nil {
		t.Fatalf("List all: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("List all length = %d, want 2", len(all))
	}
}

func TestFakeTokenIdempotent(t *testing.T) {
	ctx := context.Background()
	fc := cloudflare.NewFake()
	tuns := fc.Tunnels()

	a, _ := tuns.Create(ctx, cloudflare.CreateTunnelInput{Name: "a", ConfigSrc: testConfigSrcCloudflare})
	b, _ := tuns.Create(ctx, cloudflare.CreateTunnelInput{Name: "b", ConfigSrc: testConfigSrcCloudflare})

	tok1, err := tuns.Token(ctx, a.ID)
	if err != nil {
		t.Fatalf("Token(a): %v", err)
	}
	tok2, err := tuns.Token(ctx, a.ID)
	if err != nil {
		t.Fatalf("Token(a) repeat: %v", err)
	}
	if tok1 != tok2 {
		t.Fatalf("Token not idempotent: %q != %q", tok1, tok2)
	}

	tokB, err := tuns.Token(ctx, b.ID)
	if err != nil {
		t.Fatalf("Token(b): %v", err)
	}
	if tokB == tok1 {
		t.Fatalf("different IDs should produce different tokens")
	}
}

func TestZoneLongestSuffix(t *testing.T) {
	zone, ok := cloudflare.LongestMatchingZone([]cloudflare.Zone{
		{ID: "root", Name: "example.com"},
		{ID: testAppsZoneID, Name: "apps.example.com"},
	}, "jellyfin.apps.example.com")
	if !ok {
		t.Fatal("expected zone match")
	}
	if zone.ID != testAppsZoneID {
		t.Fatalf("zone ID = %q, want apps", zone.ID)
	}
}

func TestFakeAccessAppRoundTripMultipleDomainsAndPolicies(t *testing.T) {
	ctx := context.Background()
	fake := cloudflare.NewFake()
	app, err := fake.AccessApplications().Create(ctx, cloudflare.AccessApplicationInput{
		Name:        testAppName,
		Domains:     []string{testHostname, testAdminDomain},
		PolicyUUIDs: []string{testUUID2, testUUID1},
		Tags:        []string{testManagedTag, "source-uid=uid-1"},
	})
	if err != nil {
		t.Fatalf("Create returned error: %v", err)
	}
	if app.Domain != testHostname {
		t.Fatalf("Domain = %q, want canonical first domain", app.Domain)
	}
	if got, want := app.Domains, []string{testHostname, testAdminDomain}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Domains = %#v, want %#v", got, want)
	}
	if got, want := app.PolicyUUIDs, []string{testUUID2, testUUID1}; !reflect.DeepEqual(got, want) {
		t.Fatalf("PolicyUUIDs = %#v, want %#v", got, want)
	}

	apps, err := fake.AccessApplications().List(ctx, testHostname)
	if err != nil {
		t.Fatalf("List returned error: %v", err)
	}
	if len(apps) != 1 || apps[0].ID != app.ID {
		t.Fatalf("apps = %#v, want created app", apps)
	}
	if got, want := apps[0].Domains, []string{testHostname, testAdminDomain}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Listed Domains = %#v, want %#v", got, want)
	}
	if got, want := apps[0].PolicyUUIDs, []string{testUUID2, testUUID1}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Listed PolicyUUIDs = %#v, want %#v", got, want)
	}
}

func TestFakeAccessApplicationsEnsuresTagsImplicitly(t *testing.T) {
	ctx := context.Background()
	fake := cloudflare.NewFake()
	app, err := fake.AccessApplications().Create(ctx, cloudflare.AccessApplicationInput{
		Name:        testAppName,
		Domains:     []string{testHostname},
		PolicyUUIDs: []string{testUUID1},
		Tags:        []string{testManagedTag, "source-uid-0=uid-1"},
	})
	if err != nil {
		t.Fatalf("Create returned error: %v", err)
	}
	if err := fake.AccessTags().Delete(ctx, testManagedTag); err != nil {
		t.Fatalf("Create did not implicitly ensure managed-by tag: %v", err)
	}
	if err := fake.AccessTags().Delete(ctx, "source-uid-0=uid-1"); err != nil {
		t.Fatalf("Create did not implicitly ensure source UID tag: %v", err)
	}

	_, err = fake.AccessApplications().Update(ctx, app.ID, cloudflare.AccessApplicationInput{
		Name:        testAppName,
		Domains:     []string{testHostname},
		PolicyUUIDs: []string{testUUID1},
		Tags:        []string{testManagedTag, "source-uid-0=uid-2"},
	})
	if err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	if err := fake.AccessTags().Delete(ctx, testManagedTag); err != nil {
		t.Fatalf("Update did not implicitly ensure managed-by tag: %v", err)
	}
	if err := fake.AccessTags().Delete(ctx, "source-uid-0=uid-2"); err != nil {
		t.Fatalf("Update did not implicitly ensure source UID tag: %v", err)
	}
}

func TestFakeAccessApplicationsBroadDiscoveryIncludesPathApps(t *testing.T) {
	ctx := context.Background()
	fake := cloudflare.NewFake()

	_, err := fake.AccessApplications().Create(ctx, cloudflare.AccessApplicationInput{
		Name:        "jellyfin-root",
		Domains:     []string{testHostname},
		PolicyUUIDs: []string{testUUID1},
	})
	if err != nil {
		t.Fatalf("Create root: %v", err)
	}
	_, err = fake.AccessApplications().Create(ctx, cloudflare.AccessApplicationInput{
		Name:        "jellyfin-admin",
		Domains:     []string{testAdminDomain},
		PolicyUUIDs: []string{testUUID2},
	})
	if err != nil {
		t.Fatalf("Create path app: %v", err)
	}
	_, err = fake.AccessApplications().Create(ctx, cloudflare.AccessApplicationInput{
		Name:        "other",
		Domains:     []string{"other.example.com"},
		PolicyUUIDs: []string{"00000000-0000-4000-8000-000000000003"},
	})
	if err != nil {
		t.Fatalf("Create other: %v", err)
	}

	apps, err := fake.AccessApplications().List(ctx, testHostname)
	if err != nil {
		t.Fatalf("List returned error: %v", err)
	}
	if len(apps) != 2 {
		t.Fatalf("List returned %d apps, want 2: %#v", len(apps), apps)
	}
	got := map[string]bool{}
	for _, app := range apps {
		got[app.Name] = true
	}
	if !got["jellyfin-root"] || !got["jellyfin-admin"] {
		t.Fatalf("List did not include both root and path apps: %#v", apps)
	}
}

func TestFakeDNSRecordIdempotent(t *testing.T) {
	ctx := context.Background()
	fake := cloudflare.NewFake()
	record, err := fake.DNSRecords().Create(ctx, cloudflare.DNSRecordInput{
		ZoneID:  testZoneID,
		Name:    testHostname,
		Type:    testRecordTypeCNAME,
		Content: "tunnel.cfargotunnel.com",
		Proxied: true,
		Comment: "managed-by=cfzt-operator source-uid=uid-1",
	})
	if err != nil {
		t.Fatalf("Create returned error: %v", err)
	}
	updated, err := fake.DNSRecords().Update(ctx, record.ID, cloudflare.DNSRecordInput{
		ZoneID:  testZoneID,
		Name:    testHostname,
		Type:    testRecordTypeCNAME,
		Content: "new.cfargotunnel.com",
		Proxied: true,
		Comment: record.Comment,
	})
	if err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	if updated.ID != record.ID || updated.Content != "new.cfargotunnel.com" {
		t.Fatalf("updated = %#v", updated)
	}
}

func TestFakeDNSRecordDeleteRequiresZoneID(t *testing.T) {
	ctx := context.Background()
	fake := cloudflare.NewFake()
	record, err := fake.DNSRecords().Create(ctx, cloudflare.DNSRecordInput{
		ZoneID:  testZoneID,
		Name:    testHostname,
		Type:    testRecordTypeCNAME,
		Content: "tunnel.cfargotunnel.com",
		Proxied: true,
	})
	if err != nil {
		t.Fatalf("Create returned error: %v", err)
	}
	if err := fake.DNSRecords().Delete(ctx, "zone-2", record.ID); !errors.Is(err, cloudflare.ErrNotFound) {
		t.Fatalf("Delete wrong zone = %v, want ErrNotFound", err)
	}
	if err := fake.DNSRecords().Delete(ctx, testZoneID, record.ID); err != nil {
		t.Fatalf("Delete correct zone returned error: %v", err)
	}
}

func TestFakeZonesResolveCachesAndRefreshesOnMiss(t *testing.T) {
	ctx := context.Background()
	fake := cloudflare.NewFake()
	fake.AddZone("root", "example.com")

	zone, err := fake.Zones().Resolve(ctx, "app.example.com")
	if err != nil {
		t.Fatalf("Resolve first zone returned error: %v", err)
	}
	if zone.ID != "root" {
		t.Fatalf("zone ID = %q, want root", zone.ID)
	}
	if calls := fake.ZoneListCalls(); calls != 1 {
		t.Fatalf("List calls = %d, want 1", calls)
	}

	if _, err := fake.Zones().Resolve(ctx, "other.example.com"); err != nil {
		t.Fatalf("Resolve cached zone returned error: %v", err)
	}
	if calls := fake.ZoneListCalls(); calls != 1 {
		t.Fatalf("cached resolve List calls = %d, want 1", calls)
	}

	fake.AddZone(testAppsZoneID, "apps.internal")
	zone, err = fake.Zones().Resolve(ctx, "jellyfin.apps.internal")
	if err != nil {
		t.Fatalf("Resolve cache miss returned error: %v", err)
	}
	if zone.ID != testAppsZoneID {
		t.Fatalf("zone ID after miss = %q, want apps", zone.ID)
	}
	if calls := fake.ZoneListCalls(); calls != 2 {
		t.Fatalf("miss refresh List calls = %d, want 2", calls)
	}
}

func TestFakeConfigurationsPutOverwrites(t *testing.T) {
	ctx := context.Background()
	fake := cloudflare.NewFake()
	tunnel, err := fake.Tunnels().Create(ctx, cloudflare.CreateTunnelInput{Name: testTunnelName, ConfigSrc: testConfigSrcCloudflare})
	if err != nil {
		t.Fatalf("Create tunnel returned error: %v", err)
	}
	if err := fake.Configurations().Update(ctx, tunnel.ID, cloudflare.TunnelConfiguration{Ingress: []cloudflare.IngressRule{
		{Hostname: "a.example.com", Service: "http://a:80"}, {Service: testCatchAllService},
	}}); err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	if err := fake.Configurations().Update(ctx, tunnel.ID, cloudflare.TunnelConfiguration{Ingress: []cloudflare.IngressRule{{Service: testCatchAllService}}}); err != nil {
		t.Fatalf("Update returned error: %v", err)
	}
	config, err := fake.Configuration(tunnel.ID)
	if err != nil {
		t.Fatalf("Get returned error: %v", err)
	}
	if len(config.Ingress) != 1 || config.Ingress[0].Service != testCatchAllService {
		t.Fatalf("config = %#v", config)
	}
}

func TestFakeConfigurationsCopiesOriginRequest(t *testing.T) {
	ctx := t.Context()
	fake := cloudflare.NewFake()
	tunnel, err := fake.Tunnels().Create(ctx, cloudflare.CreateTunnelInput{Name: testTunnelName, ConfigSrc: testConfigSrcCloudflare})
	if err != nil {
		t.Fatalf("Create tunnel: %v", err)
	}
	options := &cloudflare.OriginRequest{OriginServerName: "fake-origin.internal", TLSTimeout: 3}
	config := cloudflare.TunnelConfiguration{Ingress: []cloudflare.IngressRule{
		{Hostname: "a.example.com", Service: "https://a:443", OriginRequest: options}, {Service: testCatchAllService},
	}}
	if err := fake.Configurations().Update(ctx, tunnel.ID, config); err != nil {
		t.Fatalf("Update: %v", err)
	}
	options.TLSTimeout = 9
	observed, err := fake.Configuration(tunnel.ID)
	if err != nil || observed.Ingress[0].OriginRequest.TLSTimeout != 3 {
		t.Fatalf("Configuration after input mutation = %#v, %v", observed, err)
	}
	observed.Ingress[0].OriginRequest.TLSTimeout = 8
	observed, err = fake.Configuration(tunnel.ID)
	if err != nil || observed.Ingress[0].OriginRequest.TLSTimeout != 3 {
		t.Fatalf("Configuration after output mutation = %#v, %v", observed, err)
	}
}

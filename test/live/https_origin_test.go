//go:build live

package live

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	cf "github.com/cloudflare/cloudflare-go/v4"
	"github.com/cloudflare/cloudflare-go/v4/option"
	"github.com/cloudflare/cloudflare-go/v4/zero_trust"
	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
)

func TestCloudflareHTTPSOriginConfiguration(t *testing.T) {
	if os.Getenv("CF_SMOKE_HTTPS_ORIGIN") != "1" {
		t.Skip("set CF_SMOKE_HTTPS_ORIGIN=1 to check HTTPS ingress configuration in the test account")
	}
	cfg := loadSmokeConfig(t)
	coordinator := newCoordinatorClient(t, cfg, cfg.siteID, cfg.coordinatorToken)
	reader := zero_trust.NewTunnelCloudflaredConfigurationService(option.WithEnvironmentProduction(), option.WithAPIToken(cfg.apiToken))
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	id := uuid.NewString()
	name := "cfzt-https-" + id
	scope := cloudflare.Scope{Kind: "Tunnel", UID: name}
	ctx = cloudflare.WithScope(ctx, scope)
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		err := cloudflare.CleanupPending(cloudflare.WithScope(cleanupCtx, scope), coordinator)
		if err != nil && !errors.Is(err, cloudflare.ErrNotFound) {
			t.Errorf("clean up disposable tunnel %s: %v", name, err)
		}
	})
	tunnel, err := coordinator.Tunnels().Create(ctx, cloudflare.CreateTunnelInput{Name: name, ConfigSrc: "cloudflare"})
	must(t, err, "create disposable tunnel")
	if tunnel == nil || tunnel.ID == "" || tunnel.Name != name {
		t.Fatal("coordinator did not return the disposable tunnel")
	}

	caPath := "/etc/cfzt/ca/" + strings.Repeat("a", 64) + ".pem"
	rotatedCAPath := "/etc/cfzt/ca/" + strings.Repeat("b", 64) + ".pem"
	want := cloudflare.TunnelConfiguration{Ingress: []cloudflare.IngressRule{
		{Hostname: "ca-" + id + "." + cfg.testZone, Service: "https://verified.origin.invalid:8443", OriginRequest: &cloudflare.OriginRequest{
			OriginServerName: "verified.origin.invalid", CAPool: caPath, HTTPHostHeader: "verified.origin.invalid:8443",
			HTTP2Origin: true, ConnectTimeout: 7, TLSTimeout: 3,
		}},
		{Hostname: "sni-" + id + "." + cfg.testZone, Service: "https://other.origin.invalid:443", OriginRequest: &cloudflare.OriginRequest{
			OriginServerName: "alternate.origin.invalid", HTTPHostHeader: "alternate.origin.invalid",
			ConnectTimeout: 8, TLSTimeout: 4,
		}},
		{Service: "http_status:404"},
	}}
	must(t, coordinator.Configurations().Update(ctx, tunnel.ID, want), "write HTTPS ingress document")
	version := checkRemoteHTTPSIngress(t, ctx, reader, cfg.accountID, tunnel.ID, 0, want)
	want.Ingress[0].OriginRequest.CAPool = rotatedCAPath
	must(t, coordinator.Configurations().Update(ctx, tunnel.ID, want), "write rotated CA path")
	checkRemoteHTTPSIngress(t, ctx, reader, cfg.accountID, tunnel.ID, version, want)
}

func checkRemoteHTTPSIngress(t *testing.T, ctx context.Context, reader *zero_trust.TunnelCloudflaredConfigurationService,
	accountID, tunnelID string, previousVersion int64, want cloudflare.TunnelConfiguration,
) int64 {
	t.Helper()
	var observed cloudflare.TunnelConfiguration
	var version int64
	err := wait.PollUntilContextTimeout(ctx, time.Second, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		var err error
		observed, version, err = readRemoteTunnelConfiguration(ctx, reader, accountID, tunnelID)
		return version > previousVersion && reflect.DeepEqual(observed, want), err
	})
	if err != nil {
		gotJSON, _ := json.Marshal(observed)
		wantJSON, _ := json.Marshal(want)
		t.Fatalf("verify Cloudflare ingress at version %d newer than %d: %v\ngot  %s\nwant %s", version, previousVersion, err, gotJSON, wantJSON)
	}
	return version
}

func readRemoteTunnelConfiguration(ctx context.Context, reader *zero_trust.TunnelCloudflaredConfigurationService,
	accountID, tunnelID string,
) (cloudflare.TunnelConfiguration, int64, error) {
	var observed cloudflare.TunnelConfiguration
	params := zero_trust.TunnelCloudflaredConfigurationGetParams{AccountID: cf.F(accountID)}
	config, err := reader.Get(ctx, tunnelID, params)
	if err != nil {
		if apiErr, ok := errors.AsType[*cf.Error](err); ok {
			if apiErr.StatusCode == 404 {
				return observed, 0, nil
			}
			return observed, 0, fmt.Errorf("independent Cloudflare configuration read returned HTTP %d", apiErr.StatusCode)
		}
		return observed, 0, errors.New("independent Cloudflare configuration read failed")
	}
	if config.TunnelID != tunnelID ||
		config.Source != zero_trust.TunnelCloudflaredConfigurationGetResponseSourceCloudflare {
		return observed, 0, errors.New("Cloudflare configuration did not identify the disposable remote tunnel")
	}
	// Decode the actual response into integer timeout fields to verify the API's wire units.
	if err := json.Unmarshal([]byte(config.Config.JSON.RawJSON()), &observed); err != nil {
		return observed, 0, errors.New("Cloudflare returned an unexpected ingress document format")
	}
	for index, rule := range observed.Ingress {
		if rule.OriginRequest != nil && *rule.OriginRequest == (cloudflare.OriginRequest{}) {
			observed.Ingress[index].OriginRequest = nil
		}
	}
	return observed, config.Version, nil
}

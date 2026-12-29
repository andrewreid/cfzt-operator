package cloudflare

import (
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

func coordinatorMetricsTestSite(t *testing.T, siteID string) string {
	t.Helper()
	t.Cleanup(func() {
		for _, vector := range []*prometheus.MetricVec{
			coordinatorRequests.MetricVec, coordinatorRequestDuration.MetricVec, coordinatorErrors.MetricVec,
			coordinatorCacheHits.MetricVec, coordinatorCacheMisses.MetricVec,
		} {
			vector.DeletePartialMatch(prometheus.Labels{"site_id": siteID})
		}
	})
	return siteID
}

func TestCoordinatorRequestMetrics(t *testing.T) {
	siteID := coordinatorMetricsTestSite(t, "request-metrics-site")
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var request coordinatorRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		switch request.ID {
		case "available":
			_, _ = io.WriteString(w, `{"Result":{"ID":"available"}}`)
		case "missing":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"Code":"NotFound"}`)
		case "limited":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"Code":"RateLimited"}`)
		case "malformed":
			_, _ = io.WriteString(w, `{"Result":`)
		default:
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, `{"Code":"unexpected-remote-data"}`)
		}
	}))
	t.Cleanup(server.Close)
	client := coordinatorForTest(t, server, "metrics-test-account", siteID, wireTestCredential)
	if _, err := client.Tunnels().Get(t.Context(), "no-scope"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Get without resource scope returned %v, want ErrInvalid", err)
	}
	for _, tc := range []struct {
		id   string
		kind string
		err  error
	}{
		{"available", scopeKindTunnel, nil},
		{"missing", scopeKindTunnel, ErrNotFound},
		{"limited", scopeKindTunnel, ErrRateLimited},
		{"malformed", scopeKindTunnel, ErrUnavailable},
		{"unknown-error", "unexpected-scope-kind", ErrUnavailable},
	} {
		ctx := WithScope(t.Context(), Scope{Kind: tc.kind, UID: "metrics-test-resource"})
		if _, err := client.Tunnels().Get(ctx, tc.id); !errors.Is(err, tc.err) {
			t.Errorf("Get %s returned %v, want %v", tc.id, err, tc.err)
		}
	}
	if requests.Load() != 5 {
		t.Fatalf("coordinator received %d requests, want 5", requests.Load())
	}
	// A transport failure still counts towards attempted requests for this site.
	server.Close()
	ctx := WithScope(t.Context(), Scope{Kind: scopeKindTunnel, UID: "metrics-test-resource"})
	if _, err := client.Tunnels().Get(ctx, "unreachable"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Get after closing the server returned %v, want ErrUnavailable", err)
	}

	families, err := ctrlmetrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	wantRequests := map[string]float64{
		"Tunnel/success":      1,
		"Tunnel/not_found":    1,
		"Tunnel/rate_limited": 1,
		"Tunnel/unavailable":  2,
		"other/unavailable":   1,
	}
	wantErrors := maps.Clone(wantRequests)
	delete(wantErrors, "Tunnel/success")
	want := map[string]map[string]float64{
		"cfzt_coordinator_requests_total":           wantRequests,
		"cfzt_coordinator_request_duration_seconds": wantRequests,
		"cfzt_coordinator_errors_total":             wantErrors,
	}
	for _, family := range families {
		name := family.GetName()
		if want[name] == nil {
			continue
		}
		got := map[string]float64{}
		for _, metric := range family.Metric {
			labels := map[string]string{}
			for _, label := range metric.Label {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["site_id"] != siteID {
				continue
			}
			if len(labels) != 4 || labels["operation"] != "Tunnels.Get" {
				t.Errorf("unexpected labels on %s: %v", name, labels)
			}
			value := metric.GetCounter().GetValue()
			if histogram := metric.GetHistogram(); histogram != nil {
				value = float64(histogram.GetSampleCount())
				if histogram.GetSampleSum() <= 0 {
					t.Errorf("duration sum for %v = %v, want positive duration", labels, histogram.GetSampleSum())
				}
			}
			got[labels["kind"]+"/"+labels["result"]] = value
		}
		if !maps.Equal(got, want[name]) {
			t.Errorf("%s samples = %v, want %v", name, got, want[name])
		}
		delete(want, name)
	}
	if len(want) != 0 {
		t.Errorf("missing metric families: %v", want)
	}
}

func TestCoordinatorCacheMetrics(t *testing.T) {
	siteID := coordinatorMetricsTestSite(t, "cache-metrics-site")
	RecordCoordinatorCacheHit(CoordinatorCacheExposurePublication, scopeKindExposure, siteID)
	RecordCoordinatorCacheMiss(CoordinatorCacheExposurePublication, scopeKindExposure, siteID)
	RecordCoordinatorCacheMiss("arbitrary-operation", scopeKindExposure, siteID)
	families, err := ctrlmetrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"cfzt_coordinator_cache_hits_total": true, "cfzt_coordinator_cache_misses_total": true}
	for _, family := range families {
		name := family.GetName()
		if !want[name] {
			continue
		}
		matches := 0
		for _, metric := range family.Metric {
			labels := map[string]string{}
			for _, label := range metric.Label {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["site_id"] != siteID {
				continue
			}
			matches++
			if len(labels) != 3 || labels["operation"] != "Exposure.Publication" || labels["kind"] != scopeKindExposure || metric.GetCounter().GetValue() != 1 {
				t.Errorf("unexpected %s sample: %v", name, metric)
			}
		}
		if matches != 1 {
			t.Errorf("%s has %d samples for %s, want one", name, matches, siteID)
		}
		delete(want, name)
	}
	if len(want) != 0 {
		t.Errorf("missing metric families: %v", want)
	}
}

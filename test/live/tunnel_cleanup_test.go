//go:build live

package live

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/cloudflare"
	"github.com/andrewreid/cfzt-operator/internal/naming"
	cf "github.com/cloudflare/cloudflare-go/v4"
	"github.com/cloudflare/cloudflare-go/v4/option"
	"github.com/cloudflare/cloudflare-go/v4/zero_trust"
	"github.com/google/uuid"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestSmokeConnectorCleanup(t *testing.T) {
	for _, tc := range []struct {
		name         string
		wrongUID     bool
		wrongRemote  bool
		gracePending bool
		podReappears bool
		daemonSet    bool
		wantList     int32
		wantDelete   int32
	}{
		{name: "only old valid connector ID", wantList: 1, wantDelete: 1},
		{name: "replacement CR", wrongUID: true},
		{name: "foreign tunnel name", wrongRemote: true},
		{name: "grace period still running", gracePending: true},
		{name: "pod reappeared during list", podReappears: true, wantList: 1},
		{name: "daemonset still present", daemonSet: true, wantList: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			h := &smokeHarness{
				cfg:              smokeConfig{tunnelName: "cfzt-smoke-test", operatorNamespace: "cfzt-system", accountID: "test-account"},
				createdTunnelUID: types.UID(uuid.NewString()),
				cf:               cloudflare.NewFake(),
			}
			tunnel := h.tunnelObject()
			tunnel.UID = h.createdTunnelUID
			tunnel.Finalizers = []string{naming.Finalizer}
			tunnel.DeletionTimestamp = new(metav1.NewTime(time.Now().Add(-3 * smokeConnectorDrainGrace)))
			name := h.expectedTunnelName(*tunnel)
			if tc.wrongRemote {
				name += "-foreign"
			}
			remote, err := h.cf.Tunnels().Create(ctx, cloudflare.CreateTunnelInput{Name: name})
			must(t, err, "create fake remote tunnel")
			tunnel.Status.TunnelId = remote.ID
			if tc.wrongUID {
				tunnel.UID = types.UID(uuid.NewString())
			}
			scheme := runtime.NewScheme()
			must(t, cfztv1alpha1.AddToScheme(scheme), "register test CRD")
			must(t, clientgoscheme.AddToScheme(scheme), "register core types")
			daemonSetName := naming.DaemonSetName(tunnel.Name)
			objects := []client.Object{tunnel}
			if tc.daemonSet {
				objects = append(objects, &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: daemonSetName, Namespace: h.cfg.operatorNamespace}})
			}
			h.k8s = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			stoppedSince := time.Now().Add(-2 * smokeConnectorDrainGrace)
			if tc.gracePending {
				stoppedSince = time.Now()
			}
			state := smokeConnectorCleanup{tunnelID: remote.ID, stoppedSince: stoppedSince}
			oldID := uuid.NewString()
			older := stoppedSince.Add(-time.Minute)
			var listed, deleted atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if want := "/accounts/test-account/cfd_tunnel/" + remote.ID + "/connections"; req.URL.Path != want {
					t.Errorf("unexpected Cloudflare API path %q", req.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var result any
				switch req.Method {
				case http.MethodGet:
					listed.Add(1)
					if tc.podReappears {
						pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: daemonSetName + "-new", Namespace: h.cfg.operatorNamespace}}
						if err := h.k8s.Create(req.Context(), pod); err != nil {
							t.Errorf("recreate pod: %v", err)
						}
					}
					result = []zero_trust.Client{
						{ID: oldID, RunAt: older, Conns: []zero_trust.ClientConn{{IsPendingReconnect: false}}},
						{ID: uuid.NewString(), RunAt: stoppedSince.Add(time.Second)},
						{ID: "", RunAt: older},
						{ID: uuid.NewString()},
					}
				case http.MethodDelete:
					deleted.Add(1)
					if got := req.URL.Query().Get("client_id"); got != oldID || len(req.URL.Query()["client_id"]) != 1 {
						t.Errorf("DELETE client_id = %q, want the old connector ID %q", got, oldID)
					}
				default:
					t.Errorf("unexpected Cloudflare method %q", req.Method)
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if err := json.NewEncoder(w).Encode(map[string]any{"success": true, "result": result}); err != nil {
					t.Errorf("write API response: %v", err)
				}
			}))
			defer server.Close()
			sdk := cf.NewClient(option.WithAPIToken("test-token"), option.WithBaseURL(server.URL), option.WithMaxRetries(0))
			removed, err := h.clearStaleConnectorRegistrations(ctx, sdk.ZeroTrust.Tunnels.Cloudflared.Connections, tunnel, &state)
			must(t, err, "check stale connectors")
			if listed.Load() != tc.wantList || deleted.Load() != tc.wantDelete || removed != int(tc.wantDelete) {
				t.Fatalf("listed=%d deleted=%d removed=%d, want listed=%d deleted=%d", listed.Load(), deleted.Load(), removed, tc.wantList, tc.wantDelete)
			}
		})
	}
}

package cloudflare

import "testing"

func TestCoordinatorClientIdentity(t *testing.T) {
	const endpoint = "https://coordinator.example.com"
	const account = "account"
	identity := func(endpoint, account, site, token string) string {
		t.Helper()
		client, err := NewCoordinator(endpoint, account, site, token)
		if err != nil {
			t.Fatal(err)
		}
		return CoordinatorClientIdentity(client)
	}
	original := identity(endpoint, account, testSiteHome, wireTestCredential)
	if original == "" || identity(endpoint+coordinatorPath, account, testSiteHome, wireTestCredential) != original {
		t.Fatal("the same coordinator binding should have a stable nonempty identity")
	}
	for _, tc := range []struct {
		name     string
		endpoint string
		account  string
		site     string
		token    string
	}{
		{"endpoint", "https://other.example.com", account, testSiteHome, wireTestCredential},
		{"account ID", endpoint, "other-account", testSiteHome, wireTestCredential},
		{"site", endpoint, account, "other-site", wireTestCredential},
		{"token", endpoint, account, testSiteHome, wireTestCredential + "new"},
	} {
		if identity(tc.endpoint, tc.account, tc.site, tc.token) == original {
			t.Errorf("a change to the %s should change the coordinator identity", tc.name)
		}
	}
	if CoordinatorClientIdentity(NewFake()) != "" {
		t.Fatal("a non-coordinator client should have no coordinator identity")
	}
}

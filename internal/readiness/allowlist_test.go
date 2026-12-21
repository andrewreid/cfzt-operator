package readiness

import "testing"

func TestAllowedResourcesRejectUnsafeFlags(t *testing.T) {
	for _, arg := range []string{
		"v1,Secret,secrets,applications",
		"*/v1,Signal,signals,applications",
		"replication.example.org/v1,*,signals,applications",
		"replication.example.org/v1,Signal,*,applications",
		"replication.example.org/v1,Signal,signals/status,applications",
		"replication.example.org/v1,Signal,signals,*",
		"replication.example.org/v1,Signal,signals,",
		"rbac.authorization.k8s.io/v1,Role,roles,applications",
		"replication.example.org/v1,Signal,signals,applications\n--leader-elect=false",
	} {
		t.Run(arg, func(t *testing.T) {
			var flags AllowedResources
			if err := flags.Set(arg); err == nil || len(flags) != 0 {
				t.Fatalf("unsafe allowlist entry accepted: %v", flags)
			}
		})
	}
}

func TestAllowedResourcesFlagsAndNamespaceIsolation(t *testing.T) {
	var flags AllowedResources
	for _, arg := range []string{
		"replication.example.org/v1,ReplicationStatus,replicationstatuses,applications",
		"replication.example.org/v1,ReplicationStatus,replicationstatuses,database",
	} {
		if err := flags.Set(arg); err != nil {
			t.Fatal(err)
		}
	}
	compiled, err := compileAllowlist(flags)
	if err != nil {
		t.Fatal(err)
	}
	if len(compiled) != 2 || compiled[gateTarget{testGVK, "database"}] != testGVR.Resource ||
		compiled[gateTarget{testGVK, testNamespace}] != testGVR.Resource || compiled[gateTarget{testGVK, "other"}] != "" {
		t.Fatalf("unexpected compiled allowlist: %v", compiled)
	}
	conflict := testResource()
	conflict.Resource = "anotherresource"
	if _, err := compileAllowlist(append(flags, conflict)); err == nil {
		t.Fatal("conflicting exact mappings were accepted")
	}
}

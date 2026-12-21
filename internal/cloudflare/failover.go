package cloudflare

import "context"

const (
	FailoverAcquire                = "Acquire"
	FailoverRenew                  = "Renew"
	FailoverHold                   = "Hold"
	FailoverWait                   = "Wait"
	FailoverAwaitingPromotion      = "AwaitingPromotion"
	FailoverBlocked                = "Blocked"
	FailoverReleased               = "Released"
	ConfigurationMatch             = "Match"
	ConfigurationMismatch          = "Mismatch"
	ConfigurationUnknown           = "Unknown"
	ConfigurationPending           = "Pending"
	ConfigurationBootstrapRequired = "BootstrapRequired"
	failoverPolicyAutomatic        = "Automatic"
	failoverPolicyManual           = "Manual"
)

// FailoverInput configures a decision, confirmation, or cleanup. Evidence
// selects the V2 decision protocol. BlockAcquisition still allows a live
// incumbent to renew. EvidenceExpiresAtMillis, when set, is the Unix-millisecond
// deadline for acquisition. CheckDNS and CheckAccess request additional Release
// checks. SiteID identifies callers in the fake. The coordinator uses the
// authenticated site identity.
type FailoverInput struct {
	Policy                   string
	LeaseSeconds             int32
	ForceToken               string
	CheckDNS                 bool   `json:",omitempty"`
	CheckAccess              bool   `json:",omitempty"`
	SiteID                   string `json:"-"`
	Evidence                 bool   `json:"-"`
	ConfigurationFingerprint string
	RequireMatch             bool
	BlockAcquisition         bool
	EvidenceExpiresAtMillis  int64 `json:",omitempty"`
}

// FailoverState reports the coordinator's decision and ownership. RenewedAt
// and ExpiresAt use Unix seconds. ConfigurationResult and MatchRequired are
// reported by V2 operations.
type FailoverState struct {
	Owner               string
	TunnelID            string
	Generation          int64
	RenewedAt           int64
	ExpiresAt           int64
	Action              string
	RetryAfterSeconds   int64
	DNSClaimed          bool
	AccessClaimed       bool
	ConfigurationResult string
	MatchRequired       bool
}

type Failover interface {
	Decide(ctx context.Context, in FailoverInput) (*FailoverState, error)
	Confirm(ctx context.Context, in FailoverInput) (*FailoverState, error)
	Inspect(ctx context.Context, in FailoverInput) (*FailoverState, error)
	Release(ctx context.Context, in FailoverInput) (*FailoverState, error)
}

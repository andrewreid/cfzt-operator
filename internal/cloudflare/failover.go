package cloudflare

import "context"

const (
	FailoverAcquire                = "Acquire"
	FailoverRenew                  = "Renew"
	FailoverHold                   = "Hold"
	FailoverDrain                  = "Drain"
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
	failoverPolicyHealthAware      = "HealthAware"
)

const (
	FailoverHealthHealthy              = "Healthy"
	FailoverHealthUnhealthy            = "Unhealthy"
	FailoverHealthUnknown              = "Unknown"
	HealthDecisionServing              = "Serving"
	HealthDecisionDraining             = "Draining"
	HealthDecisionUnknown              = "HealthUnknown"
	HealthDecisionIneligible           = "Ineligible"
	HealthDecisionWaiting              = "Waiting"
	HealthDecisionCooldown             = "Cooldown"
	HealthDecisionElecting             = "Electing"
	HealthDecisionConfigurationBlocked = "ConfigurationBlocked"
)

// FailoverInput configures a decision, confirmation, or cleanup. Evidence
// selects the V2 decision protocol. HealthAware requires Evidence and
// RequireMatch and selects V3. BlockAcquisition still allows a live incumbent
// to renew. EvidenceExpiresAtMillis and HealthExpiresAtMillis use Unix
// milliseconds. CheckDNS and CheckAccess request additional Release checks.
// SiteID identifies callers in the fake. The coordinator uses the authenticated
// site identity.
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
	EvidenceExpiresAtMillis  int64  `json:",omitempty"`
	HealthState              string `json:",omitempty"`
	HealthExpiresAtMillis    int64  `json:",omitempty"`
	Priority                 int32
	CooldownSeconds          int64
	Maintenance              bool
}

// FailoverState reports the coordinator's decision and ownership. RenewedAt,
// ExpiresAt, and CooldownUntil use Unix seconds. ConfigurationResult and
// MatchRequired are reported by V2 and V3. V3 also reports HealthDecision and
// the caller's cooldown deadline, if any. CutoverPending means the acquiring
// site still needs to confirm publication while its acquisition gates pass.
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
	HealthDecision      string `json:",omitempty"`
	CooldownUntil       int64  `json:",omitempty"`
	CutoverPending      bool   `json:",omitempty"`
}

type Failover interface {
	Decide(ctx context.Context, in FailoverInput) (*FailoverState, error)
	Confirm(ctx context.Context, in FailoverInput) (*FailoverState, error)
	Inspect(ctx context.Context, in FailoverInput) (*FailoverState, error)
	Release(ctx context.Context, in FailoverInput) (*FailoverState, error)
}

func (in FailoverInput) validHealthAwareInput() bool {
	if !in.Evidence || !in.RequireMatch || in.Priority < 0 || in.Priority > 1000 ||
		in.CooldownSeconds < 1 || in.CooldownSeconds > 86400 ||
		in.HealthExpiresAtMillis < 0 || in.HealthExpiresAtMillis > maxWireInteger {
		return false
	}
	switch in.HealthState {
	case "", FailoverHealthHealthy, FailoverHealthUnhealthy, FailoverHealthUnknown:
		return true
	default:
		return false
	}
}

// Coordinator integers must be representable exactly in JavaScript.
const maxWireInteger = 1<<53 - 1

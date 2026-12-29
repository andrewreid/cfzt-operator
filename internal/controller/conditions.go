package controller

import (
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	ConditionReady       = "Ready"
	ConditionProgressing = "Progressing"

	ConditionPublicationReady    = "PublicationReady"
	ConditionTunnelReady         = "TunnelReady"
	ConditionOriginResolved      = "OriginResolved"
	ConditionOriginReachable     = "OriginReachable"
	ConditionOriginTLSValid      = "OriginTLSValid"
	ConditionOriginHealthy       = "OriginHealthy"
	ConditionDNSReady            = "DNSReady"
	ConditionServing             = "Serving"
	ConditionFailoverEligible    = "FailoverEligible"
	ConditionReadinessGatesReady = "ReadinessGatesReady"
	ConditionConfigurationMatch  = "ConfigurationMatch"

	ReasonCredentialsMissing            = "CredentialsMissing"
	ReasonTunnelCreating                = "TunnelCreating"
	ReasonTunnelNameInvalid             = "TunnelNameInvalid"
	ReasonForeignTunnel                 = "ForeignTunnel"
	ReasonTokenFetchFailed              = "TokenFetchFailed"
	ReasonIngressWritePending           = "IngressWritePending"
	ReasonWorkloadNotReady              = "WorkloadNotReady"
	ReasonOriginInvalid                 = "OriginInvalid"
	ReasonProfileInvalid                = "ProfileInvalid"
	ReasonHostnameConflict              = "HostnameConflict"
	ReasonForeignResource               = "ForeignResource"
	ReasonAccessAppPending              = "AccessAppPending"
	ReasonAccessPending                 = "AccessPending"
	ReasonAccessApplicationsUnsupported = "AccessApplicationsUnsupported"
	ReasonIdentityProvidersUnresolved   = "IdentityProvidersUnresolved"
	ReasonPolicyNotFound                = "PolicyNotFound"
	ReasonPolicyNotReady                = "PolicyNotReady"
	ReasonDNSWriteFailed                = "DNSWriteFailed"
	ReasonBlockedByExposures            = "BlockedByExposures"
	ReasonForeignPolicy                 = "ForeignPolicy"
	ReasonTunnelNotReady                = "TunnelNotReady"
	ReasonNetworkInvalid                = "NetworkInvalid"
	ReasonForeignRoute                  = "ForeignRoute"
	ReasonRouteWriteFailed              = "RouteWriteFailed"
	ReasonBlockedByRoutes               = "BlockedByRoutes"
	ReasonUnsupportedDrift              = "UnsupportedDrift"
	ReasonReconciled                    = "Reconciled"

	// Failover reasons.
	ReasonStandby                        = "Standby"
	ReasonAwaitingPromotion              = "AwaitingPromotion"
	ReasonLeaseConflict                  = "LeaseConflict"
	ReasonFailoverUnavailable            = "FailoverUnavailable"
	ReasonFailoverRequiresManagedDNS     = "FailoverRequiresManagedDNS"
	ReasonFailoverRequiresDistinctSiteID = "FailoverRequiresDistinctSiteID"
	ReasonFailoverGroupConflict          = "FailoverGroupConflict"
	ReasonConfigurationMatch             = "ConfigurationMatch"
	ReasonConfigurationMismatch          = "ConfigurationMismatch"
	ReasonConfigurationPending           = "ConfigurationPending"
	ReasonConfigurationBootstrapRequired = "ConfigurationBootstrapRequired"
	ReasonConfigurationUnknown           = "ConfigurationUnknown"
	ReasonConfigurationUnresolved        = "ConfigurationUnresolved"
	ReasonReadinessGatesReady            = "ReadinessGatesReady"
	ReasonReadinessGatesNotReady         = "ReadinessGatesNotReady"
	ReasonReadinessGatesUnknown          = "ReadinessGatesUnknown"

	EventCreatedTunnel         = "CreatedTunnel"
	EventRecoveredTunnel       = "RecoveredTunnel"
	EventRenamedTunnel         = "RenamedTunnel"
	EventUpdatedTunnelConfig   = "UpdatedTunnelConfig"
	EventDeletedTunnel         = "DeletedTunnel"
	EventCreatedAccessApp      = "CreatedAccessApp"
	EventUpdatedAccessApp      = "UpdatedAccessApp"
	EventDeletedAccessApp      = "DeletedAccessApp"
	EventCreatedDNSRecord      = "CreatedDNSRecord"
	EventUpdatedDNSRecord      = "UpdatedDNSRecord"
	EventDeletedDNSRecord      = "DeletedDNSRecord"
	EventCreatedAccessPolicy   = "CreatedAccessPolicy"
	EventRecoveredAccessPolicy = "RecoveredAccessPolicy"
	EventUpdatedAccessPolicy   = "UpdatedAccessPolicy"
	EventDeletedAccessPolicy   = "DeletedAccessPolicy"
	EventHostnameConflict      = "HostnameConflict"
	EventOriginInvalid         = "OriginInvalid"
	EventTokenRotated          = "TokenRotated"
	EventBlockedByExposures    = "BlockedByExposures"
	EventCreatedRoute          = "CreatedRoute"
	EventUpdatedRoute          = "UpdatedRoute"
	EventDeletedRoute          = "DeletedRoute"
	EventForeignRoute          = "ForeignRoute"
	EventBlockedByRoutes       = "BlockedByRoutes"

	// Failover events.
	EventPromotedToPrimary = "PromotedToPrimary"
	EventDemotedToStandby  = "DemotedToStandby"
	EventLeaseAcquired     = "LeaseAcquired"
	EventLeaseRenewed      = "LeaseRenewed"
	EventLeaseConflict     = "LeaseConflict"
	EventForcePromoted     = "ForcePromoted"
	// EventAwaitingManualPromotion fires when a Manual-policy Standby declines
	// to auto-promote (expired peer lease, or absent day-1 lease). Warning so
	// monitoring can alert that a deliberate force-promote is required.
	EventAwaitingManualPromotion = "AwaitingManualPromotion"
)

func setCondition(conditions *[]metav1.Condition, conditionType string, status metav1.ConditionStatus, reason, message string, observedGeneration int64) {
	meta.SetStatusCondition(conditions, metav1.Condition{
		Type:               conditionType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: observedGeneration,
	})
}

func setReadinessConditions(conditions *[]metav1.Condition, generation int64, ready bool, reason, message string) {
	readyStatus, progressingStatus := metav1.ConditionFalse, metav1.ConditionTrue
	if ready {
		readyStatus, progressingStatus = metav1.ConditionTrue, metav1.ConditionFalse
	}
	setCondition(conditions, ConditionReady, readyStatus, reason, message, generation)
	setCondition(conditions, ConditionProgressing, progressingStatus, reason, message, generation)
}

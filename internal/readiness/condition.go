package readiness

import (
	"errors"
	"regexp"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

const (
	conditionMalformedReason = "ConditionMalformed"
	gateSatisfiedReason      = "GateSatisfied"
)

var timestampPattern = regexp.MustCompile(
	`^[0-9]{4}-[0-9]{2}-[0-9]{2}T([01][0-9]|2[0-3]):[0-5][0-9]:[0-5][0-9](\.[0-9]{1,9})?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])$`,
)

func evaluateCondition(obj *unstructured.Unstructured, gate cfztv1alpha1.ReadinessGate, now time.Time, result *cfztv1alpha1.ReadinessGateStatus) {
	condition, reason := findCondition(obj, gate.Condition)
	if reason != "" {
		result.Reason = reason
		return
	}
	if reason = checkGeneration(obj, condition); reason != "" {
		result.Reason = reason
		return
	}
	result.ObservedAt, result.Reason = assessmentTime(condition, now, gate.MaxAge.Duration)
	if result.Reason != "" {
		return
	}
	if gate.MaxDataAge != nil {
		result.LastVerifiedTime, result.Reason = verificationTime(condition, now, gate.MaxDataAge.Duration)
		if result.Reason != "" {
			return
		}
	}
	status, _ := condition["status"].(string)
	switch status {
	case gate.Status:
		result.Status, result.Reason = metav1.ConditionTrue, gateSatisfiedReason
	case string(metav1.ConditionTrue), string(metav1.ConditionFalse):
		result.Status, result.Reason = metav1.ConditionFalse, "UnexpectedStatus"
	case string(metav1.ConditionUnknown):
		result.Reason = "ConditionUnknown"
	default:
		result.Reason = conditionMalformedReason
	}
}

func findCondition(obj *unstructured.Unstructured, conditionType string) (map[string]any, string) {
	raw, found, err := unstructured.NestedFieldNoCopy(obj.Object, "status", "conditions")
	if err != nil {
		return nil, conditionMalformedReason
	}
	if !found {
		return nil, "ConditionMissing"
	}
	conditions, ok := raw.([]any)
	if !ok {
		return nil, conditionMalformedReason
	}
	var match map[string]any
	for _, rawCondition := range conditions {
		condition, ok := rawCondition.(map[string]any)
		if !ok {
			return nil, conditionMalformedReason
		}
		currentType, ok := condition["type"].(string)
		if !ok || currentType == "" {
			return nil, conditionMalformedReason
		}
		if currentType != conditionType {
			continue
		}
		if match != nil {
			return nil, "ConditionAmbiguous"
		}
		match = condition
	}
	if match == nil {
		return nil, "ConditionMissing"
	}
	return match, ""
}

func checkGeneration(obj *unstructured.Unstructured, condition map[string]any) string {
	generation, _, err := unstructured.NestedInt64(obj.Object, "metadata", "generation")
	if err != nil || generation < 0 {
		return "GenerationMalformed"
	}
	local, hasLocal, localErr := unstructured.NestedInt64(condition, "observedGeneration")
	global, hasGlobal, globalErr := unstructured.NestedInt64(obj.Object, "status", "observedGeneration")
	if localErr != nil || globalErr != nil || local < 0 || global < 0 {
		return "GenerationMalformed"
	}
	if generation == 0 {
		return ""
	}
	if !hasLocal && !hasGlobal {
		return "GenerationMissing"
	}
	if (hasLocal && local != generation) || (hasGlobal && global != generation) {
		return "GenerationStale"
	}
	return ""
}

func assessmentTime(condition map[string]any, now time.Time, maxAge time.Duration) (*metav1.Time, string) {
	probe, probeErr := conditionTime(condition, "lastProbeTime")
	heartbeat, heartbeatErr := conditionTime(condition, "lastHeartbeatTime")
	if probeErr != nil || heartbeatErr != nil {
		return nil, "AssessmentTimeMalformed"
	}
	if probe != nil && heartbeat != nil && !probe.Equal(heartbeat) {
		return nil, "AssessmentTimeAmbiguous"
	}
	if probe == nil {
		probe = heartbeat
	}
	switch {
	case probe == nil:
		return nil, "AssessmentTimeMissing"
	case probe.After(now):
		return nil, "AssessmentTimeFuture"
	case now.Sub(probe.Time) > maxAge:
		return probe, "AssessmentTimeStale"
	default:
		return probe, ""
	}
}

func verificationTime(condition map[string]any, now time.Time, maxAge time.Duration) (*metav1.Time, string) {
	verified, err := conditionTime(condition, "lastVerifiedTime")
	switch {
	case err != nil:
		return nil, "VerificationTimeMalformed"
	case verified == nil:
		return nil, "VerificationTimeMissing"
	case verified.After(now):
		return nil, "VerificationTimeFuture"
	case now.Sub(verified.Time) > maxAge:
		return verified, "VerificationTimeStale"
	default:
		return verified, ""
	}
}

func conditionTime(condition map[string]any, field string) (*metav1.Time, error) {
	raw, found, err := unstructured.NestedString(condition, field)
	if err != nil || !found {
		return nil, err
	}
	if !timestampPattern.MatchString(raw) {
		return nil, errors.New("expected an RFC 3339 timestamp")
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil || parsed.IsZero() {
		return nil, errors.New("expected a valid nonzero timestamp")
	}
	timestamp := metav1.NewTime(parsed.UTC())
	return &timestamp, nil
}

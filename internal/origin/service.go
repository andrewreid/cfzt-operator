package origin

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
)

const (
	DefaultProtocol = "http"
	ServiceKind     = "Service"
	httpsProtocol   = "https"
)

// FromService fills missing origin fields from a single-port Service.
func FromService(exposure *cfztv1alpha1.CloudflareExposure, svc *corev1.Service) (*cfztv1alpha1.OriginSpec, error) {
	resolved := exposure.Spec.Origin.DeepCopy()
	if resolved == nil {
		resolved = &cfztv1alpha1.OriginSpec{}
	}
	if resolved.Protocol == "" {
		resolved.Protocol = DefaultProtocol
	}
	if resolved.Host == "" {
		resolved.Host = serviceDNSName(svc)
	}
	if resolved.Port == 0 {
		if len(svc.Spec.Ports) != 1 {
			return nil, fmt.Errorf("service %s/%s has %d ports; origin.port is required when a Service has zero or multiple ports", svc.Namespace, svc.Name, len(svc.Spec.Ports))
		}
		resolved.Port = svc.Spec.Ports[0].Port
	}
	return resolved, nil
}

func serviceDNSName(svc *corev1.Service) string {
	return fmt.Sprintf("%s.%s.svc.cluster.local", svc.Name, svc.Namespace)
}

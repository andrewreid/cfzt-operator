package readiness

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
)

const dnsLabel = `[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?`

var (
	apiVersionPattern = regexp.MustCompile(`^` + dnsLabel + `(\.` + dnsLabel + `)*/[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)
	kindPattern       = regexp.MustCompile(`^[A-Z][A-Za-z0-9]{0,62}$`)
	objectNamePattern = regexp.MustCompile(`^` + dnsLabel + `(\.` + dnsLabel + `)*$`)
)

// AllowedResource is an exact namespaced resource administrators trust as a
// source of promotion evidence. The resource must match Kubernetes discovery.
type AllowedResource struct {
	APIVersion string
	Kind       string
	Resource   string
	Namespaces []string
}

func (a AllowedResource) validate() error {
	group, _, _ := strings.Cut(a.APIVersion, "/")
	if !apiVersionPattern.MatchString(a.APIVersion) || len(group) > 253 {
		return errors.New("apiVersion must be a non-core group/version")
	}
	if group == "rbac.authorization.k8s.io" {
		return errors.New("RBAC resources cannot supply readiness gates")
	}
	if !kindPattern.MatchString(a.Kind) {
		return errors.New("kind must be an exact Kubernetes kind")
	}
	if len(validation.IsDNS1123Label(a.Resource)) != 0 {
		return errors.New("resource must be an exact API resource without subresources")
	}
	if len(a.Namespaces) == 0 {
		return errors.New("at least one namespace is required")
	}
	for _, namespace := range a.Namespaces {
		if len(validation.IsDNS1123Label(namespace)) != 0 {
			return errors.New("namespaces must be exact Kubernetes namespace names")
		}
	}
	return nil
}

// AllowedResources implements flag.Value for repeatable
// group/version,Kind,resource,namespace arguments.
type AllowedResources []AllowedResource

func (resources *AllowedResources) Set(value string) error {
	fields := strings.Split(value, ",")
	if len(fields) != 4 {
		return errors.New("expected group/version,Kind,resource,namespace")
	}
	entry := AllowedResource{APIVersion: fields[0], Kind: fields[1], Resource: fields[2], Namespaces: fields[3:]}
	if err := entry.validate(); err != nil {
		return err
	}
	*resources = append(*resources, entry)
	return nil
}

func (resources *AllowedResources) String() string {
	var entries []string
	for _, entry := range *resources {
		for _, namespace := range entry.Namespaces {
			entries = append(entries, strings.Join([]string{entry.APIVersion, entry.Kind, entry.Resource, namespace}, ","))
		}
	}
	return strings.Join(entries, " ")
}

type gateTarget struct {
	gvk       schema.GroupVersionKind
	namespace string
}

func compileAllowlist(resources []AllowedResource) (map[gateTarget]string, error) {
	allowed := make(map[gateTarget]string)
	for i, entry := range resources {
		if err := entry.validate(); err != nil {
			return nil, fmt.Errorf("readiness gate resource %d: %w", i, err)
		}
		gvk := schema.FromAPIVersionAndKind(entry.APIVersion, entry.Kind)
		for _, namespace := range entry.Namespaces {
			key := gateTarget{gvk: gvk, namespace: namespace}
			if previous, exists := allowed[key]; exists && previous != entry.Resource {
				return nil, fmt.Errorf("readiness gate resource %d has conflicting resource names", i)
			}
			allowed[key] = entry.Resource
		}
	}
	return allowed, nil
}

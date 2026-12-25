package controller

import (
	"context"
	"net/netip"
	"slices"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cfztv1alpha1 "github.com/andrewreid/cfzt-operator/api/v1alpha1"
	"github.com/andrewreid/cfzt-operator/internal/health"
	"github.com/andrewreid/cfzt-operator/internal/naming"
	"github.com/andrewreid/cfzt-operator/internal/workload"
)

const (
	healthConnectorWorkers   = 8
	healthConnectorBatches   = 4
	healthReadTimeout        = 5 * time.Second
	healthTransportAllowance = 5 * time.Second

	healthTunnelUnavailable    = "TunnelUnavailable"
	healthOriginUnavailable    = "OriginUnavailable"
	healthWaitingForRoute      = "WaitingForRoute"
	healthConnectorUnavailable = "ConnectorUnavailable"
	healthProbeUnavailable     = "ProbeUnavailable"
)

type connectorTarget struct {
	uid         types.UID
	ip          string
	containerID string
}

type healthInputs struct {
	observation   healthObservation
	request       health.Request
	tunnelUID     types.UID
	daemonSetUID  types.UID
	secretUID     types.UID
	credentials   map[string][]byte
	sourceOwners  []metav1.OwnerReference
	probeChecksum string
	targets       []connectorTarget
}

func (r *HealthReconciler) observeHealth(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, check cfztv1alpha1.HealthCheckSpec, inputs healthInputs) healthObservation {
	if inputs.observation.UnknownReason != "" {
		return inputs.observation
	}
	started := time.Now()
	results := r.collectConnectorHealth(ctx, inputs, inputs.request.Check.Timeout.Duration)
	duration := time.Since(started)
	// Source objects, routes, credentials and pods can change during a probe.
	// Only use responses that still apply to the current route and connectors.
	current := r.readHealthInputs(ctx, exposure, check, r.reader())
	obs := current.observation
	obs.Now = inputs.observation.Now
	obs.Duration = duration
	// A changed route gets its own first round as soon as it is accepted.
	obs.Attempted = obs.RouteHash == inputs.observation.RouteHash
	if obs.UnknownReason != "" {
		return obs
	}
	if !inputs.sameRouteAndCredentials(current) {
		obs.UnknownReason = healthProbeUnavailable
		return obs
	}
	addCurrentConnectorResults(&obs, current.targets, results)
	return obs
}

func addCurrentConnectorResults(obs *healthObservation, targets []connectorTarget, results map[connectorTarget]health.Result) {
	obs.Results = make([]health.Result, 0, len(results))
	for _, target := range targets {
		if result, ok := results[target]; ok {
			obs.Results = append(obs.Results, result)
		}
	}
	if len(obs.Results) == 0 {
		obs.UnknownReason = healthProbeUnavailable
	}
}

func (i healthInputs) sameRouteAndCredentials(current healthInputs) bool {
	return i.observation.RouteHash == current.observation.RouteHash &&
		i.tunnelUID == current.tunnelUID && i.daemonSetUID == current.daemonSetUID &&
		i.secretUID == current.secretUID && i.probeChecksum == current.probeChecksum &&
		equality.Semantic.DeepEqual(i.sourceOwners, current.sourceOwners) &&
		equality.Semantic.DeepEqual(i.credentials, current.credentials)
}

func (r *HealthReconciler) readHealthInputs(ctx context.Context, exposure *cfztv1alpha1.CloudflareExposure, check cfztv1alpha1.HealthCheckSpec, connectorReader client.Reader) healthInputs {
	ctx, cancel := context.WithTimeout(ctx, healthReadTimeout)
	defer cancel()
	reader := r.reader()
	var inputs healthInputs
	obs := &inputs.observation
	var tunnel cfztv1alpha1.CloudflareTunnel
	if err := reader.Get(ctx, client.ObjectKey{Name: exposure.Spec.TunnelRef.Name}, &tunnel); err != nil || !tunnel.DeletionTimestamp.IsZero() {
		obs.UnknownReason = healthTunnelUnavailable
		return inputs
	}

	inputs.tunnelUID = tunnel.UID
	obs.DNSManaged = tunnel.Spec.Dns.Manage
	inputs.request, obs.RouteHash, inputs.sourceOwners, obs.UnknownReason = healthRequestForRoute(ctx, reader, r.GatewayAPI, exposure, &tunnel, check)
	inputs.readConnectorHealth(ctx, reader, connectorReader, &tunnel, geographicHealthConfigured(exposure))
	return inputs
}

func (inputs *healthInputs) readConnectorHealth(ctx context.Context, reader, connectorReader client.Reader, tunnel *cfztv1alpha1.CloudflareTunnel, geographic bool) {
	obs := &inputs.observation
	inputs.readConnectorTargets(ctx, connectorReader, tunnel, geographic)
	if obs.UnknownReason != "" {
		return
	}
	if len(inputs.targets) == 0 {
		obs.UnknownReason = healthConnectorUnavailable
		if geographic && obs.ConnectorsKnown && !obs.TunnelReady {
			obs.ConnectorsDown = true
			obs.Attempted = true
		}
		return
	}
	var secret corev1.Secret
	key := client.ObjectKey{Namespace: tunnel.Spec.Cloudflared.Namespace, Name: probeSecretName(tunnel.Name)}
	if err := reader.Get(ctx, key, &secret); err != nil || !isTunnelWorkloadOwned(&secret, tunnel) || !secret.DeletionTimestamp.IsZero() {
		obs.UnknownReason = healthProbeUnavailable
		return
	}
	inputs.secretUID = secret.UID
	inputs.credentials = secret.Data
}

func healthRequestForRoute(ctx context.Context, reader client.Reader, available GatewayAPIAvailability, exposure *cfztv1alpha1.CloudflareExposure, tunnel *cfztv1alpha1.CloudflareTunnel, check cfztv1alpha1.HealthCheckSpec) (health.Request, string, []metav1.OwnerReference, string) {
	resolved, sourceHash, err := currentExposureOrigin(ctx, reader, available, exposure)
	if err != nil {
		return health.Request{}, "", nil, healthOriginUnavailable
	}
	caHash, _, err := resolveExposureCA(ctx, reader, resolved)
	if err != nil {
		return health.Request{}, "", nil, healthOriginUnavailable
	}
	hash, err := exposureRouteHash(resolved, sourceHash, caHash)
	if err != nil {
		return health.Request{}, "", nil, healthOriginUnavailable
	}
	if tunnel.Status.TunnelId == "" || tunnel.Status.IngressDocHash == "" || tunnel.Status.PendingIngressDocHash != "" || routeHashForExposure(tunnel, exposure) != hash {
		return health.Request{}, "", nil, healthWaitingForRoute
	}
	if profiledExposure(exposure) {
		if resolved.Spec.HealthCheck == nil {
			return health.Request{}, "", nil, healthOriginUnavailable
		}
		check = resolved.Spec.HealthCheck.Effective()
	}
	request := health.Request{
		Origin: *resolved.Spec.Origin, Hostname: resolved.Spec.Hostname, CAHash: caHash, Check: check,
	}
	return request, hash, resolved.OwnerReferences, ""
}

func (i *healthInputs) readConnectorTargets(ctx context.Context, reader client.Reader, tunnel *cfztv1alpha1.CloudflareTunnel, geographic bool) {
	var ds appsv1.DaemonSet
	key := client.ObjectKey{Namespace: tunnel.Spec.Cloudflared.Namespace, Name: naming.DaemonSetName(tunnel.Name)}
	if err := reader.Get(ctx, key, &ds); err != nil || !isTunnelWorkloadOwned(&ds, tunnel) || !ds.DeletionTimestamp.IsZero() {
		return
	}
	selector, err := metav1.LabelSelectorAsSelector(ds.Spec.Selector)
	if err != nil {
		return
	}
	var pods corev1.PodList
	if err := reader.List(ctx, &pods, client.InNamespace(ds.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return
	}
	i.daemonSetUID = ds.UID
	i.probeChecksum = ds.Spec.Template.Annotations[workload.ProbeChecksumAnnotation]
	i.targets, i.observation.ReadyConnectors = readyConnectorTargets(&ds, pods.Items, geographic)
	i.observation.ConnectorsKnown = true
	i.observation.TunnelReady = i.observation.ReadyConnectors > 0 && tunnel.Status.TunnelId != ""
}

func readyConnectorTargets(ds *appsv1.DaemonSet, pods []corev1.Pod, geographic bool) ([]connectorTarget, int32) {
	var ready int32
	ipCounts := make(map[string]int, len(pods))
	targets := make([]connectorTarget, 0, len(pods))
	for _, pod := range pods {
		if !isDaemonSetConnector(&pod, ds) || !pod.DeletionTimestamp.IsZero() {
			continue
		}
		if !isTunnelCAPodReady(&pod) {
			// Count a serving connector without a ready probe as missing evidence.
			if geographic && slices.ContainsFunc(pod.Status.ContainerStatuses, func(status corev1.ContainerStatus) bool {
				return status.Name == workload.CloudflaredContainerName && status.Ready
			}) {
				ready++
			}
			continue
		}
		// A ready pod can still lack the sidecar or IP during rollout. Count
		// it so the responding pods do not stand in for its missing evidence.
		ready++
		addr, err := netip.ParseAddr(pod.Status.PodIP)
		if err != nil {
			continue
		}
		ip := addr.Unmap().String()
		ipCounts[ip]++
		if hasCurrentProbe(&pod, ds) {
			targets = append(targets, connectorTarget{uid: pod.UID, ip: ip, containerID: probeContainerID(&pod)})
		}
	}
	// Shared IPs cannot provide independent evidence for each pod.
	targets = slices.DeleteFunc(targets, func(target connectorTarget) bool { return ipCounts[target.ip] != 1 })
	return targets, ready
}

func isDaemonSetConnector(pod *corev1.Pod, ds *appsv1.DaemonSet) bool {
	owner := metav1.GetControllerOfNoCopy(pod)
	return owner != nil && owner.APIVersion == appsv1.SchemeGroupVersion.String() && owner.Kind == "DaemonSet" && owner.Name == ds.Name && owner.UID == ds.UID
}

func hasCurrentProbe(pod *corev1.Pod, ds *appsv1.DaemonSet) bool {
	template := ds.Spec.Template
	checksum := template.Annotations[workload.ProbeChecksumAnnotation]
	if checksum == "" || pod.Annotations[workload.ProbeChecksumAnnotation] != checksum ||
		pod.Annotations[workload.TokenChecksumAnnotation] != template.Annotations[workload.TokenChecksumAnnotation] ||
		pod.Spec.HostNetwork != template.Spec.HostNetwork {
		return false
	}
	for _, expected := range template.Spec.Containers {
		if expected.Name == workload.ProbeContainerName {
			return slices.ContainsFunc(pod.Spec.Containers, func(c corev1.Container) bool {
				return c.Name == expected.Name && c.Image == expected.Image && slices.Equal(c.Args, expected.Args)
			})
		}
	}
	return false
}

func probeContainerID(pod *corev1.Pod) string {
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == workload.ProbeContainerName {
			return status.ContainerID
		}
	}
	return ""
}

func (r *HealthReconciler) collectConnectorHealth(ctx context.Context, inputs healthInputs, timeout time.Duration) map[connectorTarget]health.Result {
	perConnector := timeout + healthTransportAllowance
	ctx, cancel := context.WithTimeout(ctx, connectorHealthRoundBudget(len(inputs.targets), inputs.request.Check.Interval.Duration, timeout))
	defer cancel()
	query := r.Query
	if query == nil {
		query = health.Query
	}
	jobs := make(chan connectorTarget, len(inputs.targets))
	for _, target := range inputs.targets {
		jobs <- target
	}
	close(jobs)

	var workers sync.WaitGroup
	var lock sync.Mutex
	results := make(map[connectorTarget]health.Result, len(inputs.targets))
	for range min(healthConnectorWorkers, len(inputs.targets)) {
		workers.Go(func() {
			for target := range jobs {
				if ctx.Err() != nil {
					return
				}
				probeCtx, cancel := context.WithTimeout(ctx, perConnector)
				result, err := query(probeCtx, target.ip, inputs.credentials, inputs.request)
				complete := err == nil && probeCtx.Err() == nil
				cancel()
				if complete {
					lock.Lock()
					results[target] = result
					lock.Unlock()
				}
			}
		})
	}
	workers.Wait()
	return results
}

func connectorHealthRoundBudget(targets int, interval, timeout time.Duration) time.Duration {
	perConnector := timeout + healthTransportAllowance
	batches := min(healthConnectorBatches, (targets+healthConnectorWorkers-1)/healthConnectorWorkers)
	freshness := 2*interval + timeout
	return min(time.Duration(batches)*perConnector, max(perConnector, freshness-healthReadTimeout))
}

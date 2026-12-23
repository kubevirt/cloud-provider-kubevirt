package provider

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/record"
	cloudprovider "k8s.io/cloud-provider"
	"k8s.io/cloud-provider/api"
	servicehelpers "k8s.io/cloud-provider/service/helpers"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// Default interval between polling the service after creation
	defaultLoadBalancerCreatePollInterval = 5 * time.Second

	// Default timeout between polling the service after creation
	defaultLoadBalancerCreatePollTimeout = 5 * time.Minute

	TenantServiceNameLabelKey      = "cluster.x-k8s.io/tenant-service-name"
	TenantServiceNamespaceLabelKey = "cluster.x-k8s.io/tenant-service-namespace"
	TenantClusterNameLabelKey      = "cluster.x-k8s.io/cluster-name"
	TenantNodeRoleLabelKey         = "cluster.x-k8s.io/role"

	// This infra-only annotation records keys owned by the mirroring provider.
	tenantAnnotationKeys = "cloud-provider.kubevirt.io/tenant-annotation-keys"
	// annotationOwnershipLabel marks tenantAnnotationKeys as written by this provider.
	// Older builds copied every tenant annotation onto the infra Service, so the record
	// alone may come from the tenant; they never let tenants set infra labels.
	annotationOwnershipLabel      = "cloud-provider.kubevirt.io/annotation-ownership"
	annotationOwnershipLabelValue = "v1"

	// TenantServiceUIDLabelKey binds an infra Service to the UID of the tenant
	// Service it was created for. Together with TenantClusterNameLabelKey it is
	// the ownership record checked before an infra Service is reused or deleted.
	TenantServiceUIDLabelKey = "cloud-provider.kubevirt.io/tenant-service-uid"

	// NamingStrategyLegacy selects the UID-based names of cloudprovider.DefaultLoadBalancerName (default).
	NamingStrategyLegacy = "legacy"
	// NamingStrategySemantic selects names derived from cluster, namespace and service name.
	NamingStrategySemantic = "semantic"

	// maxServiceNameLength is the maximum length for a Kubernetes service name
	maxServiceNameLength = 63
)

var (
	nonDNSCharsRegexp        = regexp.MustCompile(`[^a-z0-9-]`)
	consecutiveHyphensRegexp = regexp.MustCompile(`-+`)
)

type loadbalancer struct {
	namespace   string
	client      client.Client
	config      LoadBalancerConfig
	infraLabels map[string]string
	recorder    record.EventRecorder
}

// GetLoadBalancer returns whether the specified load balancer exists, and
// if so, what its status is.
// Implementations must treat the *v1.Service parameter as read-only and not modify it.
// Parameter 'clusterName' is the name of the cluster as presented to kube-controller-manager
func (lb *loadbalancer) GetLoadBalancer(ctx context.Context, clusterName string, service *corev1.Service) (status *corev1.LoadBalancerStatus, exists bool, err error) {
	lbService, _, err := lb.findLoadBalancerService(ctx, clusterName, service)
	if err != nil {
		klog.Errorf("Failed to get LoadBalancer service: %v", err)
		return nil, false, err
	}
	if lbService == nil {
		return nil, false, nil
	}

	status = &lbService.Status.LoadBalancer
	return status, true, nil
}

// GetLoadBalancerName returns the preferred name for a new infrastructure load balancer service:
// "<cluster>-<namespace>-<name>" when NamingStrategy is "semantic", otherwise the legacy
// UID-based name. An existing load balancer keeps its name: see findLoadBalancerService.
func (lb *loadbalancer) GetLoadBalancerName(ctx context.Context, clusterName string, service *corev1.Service) string {
	if lb.config.NamingStrategy != NamingStrategySemantic {
		return cloudprovider.DefaultLoadBalancerName(service)
	}
	return semanticLoadBalancerName(clusterName, service)
}

// semanticLoadBalancerName creates a deterministic, human-readable name from the
// cluster name, service namespace, and service name. The result is a valid Service
// name (a DNS-1035 label); if it exceeds 63 characters it is truncated and given a
// hash suffix.
func semanticLoadBalancerName(clusterName string, service *corev1.Service) string {
	raw := clusterName + "-" + service.Namespace + "-" + service.Name
	name := sanitizeDNSName(raw)
	if name == "" || name[0] < 'a' || name[0] > 'z' {
		name = strings.TrimRight("lb-"+name, "-")
	}
	if len(name) <= maxServiceNameLength {
		return name
	}
	return withHashSuffix(name, raw)
}

// fallbackLoadBalancerName is used when the semantic name belongs to another
// Service. Its hash separates tenant Services whose semantic names collide
// (e.g. "a-b"/"x" and "a"/"b-x").
func fallbackLoadBalancerName(clusterName string, service *corev1.Service) string {
	return withHashSuffix(semanticLoadBalancerName(clusterName, service),
		clusterName+"/"+service.Namespace+"/"+service.Name)
}

// withHashSuffix appends a short hash of input to name, truncating name to fit.
func withHashSuffix(name, input string) string {
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(input)))[:8]
	if limit := maxServiceNameLength - len(hash) - 1; len(name) > limit {
		name = strings.TrimRight(name[:limit], "-")
	}
	return name + "-" + hash
}

// sanitizeDNSName converts a string to lower-case alphanumerics and single hyphens.
func sanitizeDNSName(name string) string {
	name = strings.ToLower(name)
	name = nonDNSCharsRegexp.ReplaceAllString(name, "-")
	name = consecutiveHyphensRegexp.ReplaceAllString(name, "-")
	name = strings.Trim(name, "-")
	return name
}

// loadBalancerNames returns every name an infra Service of the tenant service can
// have, the one preferred by the current naming strategy first. All of them derive
// from immutable fields of the tenant service, so a load balancer is found by name
// after the strategy changes.
func (lb *loadbalancer) loadBalancerNames(clusterName string, service *corev1.Service) []string {
	semantic := semanticLoadBalancerName(clusterName, service)
	fallback := fallbackLoadBalancerName(clusterName, service)
	legacy := cloudprovider.DefaultLoadBalancerName(service)
	if lb.config.NamingStrategy == NamingStrategySemantic {
		return []string{semantic, fallback, legacy}
	}
	return []string{legacy, semantic, fallback}
}

// ownsInfraService reports whether infra belongs to the tenant service in clusterName.
//
// The legacy name derives from the tenant Service UID, so it identifies the owner
// by itself unless the UID label contradicts it. Infra Services from before that
// label existed are recognized this way.
//
// Semantic names can be shared by different tenant Services, so there both the
// cluster and the UID label must match. Matching namespace and name labels are not
// enough: they do not distinguish a leftover of a deleted tenant Service from a live
// Service of another tenant cluster using the same cluster name.
func ownsInfraService(infra *corev1.Service, clusterName string, service *corev1.Service) bool {
	if service.UID == "" {
		return false
	}
	uid, labelled := infra.Labels[TenantServiceUIDLabelKey]
	if infra.Name == cloudprovider.DefaultLoadBalancerName(service) {
		return !labelled || uid == string(service.UID)
	}
	return infra.Labels[TenantClusterNameLabelKey] == clusterName && uid == string(service.UID)
}

// findLoadBalancerService returns the infra Service that belongs to the tenant
// service, or nil. In that case held contains the infra Services of other owners
// found at the names the tenant service could use.
func (lb *loadbalancer) findLoadBalancerService(ctx context.Context, clusterName string, service *corev1.Service) (owned *corev1.Service, held map[string]*corev1.Service, err error) {
	held = map[string]*corev1.Service{}
	for _, name := range lb.loadBalancerNames(clusterName, service) {
		infra, err := lb.getLoadBalancerService(ctx, name)
		if err != nil {
			return nil, nil, err
		}
		if infra == nil {
			continue
		}
		if ownsInfraService(infra, clusterName, service) {
			return infra, nil, nil
		}
		held[name] = infra
	}
	return nil, held, nil
}

// newLoadBalancerName picks the name for a new infra Service: the first one not
// held by another Service. If the holder is a predecessor of the tenant service that
// is being deleted, its name is waited for, so that a recreated tenant Service gets
// its predictable name back.
func (lb *loadbalancer) newLoadBalancerName(clusterName string, service *corev1.Service, held map[string]*corev1.Service) (string, error) {
	names := lb.loadBalancerNames(clusterName, service)
	if lb.config.NamingStrategy != NamingStrategySemantic {
		names = names[:1]
	}
	for _, name := range names {
		holder := held[name]
		if holder == nil {
			if name != names[0] {
				klog.Warningf("Infra Service %s/%s does not belong to tenant Service %s/%s (UID %s) of cluster %s; using name %s",
					lb.namespace, names[0], service.Namespace, service.Name, service.UID, clusterName, name)
				if lb.recorder != nil {
					lb.recorder.Eventf(service, corev1.EventTypeWarning, "LoadBalancerNameConflict",
						"infrastructure Service name %q is held by another Service or left over from a previous one; using %q", names[0], name)
				}
			}
			return name, nil
		}
		isPredecessor := holder.Labels[TenantClusterNameLabelKey] == clusterName &&
			holder.Labels[TenantServiceNamespaceLabelKey] == service.Namespace &&
			holder.Labels[TenantServiceNameLabelKey] == service.Name
		if isPredecessor && holder.DeletionTimestamp != nil {
			return "", waitForDeletion(holder)
		}
	}
	return "", fmt.Errorf("infrastructure Service name %q belongs to another Service", names[0])
}

// waitForDeletion returns an error that makes the service controller retry once
// infra may be gone.
func waitForDeletion(infra *corev1.Service) error {
	return api.NewRetryError(fmt.Sprintf("infrastructure Service %q is still being deleted", infra.Name), defaultLoadBalancerCreatePollInterval)
}

// EnsureLoadBalancer creates a new load balancer 'name', or updates the existing one. Returns the status of the balancer
// Implementations must treat the *v1.Service and *v1.Node
// parameters as read-only and not modify them.
// Parameter 'clusterName' is the name of the cluster as presented to kube-controller-manager
func (lb *loadbalancer) EnsureLoadBalancer(ctx context.Context, clusterName string, service *corev1.Service, nodes []*corev1.Node) (*corev1.LoadBalancerStatus, error) {
	lbService, held, err := lb.findLoadBalancerService(ctx, clusterName, service)
	if err != nil {
		klog.Errorf("Failed to get LoadBalancer service: %v", err)
		return nil, err
	}

	ports := lb.createLoadBalancerServicePorts(service)
	// LoadBalancer already exists, reconcile the mirrored fields if changed
	if lbService != nil {
		if lbService.DeletionTimestamp != nil {
			return nil, waitForDeletion(lbService)
		}
		return &lbService.Status.LoadBalancer, lb.reconcileLoadBalancerService(ctx, service, lbService, ports)
	}

	lbName, err := lb.newLoadBalancerName(clusterName, service, held)
	if err != nil {
		klog.Errorf("Failed to create LoadBalancer service: %v", err)
		return nil, err
	}

	vmiLabels := map[string]string{
		TenantNodeRoleLabelKey:    "worker",
		TenantClusterNameLabelKey: clusterName,
	}

	lbLabels := make(map[string]string, len(lb.infraLabels)+4)
	for key, val := range lb.infraLabels {
		lbLabels[key] = val
	}
	// Ownership labels are set last so infraLabels cannot override them:
	// ownsInfraService relies on them to recognize this Service again.
	lbLabels[TenantServiceNameLabelKey] = service.Name
	lbLabels[TenantServiceNamespaceLabelKey] = service.Namespace
	lbLabels[TenantClusterNameLabelKey] = clusterName
	lbLabels[TenantServiceUIDLabelKey] = string(service.UID)

	lbService, err = lb.createLoadBalancerService(ctx, lbName, service, vmiLabels, lbLabels, ports)
	if err != nil {
		klog.Errorf("Failed to create LoadBalancer service: %v", err)
		return nil, err
	}

	err = wait.PollWithContext(ctx, lb.getLoadBalancerCreatePollInterval(), lb.getLoadBalancerCreatePollTimeout(), func(ctx context.Context) (bool, error) {
		if len(lbService.Status.LoadBalancer.Ingress) != 0 {
			return true, nil
		}
		var service *corev1.Service
		service, err = lb.getLoadBalancerService(ctx, lbName)
		if err != nil {
			klog.Errorf("Failed to get LoadBalancer service: %v", err)
			return false, err
		}
		// The name may have been reused by another owner in the meantime.
		if service != nil && service.UID != lbService.UID {
			return false, fmt.Errorf("infrastructure Service %q was replaced while waiting for its address", lbName)
		}
		if service != nil && len(service.Status.LoadBalancer.Ingress) > 0 {
			lbService = service
			return true, nil
		}
		return false, nil
	})
	if err != nil {
		klog.Errorf("Failed to poll LoadBalancer service: %v", err)
		return nil, err
	}

	return &lbService.Status.LoadBalancer, nil
}

// UpdateLoadBalancer handles node changes. Backend selection does not use this
// node list, and its Service snapshot can predate a completed EnsureLoadBalancer.
func (lb *loadbalancer) UpdateLoadBalancer(context.Context, string, *corev1.Service, []*corev1.Node) error {
	return nil
}

// reconcileLoadBalancerService updates an existing infra Service so that its
// ports, external traffic policy (when backend ownership is unchanged),
// and the security-relevant mirrored fields (allowlisted annotations,
// loadBalancerSourceRanges, loadBalancerIP) match what the
// tenant Service is currently allowed to request. It also strips fields that
// must never be present (externalIPs), which cleans up infra Services created by
// older builds that copied tenant fields verbatim.
func (lb *loadbalancer) reconcileLoadBalancerService(ctx context.Context, service, lbService *corev1.Service, ports []corev1.ServicePort) error {
	lb.warnIgnoredFields(service)
	desiredSourceRanges, rangeErr := tenantLoadBalancerSourceRanges(service)
	trusted := lbService.Labels[annotationOwnershipLabel] == annotationOwnershipLabelValue
	desiredAnnotations := lb.reconcileAnnotations(service, lbService.Annotations, trusted, rangeErr != nil)
	changed := false

	if !trusted {
		if lbService.Labels == nil {
			lbService.Labels = map[string]string{}
		}
		lbService.Labels[annotationOwnershipLabel] = annotationOwnershipLabelValue
		changed = true
	}
	// Record the tenant UID on infra Services created before the label existed.
	// The cluster label and the selector are left as created, also after a
	// cluster rename: they describe which VMs back the balancer.
	if lbService.Labels[TenantServiceUIDLabelKey] != string(service.UID) {
		lbService.Labels[TenantServiceUIDLabelKey] = string(service.UID)
		changed = true
	}

	// NodePorts belong to the infra Service. Preserve API-allocated values for
	// retained ports rather than resetting them on every reconciliation.
	for i := range ports {
		for _, existing := range lbService.Spec.Ports {
			if ports[i].Name == existing.Name && ports[i].Protocol == existing.Protocol {
				ports[i].NodePort = existing.NodePort
				break
			}
		}
	}
	if rangeErr == nil && !equality.Semantic.DeepEqual(ports, lbService.Spec.Ports) {
		lbService.Spec.Ports = ports
		changed = true
	}

	// The provider's EndpointSlice controller needs a selector handoff when
	// switching policies, unless the mirror stays selectorless. Leave that
	// handoff to a separate change. HyperShift keeps its mirrors selectorless
	// and manages their EndpointSlices independently.
	selectorless := lb.config.Selectorless != nil && *lb.config.Selectorless
	usesProviderEndpointSlices := lb.config.EnableEPSController != nil && *lb.config.EnableEPSController
	if rangeErr == nil && (selectorless || !usesProviderEndpointSlices) &&
		service.Spec.ExternalTrafficPolicy != lbService.Spec.ExternalTrafficPolicy {
		lbService.Spec.ExternalTrafficPolicy = service.Spec.ExternalTrafficPolicy
		if lbService.Spec.ExternalTrafficPolicy == corev1.ServiceExternalTrafficPolicyCluster {
			lbService.Spec.HealthCheckNodePort = 0
		}
		changed = true
	}

	if !equality.Semantic.DeepEqual(desiredAnnotations, lbService.Annotations) {
		lbService.Annotations = desiredAnnotations
		changed = true
	}

	if rangeErr == nil && !equality.Semantic.DeepEqual(desiredSourceRanges, lbService.Spec.LoadBalancerSourceRanges) {
		lbService.Spec.LoadBalancerSourceRanges = desiredSourceRanges
		changed = true
	}

	desiredLoadBalancerIP := ""
	if service.Spec.LoadBalancerIP != "" && lb.config.AllowTenantLoadBalancerIP != nil && *lb.config.AllowTenantLoadBalancerIP {
		desiredLoadBalancerIP = service.Spec.LoadBalancerIP
		if rangeErr != nil {
			desiredLoadBalancerIP = lbService.Spec.LoadBalancerIP
		}
	}
	if desiredLoadBalancerIP != lbService.Spec.LoadBalancerIP {
		lbService.Spec.LoadBalancerIP = desiredLoadBalancerIP
		changed = true
	}

	// externalIPs are never propagated; drop any that a previous build copied.
	if len(lbService.Spec.ExternalIPs) > 0 {
		lbService.Spec.ExternalIPs = nil
		changed = true
	}

	if !changed {
		return rangeErr
	}
	if err := lb.client.Update(ctx, lbService); err != nil {
		klog.Errorf("Failed to update LoadBalancer service: %v", err)
		return err
	}
	return rangeErr
}

// EnsureLoadBalancerDeleted deletes the specified load balancer if it
// exists, returning nil if the load balancer specified either didn't exist or
// was successfully deleted.
// This construction is useful because many cloud providers' load balancers
// have multiple underlying components, meaning a Get could say that the LB
// doesn't exist even if some part of it is still laying around.
// Implementations must treat the *v1.Service parameter as read-only and not modify it.
// Parameter 'clusterName' is the name of the cluster as presented to kube-controller-manager
func (lb *loadbalancer) EnsureLoadBalancerDeleted(ctx context.Context, clusterName string, service *corev1.Service) error {
	// Check every possible name, so that no infra Service outlives the finalizer.
	for _, name := range lb.loadBalancerNames(clusterName, service) {
		lbService, err := lb.getLoadBalancerService(ctx, name)
		if err != nil {
			klog.Errorf("Failed to get LoadBalancer service: %v", err)
			return err
		}
		if lbService == nil || !ownsInfraService(lbService, clusterName, service) {
			continue
		}
		// The name may be reused by another owner after the check above.
		if err := lb.client.Delete(ctx, lbService, client.Preconditions{UID: &lbService.UID}); err != nil && !errors.IsNotFound(err) {
			klog.Errorf("Failed to delete LoadBalancer service: %v", err)
			return err
		}
	}
	return nil
}

func (lb *loadbalancer) getLoadBalancerService(ctx context.Context, lbName string) (*corev1.Service, error) {
	var service corev1.Service
	if err := lb.client.Get(ctx, client.ObjectKey{Name: lbName, Namespace: lb.namespace}, &service); err != nil {
		if errors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &service, nil
}

func (lb *loadbalancer) createLoadBalancerService(ctx context.Context, lbName string, service *corev1.Service, vmiLabels map[string]string, lbLabels map[string]string, ports []corev1.ServicePort) (*corev1.Service, error) {
	lb.warnIgnoredFields(service)
	sourceRanges, err := tenantLoadBalancerSourceRanges(service)
	if err != nil {
		return nil, err
	}
	annotations := lb.reconcileAnnotations(service, nil, false, false)
	labels := make(map[string]string, len(lbLabels)+1)
	for key, value := range lbLabels {
		labels[key] = value
	}
	labels[annotationOwnershipLabel] = annotationOwnershipLabelValue
	lbService := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:        lbName,
			Namespace:   lb.namespace,
			Annotations: annotations,
			Labels:      labels,
		},
		Spec: corev1.ServiceSpec{
			Ports:                    ports,
			Type:                     corev1.ServiceTypeLoadBalancer,
			ExternalTrafficPolicy:    service.Spec.ExternalTrafficPolicy,
			LoadBalancerSourceRanges: sourceRanges,
		},
	}
	// Give controller privilege above selectorless
	if lb.config.EnableEPSController != nil && *lb.config.EnableEPSController && service.Spec.ExternalTrafficPolicy == corev1.ServiceExternalTrafficPolicyTypeLocal {
		lbService.Spec.Selector = nil
	} else if lb.config.Selectorless != nil && *lb.config.Selectorless {
		lbService.Spec.Selector = nil
	} else {
		lbService.Spec.Selector = vmiLabels
	}

	if lb.config.AllowTenantLoadBalancerIP != nil && *lb.config.AllowTenantLoadBalancerIP {
		lbService.Spec.LoadBalancerIP = service.Spec.LoadBalancerIP
	}

	if err := lb.client.Create(ctx, lbService); err != nil {
		klog.Errorf("Failed to create LB %s: %v", lbName, err)
		return nil, err
	}
	return lbService, nil
}

// allowedAnnotations returns the subset of the tenant Service's annotations that
// the infra operator has explicitly allowlisted via LoadBalancerConfig.
// Ownership metadata, kubectl's saved configuration and the legacy source-range
// annotation are excluded even if allowlisted. Source ranges are handled as a
// validated field, not passed through as an annotation.
func (lb *loadbalancer) allowedAnnotations(service *corev1.Service) map[string]string {
	if len(lb.config.AllowedAnnotations) == 0 || len(service.Annotations) == 0 {
		return nil
	}
	var annotations map[string]string
	for _, key := range lb.config.AllowedAnnotations {
		if key == tenantAnnotationKeys || key == corev1.LastAppliedConfigAnnotation || key == corev1.AnnotationLoadBalancerSourceRangesKey {
			continue
		}
		val, ok := service.Annotations[key]
		if !ok {
			continue
		}
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[key] = val
	}
	return annotations
}

// reconcileAnnotations preserves infra-owned annotations and replaces only keys
// previously managed by this provider. The ownership record is only trusted when
// the infra Service carries annotationOwnershipLabel; otherwise (legacy Services,
// where the record may have been copied from the tenant) only keys still matching
// the current tenant value can be identified for cleanup. It never fails, so the
// annotation bookkeeping cannot block the rest of the reconciliation.
func (lb *loadbalancer) reconcileAnnotations(service *corev1.Service, existing map[string]string, trusted, cleanupOnly bool) map[string]string {
	result := make(map[string]string, len(existing)+1)
	for key, value := range existing {
		result[key] = value
	}
	var keys []string
	if raw, tracked := existing[tenantAnnotationKeys]; trusted && tracked {
		if err := json.Unmarshal([]byte(raw), &keys); err != nil {
			klog.Errorf("Ignoring invalid infra annotation %s: %v", tenantAnnotationKeys, err)
			trusted = false
		}
	} else {
		trusted = false
	}
	if !trusted {
		keys = nil
		for key, value := range service.Annotations {
			if current, present := result[key]; present && current == value {
				keys = append(keys, key)
			}
		}
	}
	owned := []string{}
	allowed := lb.allowedAnnotations(service)
	for _, key := range keys {
		// Preserve legacy source restrictions and keep only existing grants.
		_, stillAllowed := allowed[key]
		_, exists := result[key]
		if cleanupOnly && exists && (stillAllowed || key == corev1.AnnotationLoadBalancerSourceRangesKey) {
			owned = append(owned, key)
			continue
		}
		delete(result, key)
	}
	if !cleanupOnly {
		for key, value := range allowed {
			result[key] = value
			owned = append(owned, key)
		}
	}
	sort.Strings(owned)
	encoded, _ := json.Marshal(owned) // marshalling []string cannot fail
	result[tenantAnnotationKeys] = string(encoded)
	return result
}

func (lb *loadbalancer) warnIgnoredFields(service *corev1.Service) {
	if lb.recorder == nil {
		return
	}
	if len(service.Spec.ExternalIPs) > 0 {
		lb.recorder.Event(service, corev1.EventTypeWarning, "ExternalIPsIgnored", "spec.externalIPs is not propagated to the infrastructure Service")
	}
	if service.Spec.LoadBalancerIP != "" && (lb.config.AllowTenantLoadBalancerIP == nil || !*lb.config.AllowTenantLoadBalancerIP) {
		lb.recorder.Event(service, corev1.EventTypeWarning, "LoadBalancerIPIgnored", "spec.loadBalancerIP is not propagated: tenant-requested infrastructure addresses are disabled by the infrastructure operator")
	}
}

// tenantLoadBalancerSourceRanges returns the tenant Service's requested source
// ranges, reading spec.loadBalancerSourceRanges and falling back to the legacy
// annotation. Returns nil when none are requested.
func tenantLoadBalancerSourceRanges(service *corev1.Service) ([]string, error) {
	// Preserve absence instead of introducing the helper's IPv4 allow-all default.
	if len(service.Spec.LoadBalancerSourceRanges) == 0 && strings.TrimSpace(service.Annotations[corev1.AnnotationLoadBalancerSourceRangesKey]) == "" {
		return nil, nil
	}
	ranges, err := servicehelpers.GetLoadBalancerSourceRanges(service)
	if err != nil {
		return nil, err
	}
	result := ranges.StringSlice()
	sort.Strings(result)
	return result, nil
}

func (lb *loadbalancer) createLoadBalancerServicePorts(service *corev1.Service) []corev1.ServicePort {
	ports := make([]corev1.ServicePort, len(service.Spec.Ports))
	for i, port := range service.Spec.Ports {
		ports[i].Name = port.Name
		ports[i].Protocol = port.Protocol
		ports[i].Port = port.Port
		ports[i].TargetPort = intstr.IntOrString{
			Type:   intstr.Int,
			IntVal: port.NodePort,
		}
	}
	return ports
}

func (lb *loadbalancer) getLoadBalancerCreatePollInterval() time.Duration {
	return convertLoadBalancerCreatePollConfig(lb.config.CreationPollInterval, defaultLoadBalancerCreatePollInterval, "interval")
}

func (lb *loadbalancer) getLoadBalancerCreatePollTimeout() time.Duration {
	return convertLoadBalancerCreatePollConfig(lb.config.CreationPollTimeout, defaultLoadBalancerCreatePollTimeout, "timeout")
}

func convertLoadBalancerCreatePollConfig(configValue *int, defaultValue time.Duration, name string) time.Duration {
	if configValue == nil {
		klog.Infof("Setting creation poll %s to default value '%d'", name, defaultValue)
		return defaultValue
	}
	if *configValue <= 0 {
		klog.Infof("Creation poll %s %d' must be > 0. Setting to '%d'", name, *configValue, defaultValue)
		return defaultValue
	}
	return time.Duration(*configValue) * time.Second

}

package provider

import (
	"context"
	"errors"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/golang/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	cloudprovider "k8s.io/cloud-provider"
	"k8s.io/cloud-provider/api"
	"k8s.io/utils/pointer"
	mockclient "kubevirt.io/cloud-provider-kubevirt/pkg/provider/mock/client"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var dns1035Label = regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)

// infraStore backs a mock client with an in-memory set of infra Services. The mock
// rejects List calls: the provider must work with an infra Role that lacks "list".
type infraStore map[string]*corev1.Service

func newInfraStore(t *testing.T, existing ...*corev1.Service) (infraStore, *mockclient.MockClient) {
	store := infraStore{}
	for _, svc := range existing {
		store[svc.Name] = svc.DeepCopy()
	}
	c := mockclient.NewMockClient(gomock.NewController(t))
	notFound := func(name string) error {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "services"}, name)
	}
	c.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().DoAndReturn(
		func(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			svc, ok := store[key.Name]
			if !ok {
				return notFound(key.Name)
			}
			svc.DeepCopyInto(obj.(*corev1.Service))
			return nil
		})
	c.EXPECT().Create(gomock.Any(), gomock.Any()).AnyTimes().DoAndReturn(
		func(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
			svc := obj.(*corev1.Service)
			if _, ok := store[svc.Name]; ok {
				return apierrors.NewAlreadyExists(schema.GroupResource{Resource: "services"}, svc.Name)
			}
			svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "192.0.2.1"}}
			svc.UID = types.UID("infra-" + svc.Name)
			store[svc.Name] = svc.DeepCopy()
			return nil
		})
	c.EXPECT().Update(gomock.Any(), gomock.Any()).AnyTimes().DoAndReturn(
		func(_ context.Context, obj client.Object, _ ...client.UpdateOption) error {
			store[obj.GetName()] = obj.(*corev1.Service).DeepCopy()
			return nil
		})
	c.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().DoAndReturn(
		func(_ context.Context, obj client.Object, opts ...client.DeleteOption) error {
			current, ok := store[obj.GetName()]
			if !ok {
				return notFound(obj.GetName())
			}
			var o client.DeleteOptions
			o.ApplyOptions(opts)
			if o.Preconditions == nil || o.Preconditions.UID == nil || *o.Preconditions.UID != current.UID {
				return apierrors.NewConflict(schema.GroupResource{Resource: "services"}, obj.GetName(), errors.New("UID precondition"))
			}
			delete(store, obj.GetName())
			return nil
		})
	return store, c
}

func (s infraStore) names() []string {
	var names []string
	for name := range s {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func newNamingLB(c client.Client, strategy string) (*loadbalancer, *record.FakeRecorder) {
	recorder := record.NewFakeRecorder(10)
	return &loadbalancer{
		namespace: "infra",
		client:    c,
		recorder:  recorder,
		config:    LoadBalancerConfig{NamingStrategy: strategy, CreationPollInterval: pointer.Int(1), CreationPollTimeout: pointer.Int(2)},
	}, recorder
}

func tenantSvc(namespace, name, uid string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: types.UID(uid)},
		Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer},
	}
}

func infraSvc(name, cluster, namespace, svcName, uid string) *corev1.Service {
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "infra", UID: types.UID("infra-" + name), Labels: map[string]string{
		TenantClusterNameLabelKey: cluster, TenantServiceNamespaceLabelKey: namespace, TenantServiceNameLabelKey: svcName,
	}}}
	if uid != "" {
		svc.Labels[TenantServiceUIDLabelKey] = uid
	}
	return svc
}

func TestSemanticNames(t *testing.T) {
	for _, tc := range []struct{ cluster, namespace, service, want string }{
		{"mycluster", "default", "nginx", "mycluster-default-nginx"},
		{"", "default", "nginx", "default-nginx"},
		{"cluster.1", "ns-1", "my_svc!", "cluster-1-ns-1-my-svc"},
	} {
		lb, _ := newNamingLB(nil, NamingStrategySemantic)
		if got := lb.GetLoadBalancerName(context.Background(), tc.cluster, tenantSvc(tc.namespace, tc.service, "uid")); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}

func TestSemanticNamesAreValid(t *testing.T) {
	for _, tc := range []struct{ name, cluster, namespace, service string }{
		{"too long", "production-supersonic-cdn", "supersonic-cdn", "ingress-nginx-controller"},
		{"hyphen at cut", strings.Repeat("a", 51), "b", strings.Repeat("c", 20)},
		{"leading digit", "1cluster", "default", "web"},
		{"special characters", "Cluster.1_x", "default", "web"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := tenantSvc(tc.namespace, tc.service, "uid")
			for _, got := range []string{semanticLoadBalancerName(tc.cluster, svc), fallbackLoadBalancerName(tc.cluster, svc)} {
				if len(got) > maxServiceNameLength || !dns1035Label.MatchString(got) {
					t.Fatalf("%q is not a valid Service name", got)
				}
			}
		})
	}
	long := strings.Repeat("a", 60)
	if semanticLoadBalancerName("c", tenantSvc("default", long+"x", "")) == semanticLoadBalancerName("c", tenantSvc("default", long+"y", "")) {
		t.Fatal("distinct long names produced the same semantic name")
	}
}

// team-a/web and team/a-web sanitize to the same name. Each must get its own
// balancer, and deleting one must not delete the other's.
func TestNameCollisionKeepsBalancersSeparate(t *testing.T) {
	ctx := context.Background()
	store, c := newInfraStore(t)
	lb, recorder := newNamingLB(c, NamingStrategySemantic)
	first := tenantSvc("team-a", "web", "11111111-1111-1111-1111-111111111111")
	second := tenantSvc("team", "a-web", "22222222-2222-2222-2222-222222222222")

	for _, svc := range []*corev1.Service{first, second} {
		if _, err := lb.EnsureLoadBalancer(ctx, "c1", svc, nil); err != nil {
			t.Fatal(err)
		}
	}
	if got := store.names(); len(got) != 2 || store["c1-team-a-web"].Labels[TenantServiceUIDLabelKey] != string(first.UID) {
		t.Fatalf("unexpected infra Services: %v", got)
	}
	// The second one gets a readable name with a hash, not the legacy name.
	fallback := fallbackLoadBalancerName("c1", second)
	if store[fallback] == nil || !strings.HasPrefix(fallback, "c1-team-a-web-") || fallback == fallbackLoadBalancerName("c1", first) {
		t.Fatalf("want %s, have %v", fallback, store.names())
	}
	if event := <-recorder.Events; !strings.Contains(event, "LoadBalancerNameConflict") {
		t.Fatalf("missing conflict event, got %q", event)
	}
	// Reconciling again finds each balancer without creating more.
	for _, svc := range []*corev1.Service{first, second} {
		if _, err := lb.EnsureLoadBalancer(ctx, "c1", svc, nil); err != nil {
			t.Fatal(err)
		}
	}
	if len(store) != 2 {
		t.Fatalf("reconcile created extra Services: %v", store.names())
	}

	if err := lb.EnsureLoadBalancerDeleted(ctx, "c1", second); err != nil {
		t.Fatal(err)
	}
	if got := store.names(); len(got) != 1 || got[0] != "c1-team-a-web" {
		t.Fatalf("deleting the second Service affected the first: %v", got)
	}
}

// Changing the naming strategy keeps the existing balancer, whichever strategy named it.
func TestStrategyChangeKeepsBalancer(t *testing.T) {
	for _, strategies := range [][]string{
		{NamingStrategyLegacy, NamingStrategySemantic, NamingStrategyLegacy},
		{NamingStrategySemantic, NamingStrategyLegacy, NamingStrategySemantic},
	} {
		t.Run("created as "+strategies[0], func(t *testing.T) {
			ctx := context.Background()
			store, c := newInfraStore(t)
			svc := tenantSvc("default", "web", "55555555-5555-5555-5555-555555555555")
			var lb *loadbalancer
			var created string
			for _, strategy := range strategies {
				lb, _ = newNamingLB(c, strategy)
				if _, err := lb.EnsureLoadBalancer(ctx, "c1", svc, nil); err != nil {
					t.Fatal(err)
				}
				if created == "" {
					created = store.names()[0]
				}
				if got := store.names(); len(got) != 1 || got[0] != created {
					t.Fatalf("strategy %s: balancer %s not kept, have %v", strategy, created, got)
				}
			}
			lb, _ = newNamingLB(c, strategies[1])
			if err := lb.EnsureLoadBalancerDeleted(ctx, "c1", svc); err != nil || len(store) != 0 {
				t.Fatalf("delete left %v (err %v)", store.names(), err)
			}
		})
	}
}

// Without a UID label, only a Service at the legacy (UID-derived) name is
// owned; it gets the UID label. A non-legacy name with matching cluster,
// namespace and name labels but no UID label is not adopted.
func TestUnlabelledServices(t *testing.T) {
	ctx := context.Background()
	svc := tenantSvc("default", "web", "66666666-6666-6666-6666-666666666666")
	nameLabels := func() map[string]string {
		return map[string]string{TenantClusterNameLabelKey: "c1", TenantServiceNamespaceLabelKey: "default", TenantServiceNameLabelKey: "web"}
	}
	legacy := cloudprovider.DefaultLoadBalancerName(svc)
	store, c := newInfraStore(t,
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: legacy, Namespace: "infra", Labels: nameLabels()}},
	)
	lb, _ := newNamingLB(c, NamingStrategySemantic)
	if _, err := lb.EnsureLoadBalancer(ctx, "c1", svc, nil); err != nil {
		t.Fatal(err)
	}
	if store[legacy].Labels[TenantServiceUIDLabelKey] != string(svc.UID) || len(store) != 1 {
		t.Fatalf("legacy-named Service not adopted: %v %+v", store.names(), store[legacy].Labels)
	}

	store, c = newInfraStore(t,
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "c1-default-web", Namespace: "infra", Labels: nameLabels()}},
	)
	lb, recorder := newNamingLB(c, NamingStrategySemantic)
	if _, err := lb.EnsureLoadBalancer(ctx, "c1", svc, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := store["c1-default-web"].Labels[TenantServiceUIDLabelKey]; ok || len(store) != 2 {
		t.Fatalf("unlabelled semantic-named Service adopted: %v", store.names())
	}
	if event := <-recorder.Events; !strings.Contains(event, "LoadBalancerNameConflict") {
		t.Fatalf("missing conflict event, got %q", event)
	}
	if err := lb.EnsureLoadBalancerDeleted(ctx, "c1", svc); err != nil {
		t.Fatal(err)
	}
	if got := store.names(); len(got) != 1 || got[0] != "c1-default-web" {
		t.Fatalf("unexpected infra Services after delete: %v", got)
	}
}

// A tenant cluster restored from another one's etcd has the same Service UIDs. With
// a different cluster name it neither reuses nor deletes the original's balancer,
// also when both clusters' semantic names collide.
func TestSameUIDInOtherClusterIsNotOwned(t *testing.T) {
	const uid = "eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee"
	for _, original := range []string{"prod-default-web", "clone-default-web"} {
		t.Run(original, func(t *testing.T) {
			ctx := context.Background()
			store, c := newInfraStore(t, infraSvc(original, "prod", "default", "web", uid))
			lb, _ := newNamingLB(c, NamingStrategySemantic)
			clone := tenantSvc("default", "web", uid)
			if _, err := lb.EnsureLoadBalancer(ctx, "clone", clone, nil); err != nil {
				t.Fatal(err)
			}
			if len(store) != 2 || store[original].Labels[TenantClusterNameLabelKey] != "prod" {
				t.Fatalf("original reused: %v", store.names())
			}
			if err := lb.EnsureLoadBalancerDeleted(ctx, "clone", clone); err != nil {
				t.Fatal(err)
			}
			if got := store.names(); len(got) != 1 || got[0] != original {
				t.Fatalf("unexpected infra Services after delete: %v", got)
			}
		})
	}
}

// A tenant Service recreated with a new UID does not take over or delete a
// balancer its predecessor left behind.
func TestRecreatedServiceDoesNotTakeOverLeftover(t *testing.T) {
	ctx := context.Background()
	store, c := newInfraStore(t, infraSvc("c1-default-web", "c1", "default", "web", "old-uid"))
	lb, recorder := newNamingLB(c, NamingStrategySemantic)
	svc := tenantSvc("default", "web", "88888888-8888-8888-8888-888888888888")
	if _, err := lb.EnsureLoadBalancer(ctx, "c1", svc, nil); err != nil {
		t.Fatal(err)
	}
	if store["c1-default-web"].Labels[TenantServiceUIDLabelKey] != "old-uid" || len(store) != 2 {
		t.Fatalf("leftover balancer modified or no new balancer: %v", store.names())
	}
	if event := <-recorder.Events; !strings.Contains(event, "LoadBalancerNameConflict") {
		t.Fatalf("missing conflict event, got %q", event)
	}
	if err := lb.EnsureLoadBalancerDeleted(ctx, "c1", svc); err != nil {
		t.Fatal(err)
	}
	if got := store.names(); len(got) != 1 || got[0] != "c1-default-web" {
		t.Fatalf("unexpected infra Services after delete: %v", got)
	}
}

// While the infra Service at the wanted name is being deleted, creation is retried
// instead of settling for another name. Lookup and deletion are not blocked.
func TestTerminatingServiceIsWaitedFor(t *testing.T) {
	const uid = "99999999-9999-9999-9999-999999999999"
	for name, holderUID := range map[string]string{"predecessor": "old-uid", "own": uid} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			terminating := infraSvc("c1-default-web", "c1", "default", "web", holderUID)
			now := metav1.Now()
			terminating.DeletionTimestamp = &now
			store, c := newInfraStore(t, terminating)
			lb, recorder := newNamingLB(c, NamingStrategySemantic)
			svc := tenantSvc("default", "web", uid)

			_, err := lb.EnsureLoadBalancer(ctx, "c1", svc, nil)
			var retry *api.RetryError
			if !errors.As(err, &retry) || len(store) != 1 || len(recorder.Events) != 0 {
				t.Fatalf("want a retry without side effects, got err=%v services=%v", err, store.names())
			}
			if _, _, err := lb.GetLoadBalancer(ctx, "c1", svc); err != nil {
				t.Fatal(err)
			}

			delete(store, "c1-default-web")
			if _, err := lb.EnsureLoadBalancer(ctx, "c1", svc, nil); err != nil {
				t.Fatal(err)
			}
			if got := store.names(); len(got) != 1 || got[0] != "c1-default-web" {
				t.Fatalf("predictable name not used: %v", got)
			}
		})
	}
}

// Another Service's infra Service that is stuck deleting does not block creation.
func TestTerminatingForeignServiceIsNotWaitedFor(t *testing.T) {
	ctx := context.Background()
	foreign := infraSvc("prod-eu-x-web", "prod-eu", "x", "web", "other")
	now := metav1.Now()
	foreign.DeletionTimestamp = &now
	store, c := newInfraStore(t, foreign)
	lb, _ := newNamingLB(c, NamingStrategySemantic)
	svc := tenantSvc("eu-x", "web", "aaaa")
	if _, err := lb.EnsureLoadBalancer(ctx, "prod", svc, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := store[fallbackLoadBalancerName("prod", svc)]; !ok || len(store) != 2 {
		t.Fatalf("fallback name not used: %v", store.names())
	}
}

// If the new infra Service is replaced by another owner's before it has an address,
// that owner's address is not reported.
func TestCreateDoesNotReportReplacementAddress(t *testing.T) {
	theirs := infraSvc("c-a-b-x", "c", "a", "b-x", "bbbb")
	theirs.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "192.0.2.99"}}
	store, backend := newInfraStore(t)
	c := mockclient.NewMockClient(gomock.NewController(t))
	c.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().DoAndReturn(backend.Get)
	c.EXPECT().Create(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
			obj.SetUID("mine")
			store[theirs.Name] = theirs
			return nil
		})
	lb, _ := newNamingLB(c, NamingStrategySemantic)
	status, err := lb.EnsureLoadBalancer(context.Background(), "c", tenantSvc("a-b", "x", "aaaa"), nil)
	if err == nil || !strings.Contains(err.Error(), "was replaced") || status != nil {
		t.Fatalf("want an error, got status=%v err=%v", status, err)
	}
}

// If the infra Service is replaced between the ownership check and the delete,
// the replacement survives and the deletion is retried.
func TestDeleteDoesNotRemoveReplacement(t *testing.T) {
	ctx := context.Background()
	svc := tenantSvc("a-b", "x", "aaaa")
	mine := infraSvc("c-a-b-x", "c", "a-b", "x", "aaaa")
	mine.UID = "replaced"
	theirs := infraSvc("c-a-b-x", "c", "a", "b-x", "bbbb")
	store, backend := newInfraStore(t, theirs)
	c := mockclient.NewMockClient(gomock.NewController(t))
	c.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			mine.DeepCopyInto(obj.(*corev1.Service))
			return nil
		})
	c.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(backend.Delete)
	lb, _ := newNamingLB(c, NamingStrategySemantic)
	if err := lb.EnsureLoadBalancerDeleted(ctx, "c", svc); !apierrors.IsConflict(err) {
		t.Fatalf("want a conflict, got %v", err)
	}
	if len(store) != 1 {
		t.Fatal("another Service's balancer was deleted")
	}
}

// Two tenant clusters with the same cluster name in one infra namespace keep
// separate balancers, and deleting one does not delete the other's.
func TestTwinClustersKeepSeparateBalancers(t *testing.T) {
	for _, strategy := range []string{"", NamingStrategySemantic} {
		t.Run("strategy="+strategy, func(t *testing.T) {
			ctx := context.Background()
			store, c := newInfraStore(t)
			lb, _ := newNamingLB(c, strategy)
			a := tenantSvc("default", "web", "11111111-1111-1111-1111-111111111111")
			b := tenantSvc("default", "web", "22222222-2222-2222-2222-222222222222")
			for _, svc := range []*corev1.Service{a, b, a, b} {
				if _, err := lb.EnsureLoadBalancer(ctx, "kubernetes", svc, nil); err != nil {
					t.Fatal(err)
				}
			}
			if len(store) != 2 {
				t.Fatalf("want two balancers, have %v", store.names())
			}
			for _, infra := range store {
				if uid := infra.Labels[TenantServiceUIDLabelKey]; uid != string(a.UID) && uid != string(b.UID) {
					t.Fatalf("unexpected UID label on %s: %s", infra.Name, uid)
				}
			}
			if err := lb.EnsureLoadBalancerDeleted(ctx, "kubernetes", b); err != nil {
				t.Fatal(err)
			}
			if _, exists, err := lb.GetLoadBalancer(ctx, "kubernetes", a); err != nil || !exists || len(store) != 1 {
				t.Fatalf("A's balancer affected by B's delete: %v (exists=%t err=%v)", store.names(), exists, err)
			}
		})
	}
}

// Deleting removes the tenant Service's balancers at all possible names.
func TestDeleteRemovesAllOwnedServices(t *testing.T) {
	ctx := context.Background()
	svc := tenantSvc("default", "web", "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb")
	uid := string(svc.UID)
	store, c := newInfraStore(t,
		infraSvc(cloudprovider.DefaultLoadBalancerName(svc), "c1", "default", "web", uid),
		infraSvc("c1-default-web", "c1", "default", "web", uid),
		infraSvc(fallbackLoadBalancerName("c1", svc), "c1", "default", "web", uid),
		infraSvc("c1-team-web", "c1", "team", "web", "other"),
	)
	lb, _ := newNamingLB(c, "")
	if err := lb.EnsureLoadBalancerDeleted(ctx, "c1", svc); err != nil {
		t.Fatal(err)
	}
	if got := store.names(); len(got) != 1 || got[0] != "c1-team-web" {
		t.Fatalf("unexpected infra Services after delete: %v", got)
	}
}

// A balancer at the legacy UID-derived name is still found when its cluster
// label no longer matches the CCM's cluster name, in either strategy.
func TestLegacyServiceSurvivesClusterNameChange(t *testing.T) {
	for _, strategy := range []string{"", NamingStrategySemantic} {
		t.Run("strategy="+strategy, func(t *testing.T) {
			ctx := context.Background()
			svc := tenantSvc("ingress", "ingress-nginx-controller", "d47721e7-d455-46e4-b7b0-741d2c687858")
			legacy := cloudprovider.DefaultLoadBalancerName(svc)
			old := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: legacy, Namespace: "infra", Labels: map[string]string{
				TenantClusterNameLabelKey: "old-name", TenantServiceNamespaceLabelKey: "ingress", TenantServiceNameLabelKey: "ingress-nginx-controller",
			}}}
			store, c := newInfraStore(t, old)
			lb, _ := newNamingLB(c, strategy)

			_, exists, err := lb.GetLoadBalancer(ctx, "new-name", svc)
			if err != nil || !exists {
				t.Fatalf("existing balancer not found: exists=%t err=%v", exists, err)
			}
			if _, err := lb.EnsureLoadBalancer(ctx, "new-name", svc, nil); err != nil {
				t.Fatal(err)
			}
			if got := store.names(); len(got) != 1 || got[0] != legacy {
				t.Fatalf("balancer not reused: %v", got)
			}
			if store[legacy].Labels[TenantClusterNameLabelKey] != "old-name" {
				t.Fatal("cluster label rewritten")
			}
			if err := lb.EnsureLoadBalancerDeleted(ctx, "new-name", svc); err != nil || len(store) != 0 {
				t.Fatalf("delete left %v (err %v)", store.names(), err)
			}
		})
	}
}

// A conflicting UID label on a legacy-named Service still rejects it.
func TestLegacyServiceWithOtherUIDIsNotOwned(t *testing.T) {
	svc := tenantSvc("default", "web", "99999999-9999-9999-9999-999999999999")
	infra := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: cloudprovider.DefaultLoadBalancerName(svc), Labels: map[string]string{
		TenantServiceUIDLabelKey: "00000000-0000-0000-0000-000000000000",
	}}}
	if ownsInfraService(infra, "c1", svc) {
		t.Fatal("legacy-named Service with another UID label accepted")
	}
}

// infraLabels cannot override the ownership labels of a created Service.
func TestInfraLabelsCannotOverrideOwnership(t *testing.T) {
	for _, strategy := range []string{"", NamingStrategySemantic} {
		t.Run("strategy="+strategy, func(t *testing.T) {
			ctx := context.Background()
			store, c := newInfraStore(t)
			lb, _ := newNamingLB(c, strategy)
			lb.infraLabels = map[string]string{
				TenantClusterNameLabelKey:      "shared",
				TenantServiceNameLabelKey:      "other",
				TenantServiceNamespaceLabelKey: "other",
				TenantServiceUIDLabelKey:       "other",
				"team":                         "platform",
			}
			svc := tenantSvc("default", "nginx", "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa")
			for i := 0; i < 3; i++ {
				if _, err := lb.EnsureLoadBalancer(ctx, "kubernetes", svc, nil); err != nil {
					t.Fatalf("ensure %d: %v", i, err)
				}
			}
			if len(store) != 1 {
				t.Fatalf("expected one infra Service, have %v", store.names())
			}
			for _, infra := range store {
				want := map[string]string{
					TenantClusterNameLabelKey: "kubernetes", TenantServiceNameLabelKey: "nginx",
					TenantServiceNamespaceLabelKey: "default", TenantServiceUIDLabelKey: string(svc.UID), "team": "platform",
				}
				for k, v := range want {
					if infra.Labels[k] != v {
						t.Fatalf("label %s = %q, want %q", k, infra.Labels[k], v)
					}
				}
			}
			if err := lb.EnsureLoadBalancerDeleted(ctx, "kubernetes", svc); err != nil || len(store) != 0 {
				t.Fatalf("delete left %v (err %v)", store.names(), err)
			}
		})
	}
}

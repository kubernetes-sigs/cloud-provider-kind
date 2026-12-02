package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	listenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	envoyproxytypes "github.com/envoyproxy/go-control-plane/pkg/cache/types"
	cachev3 "github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	resourcev3 "github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	fcache "k8s.io/client-go/tools/cache/testing"
	"k8s.io/client-go/util/workqueue"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayfake "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned/fake"
	gatewayexternalinformers "sigs.k8s.io/gateway-api/pkg/client/informers/externalversions"
	gatewaylisters "sigs.k8s.io/gateway-api/pkg/client/listers/apis/v1"
)

type testGatewayInformer struct {
	informer cache.SharedIndexInformer
}

func (i testGatewayInformer) Informer() cache.SharedIndexInformer { return i.informer }

func (i testGatewayInformer) Lister() gatewaylisters.GatewayLister {
	return gatewaylisters.NewGatewayLister(i.informer.GetIndexer())
}

func TestGatewayDeleteFromRelist(t *testing.T) {
	gatewayClass := &gatewayv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: "kind"},
		Spec:       gatewayv1.GatewayClassSpec{ControllerName: controllerName},
	}
	gateway := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default"},
		Spec:       gatewayv1.GatewaySpec{GatewayClassName: "kind"},
	}

	kubeInformers := informers.NewSharedInformerFactory(k8sfake.NewSimpleClientset(), 0)
	gwInformers := gatewayexternalinformers.NewSharedInformerFactory(gatewayfake.NewSimpleClientset(), 0)
	// The source can drop a watch event, so the informer learns about the
	// delete from a relist and passes a cache.DeletedFinalStateUnknown.
	source := fcache.NewFakeControllerSource()
	source.Add(gateway)
	gatewayInformer := testGatewayInformer{
		informer: cache.NewSharedIndexInformer(source, &gatewayv1.Gateway{}, 0, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc}),
	}

	c, err := New("test", nil, nil,
		kubeInformers.Core().V1().Namespaces(),
		kubeInformers.Core().V1().Services(),
		kubeInformers.Core().V1().Secrets(),
		gwInformers.Gateway().V1().GatewayClasses(),
		gatewayInformer,
		gwInformers.Gateway().V1().HTTPRoutes(),
		gwInformers.Gateway().V1().GRPCRoutes(),
		gwInformers.Gateway().V1().ReferenceGrants(),
	)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer c.gatewayqueue.ShutDown()

	// Only the Gateway informer runs. isOurGateway reads the GatewayClass
	// from the lister, and its handlers would call the API server.
	if err := gwInformers.Gateway().V1().GatewayClasses().Informer().GetIndexer().Add(gatewayClass); err != nil {
		t.Fatal(err)
	}
	stopCh := make(chan struct{})
	defer close(stopCh)
	go gatewayInformer.informer.Run(stopCh)
	if !cache.WaitForCacheSync(stopCh, gatewayInformer.informer.HasSynced) {
		t.Fatal("gateway informer did not sync")
	}
	key, _ := c.gatewayqueue.Get()
	c.gatewayqueue.Done(key)

	source.DeleteDropWatch(gateway)
	source.ResetWatch()

	deadline := time.Now().Add(5 * time.Second)
	for c.gatewayqueue.Len() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if c.gatewayqueue.Len() != 1 {
		t.Fatalf("gateway queue length = %d, want 1", c.gatewayqueue.Len())
	}
	if key, _ := c.gatewayqueue.Get(); key != "default/gw" {
		t.Errorf("queued key = %q, want %q", key, "default/gw")
	}
}

func newTestXDSController() *Controller {
	return &Controller{
		xdscache: cachev3.NewSnapshotCache(false, cachev3.IDHash{}, nil),
		xdsState: make(map[string]*xdsNodeState),
		gatewayqueue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[string](),
			workqueue.TypedRateLimitingQueueConfig[string]{Name: "gateway-test"},
		),
	}
}

func testResources() map[resourcev3.Type][]envoyproxytypes.Resource {
	return map[resourcev3.Type][]envoyproxytypes.Resource{
		resourcev3.ListenerType: {&listenerv3.Listener{Name: "listener-80"}},
		resourcev3.RouteType:    {&routev3.RouteConfiguration{Name: "route-80"}},
		resourcev3.ClusterType:  {&clusterv3.Cluster{Name: "cluster-a"}},
	}
}

// drainQueue returns all keys currently in the gateway workqueue.
func drainQueue(c *Controller) []string {
	var keys []string
	for c.gatewayqueue.Len() > 0 {
		key, _ := c.gatewayqueue.Get()
		keys = append(keys, key)
		c.gatewayqueue.Done(key)
	}
	return keys
}

// ackAll simulates Envoy acknowledging version for every required type.
func ackAll(c *Controller, nodeID, version string) {
	c.handleXDSRequest(nodeID, resourcev3.ClusterType, version, "")
	c.handleXDSRequest(nodeID, resourcev3.ListenerType, version, "")
	c.handleXDSRequest(nodeID, resourcev3.RouteType, version, "")
}

// mustHash fails the test if the resources cannot be hashed.
func mustHash(t *testing.T, resources map[resourcev3.Type][]envoyproxytypes.Resource) string {
	t.Helper()
	version, err := computeResourcesHash(resources)
	if err != nil {
		t.Fatalf("failed to hash resources: %v", err)
	}
	return version
}

func Test_computeResourcesHash(t *testing.T) {
	a, err := computeResourcesHash(testResources())
	if err != nil {
		t.Fatalf("unexpected hash error: %v", err)
	}
	b, err := computeResourcesHash(testResources())
	if err != nil {
		t.Fatalf("unexpected hash error: %v", err)
	}
	if a != b {
		t.Errorf("hash is not stable for identical resources: %q vs %q", a, b)
	}

	changed := testResources()
	changed[resourcev3.ClusterType] = []envoyproxytypes.Resource{&clusterv3.Cluster{Name: "cluster-b"}}
	changedHash, err := computeResourcesHash(changed)
	if err != nil {
		t.Fatalf("unexpected hash error: %v", err)
	}
	if changedHash == a {
		t.Errorf("hash did not change when resources changed")
	}

	empty, err := computeResourcesHash(map[resourcev3.Type][]envoyproxytypes.Resource{})
	if err != nil {
		t.Fatalf("unexpected hash error: %v", err)
	}
	if empty == a {
		t.Errorf("hash of empty resources equals hash of non-empty resources")
	}
}

func Test_requiredACKTypes(t *testing.T) {
	withListeners := requiredACKTypes(testResources())
	if !withListeners.Has(resourcev3.RouteType) {
		t.Errorf("RDS ACK should be required when the snapshot has listeners and routes")
	}
	if !withListeners.Has(resourcev3.ClusterType) || !withListeners.Has(resourcev3.ListenerType) {
		t.Errorf("CDS and LDS ACKs should always be required")
	}

	noListeners := testResources()
	noListeners[resourcev3.ListenerType] = nil
	if requiredACKTypes(noListeners).Has(resourcev3.RouteType) {
		t.Errorf("RDS ACK should not be required without listeners: Envoy never subscribes")
	}
}

func Test_applyXDSConfig_waitsForFullACK(t *testing.T) {
	c := newTestXDSController()
	ctx := context.Background()
	resources := testResources()
	version := mustHash(t, resources)

	// The first sync pushes the snapshot and must report pending.
	err, pending := c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
	if err != nil || !pending {
		t.Fatalf("first apply should be pending without error, got err=%v pending=%v", err, pending)
	}

	// A partial ACK (only CDS and LDS) is still pending; the bad-regex NACK
	// arrives on RDS after the other types have ACKed, so a partial ACK must
	// not flip the gateway to Programmed=True.
	c.handleXDSRequest("node-1", resourcev3.ClusterType, version, "")
	c.handleXDSRequest("node-1", resourcev3.ListenerType, version, "")
	if keys := drainQueue(c); len(keys) != 0 {
		t.Errorf("partial ACK should not requeue the gateway, got %v", keys)
	}
	err, pending = c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
	if err != nil || !pending {
		t.Fatalf("partially ACKed apply should be pending without error, got err=%v pending=%v", err, pending)
	}

	// The final ACK completes the set and requeues the gateway.
	c.handleXDSRequest("node-1", resourcev3.RouteType, version, "")
	if keys := drainQueue(c); len(keys) != 1 || keys[0] != "default/gw" {
		t.Errorf("full ACK should requeue the gateway once, got %v", keys)
	}
	err, pending = c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
	if err != nil || pending {
		t.Fatalf("fully ACKed apply should be programmed, got err=%v pending=%v", err, pending)
	}
}

func Test_applyXDSConfig_surfacesNACK(t *testing.T) {
	c := newTestXDSController()
	ctx := context.Background()
	resources := testResources()
	version := mustHash(t, resources)

	if err, _ := c.applyXDSConfig(ctx, "node-1", "default/gw", resources); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}

	c.handleXDSRequest("node-1", resourcev3.ClusterType, version, "")
	c.handleXDSRequest("node-1", resourcev3.ListenerType, version, "")
	c.handleXDSRequest("node-1", resourcev3.RouteType, "", "bad regex")
	if keys := drainQueue(c); len(keys) != 1 || keys[0] != "default/gw" {
		t.Errorf("NACK should requeue the gateway once, got %v", keys)
	}

	err, pending := c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
	if err == nil || !strings.Contains(err.Error(), "bad regex") {
		t.Fatalf("NACKed apply should surface Envoy's error, got err=%v", err)
	}
	if pending {
		t.Errorf("NACKed apply should not be pending")
	}

	// Envoy resends the same NACK on every re-push of the same version (sotw
	// behaviour); identical NACKs must not requeue again or the controller
	// would hot-loop.
	c.handleXDSRequest("node-1", resourcev3.RouteType, "", "bad regex")
	if keys := drainQueue(c); len(keys) != 0 {
		t.Errorf("repeated identical NACK should not requeue the gateway, got %v", keys)
	}

	// Fixing the config (new content hash) clears the NACK and goes back to
	// pending until Envoy confirms the new version.
	fixed := testResources()
	fixed[resourcev3.RouteType] = []envoyproxytypes.Resource{&routev3.RouteConfiguration{Name: "route-81"}}
	err, pending = c.applyXDSConfig(ctx, "node-1", "default/gw", fixed)
	if err != nil || !pending {
		t.Fatalf("apply of changed config should clear the NACK and be pending, got err=%v pending=%v", err, pending)
	}
}

func Test_applyXDSConfig_staleNACKClearedByFullACK(t *testing.T) {
	c := newTestXDSController()
	ctx := context.Background()
	resources := testResources()
	version := mustHash(t, resources)

	if err, _ := c.applyXDSConfig(ctx, "node-1", "default/gw", resources); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}

	// A NACK for a previous config may race with a new push. Once every
	// required type ACKs the current version the stale NACK must be dropped.
	c.handleXDSRequest("node-1", resourcev3.RouteType, "", "stale error for the old config")
	c.handleXDSRequest("node-1", resourcev3.ClusterType, version, "")
	c.handleXDSRequest("node-1", resourcev3.ListenerType, version, "")
	c.handleXDSRequest("node-1", resourcev3.RouteType, version, "")

	err, pending := c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
	if err != nil || pending {
		t.Fatalf("full ACK should clear a stale NACK, got err=%v pending=%v", err, pending)
	}
}

func Test_applyXDSConfig_revertBeforeNACK(t *testing.T) {
	// Good config A is fully ACKed. Bad config B is pushed and the user reverts
	// to A before Envoy has replied. Envoy then NACKs B; ensure config fully processed
	c := newTestXDSController()
	ctx := context.Background()
	good := testResources()
	goodVersion := mustHash(t, good)
	bad := testResources()
	bad[resourcev3.RouteType] = []envoyproxytypes.Resource{&routev3.RouteConfiguration{Name: "route-bad"}}

	if err, _ := c.applyXDSConfig(ctx, "node-1", "default/gw", good); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	ackAll(c, "node-1", goodVersion)
	drainQueue(c)
	if err, pending := c.applyXDSConfig(ctx, "node-1", "default/gw", good); err != nil || pending {
		t.Fatalf("precondition: A should be programmed, got err=%v pending=%v", err, pending)
	}

	if err, _ := c.applyXDSConfig(ctx, "node-1", "default/gw", bad); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	if err, _ := c.applyXDSConfig(ctx, "node-1", "default/gw", good); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}

	c.handleXDSRequest("node-1", resourcev3.ClusterType, goodVersion, "")
	c.handleXDSRequest("node-1", resourcev3.ListenerType, goodVersion, "")
	c.handleXDSRequest("node-1", resourcev3.RouteType, goodVersion, "bad regex in B")
	drainQueue(c)

	err, pending := c.applyXDSConfig(ctx, "node-1", "default/gw", good)
	if err != nil || pending {
		t.Fatalf("NACK for a superseded config must not stick to the current one, got err=%v pending=%v", err, pending)
	}
}

func Test_applyXDSConfig_staleACKOnRevert(t *testing.T) {
	// User revers config while some Envoy types are still in-flight.
	c := newTestXDSController()
	ctx := context.Background()
	good := testResources()
	goodVersion := mustHash(t, good)
	bad := testResources()
	bad[resourcev3.RouteType] = []envoyproxytypes.Resource{&routev3.RouteConfiguration{Name: "route-b"}}
	badVersion := mustHash(t, bad)

	if err, _ := c.applyXDSConfig(ctx, "node-1", "default/gw", good); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	ackAll(c, "node-1", goodVersion)
	drainQueue(c)

	if err, _ := c.applyXDSConfig(ctx, "node-1", "default/gw", bad); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	c.handleXDSRequest("node-1", resourcev3.ClusterType, badVersion, "")
	c.handleXDSRequest("node-1", resourcev3.ListenerType, badVersion, "")

	if err, _ := c.applyXDSConfig(ctx, "node-1", "default/gw", good); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	c.handleXDSRequest("node-1", resourcev3.ClusterType, goodVersion, "")
	c.handleXDSRequest("node-1", resourcev3.ListenerType, goodVersion, "")
	drainQueue(c)

	err, pending := c.applyXDSConfig(ctx, "node-1", "default/gw", good)
	if err != nil || !pending {
		t.Fatalf("RDS has not ACKed the current version yet, got err=%v pending=%v", err, pending)
	}

	c.handleXDSRequest("node-1", resourcev3.RouteType, goodVersion, "bad B")
	if keys := drainQueue(c); len(keys) != 1 || keys[0] != "default/gw" {
		t.Errorf("completing the ACK set should requeue the gateway once, got %v", keys)
	}
	err, pending = c.applyXDSConfig(ctx, "node-1", "default/gw", good)
	if err != nil || pending {
		t.Fatalf("all types confirm the current version, got err=%v pending=%v", err, pending)
	}
}

func Test_applyXDSConfig_revertAfterNACK(t *testing.T) {
	// Ensure recovery when user reverts back to good config.
	c := newTestXDSController()
	ctx := context.Background()
	good := testResources()
	goodVersion := mustHash(t, good)
	bad := testResources()
	bad[resourcev3.RouteType] = []envoyproxytypes.Resource{&routev3.RouteConfiguration{Name: "route-bad"}}
	badVersion := mustHash(t, bad)

	if err, _ := c.applyXDSConfig(ctx, "node-1", "default/gw", good); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	ackAll(c, "node-1", goodVersion)
	drainQueue(c)

	if err, _ := c.applyXDSConfig(ctx, "node-1", "default/gw", bad); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	c.handleXDSRequest("node-1", resourcev3.ClusterType, badVersion, "")
	c.handleXDSRequest("node-1", resourcev3.ListenerType, badVersion, "")
	c.handleXDSRequest("node-1", resourcev3.RouteType, goodVersion, "bad regex in B")
	drainQueue(c)

	err, pending := c.applyXDSConfig(ctx, "node-1", "default/gw", bad)
	if err == nil || pending {
		t.Fatalf("B is NACKed and must surface the error, got err=%v pending=%v", err, pending)
	}

	// Revert to A: CDS and LDS re-ACK (their watches are at B's version), but
	// no RDS traffic follows.
	if err, _ := c.applyXDSConfig(ctx, "node-1", "default/gw", good); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	c.handleXDSRequest("node-1", resourcev3.ClusterType, goodVersion, "")
	c.handleXDSRequest("node-1", resourcev3.ListenerType, goodVersion, "")
	drainQueue(c)

	err, pending = c.applyXDSConfig(ctx, "node-1", "default/gw", good)
	if err != nil || pending {
		t.Fatalf("revert to the NACK's last accepted version should be programmed, got err=%v pending=%v", err, pending)
	}
}

func Test_applyXDSConfig_retainsAcksWhenPushFails(t *testing.T) {
	// A failed push must not erase the record of what Envoy holds: on a revert
	// to the version Envoy kept, the cache sees matching versions and never
	// responds, so the retained ACKs are the only path to Programmed.
	c := newTestXDSController()
	ctx := context.Background()
	good := testResources()
	goodVersion := mustHash(t, good)
	bad := testResources()
	bad["type.googleapis.com/not.a.real.Type"] = []envoyproxytypes.Resource{&clusterv3.Cluster{Name: "bogus"}}

	if err, _ := c.applyXDSConfig(ctx, "node-1", "default/gw", good); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	ackAll(c, "node-1", goodVersion)
	drainQueue(c)

	if err, _ := c.applyXDSConfig(ctx, "node-1", "default/gw", bad); err == nil {
		t.Fatal("expected the snapshot push to fail for an unknown resource type")
	}

	// Revert to the config Envoy still holds; no xDS requests follow because
	// the cache does not respond when request and snapshot versions match.
	err, pending := c.applyXDSConfig(ctx, "node-1", "default/gw", good)
	if err != nil || pending {
		t.Fatalf("revert to the version Envoy holds should be programmed, got err=%v pending=%v", err, pending)
	}
}

func Test_applyXDSConfig_ackBeforeFirstSync(t *testing.T) {
	// After a controller restart Envoy reconnects already holding the current
	// configuration and reports its version before any gateway sync has
	// registered state.
	c := newTestXDSController()
	ctx := context.Background()
	resources := testResources()
	version := mustHash(t, resources)

	c.handleXDSRequest("node-1", resourcev3.ClusterType, version, "")
	c.handleXDSRequest("node-1", resourcev3.ListenerType, version, "")
	c.handleXDSRequest("node-1", resourcev3.RouteType, version, "")
	if keys := drainQueue(c); len(keys) != 0 {
		t.Errorf("requests for an unregistered node should not requeue anything, got %v", keys)
	}

	err, pending := c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
	if err != nil || pending {
		t.Fatalf("apply after restart with matching ACKs should be programmed immediately, got err=%v pending=%v", err, pending)
	}
}

func Test_forgetXDSState(t *testing.T) {
	c := newTestXDSController()
	ctx := context.Background()
	resources := testResources()
	version := mustHash(t, resources)

	if err, _ := c.applyXDSConfig(ctx, "node-1", "default/gw", resources); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	c.forgetXDSState("node-1")

	// Requests for a forgotten node must not requeue the deleted gateway.
	c.handleXDSRequest("node-1", resourcev3.RouteType, version, "")
	if keys := drainQueue(c); len(keys) != 0 {
		t.Errorf("requests after forgetXDSState should not requeue, got %v", keys)
	}
}

func Test_applyXDSConfig_containerRecreate(t *testing.T) {
	c := newTestXDSController()
	ctx := context.Background()
	resources := testResources()
	version := mustHash(t, resources)

	if err, _ := c.applyXDSConfig(ctx, "node-1", "default/gw", resources); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	ackAll(c, "node-1", version)
	drainQueue(c)
	if err, pending := c.applyXDSConfig(ctx, "node-1", "default/gw", resources); err != nil || pending {
		t.Fatalf("precondition: config should be programmed, got err=%v pending=%v", err, pending)
	}

	// The container is recreated (ensureGatewayContainer runs before
	// applyXDSConfig in the same sync).
	c.forgetXDSState("node-1")
	err, pending := c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
	if err != nil || !pending {
		t.Fatalf("after a container recreate the config must be pending again, got err=%v pending=%v", err, pending)
	}

	// The new Envoy connects with nothing, receives the snapshot and ACKs it.
	ackAll(c, "node-1", version)
	if keys := drainQueue(c); len(keys) != 1 || keys[0] != "default/gw" {
		t.Errorf("the new Envoy's full ACK should requeue the gateway once, got %v", keys)
	}
	err, pending = c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
	if err != nil || pending {
		t.Fatalf("config should be programmed once the new Envoy ACKs, got err=%v pending=%v", err, pending)
	}
}

func Test_applyXDSConfig_multiTypeNACK(t *testing.T) {
	// go-control-plane's sotw cache responds immediately to a NACK (its
	// version_info names the last accepted version, which differs from the
	// snapshot version), so Envoy re-NACKs indefinitely. When several types
	// reject with different messages, a single error slot would change on every
	// alternation and requeue the gateway once per NACK round-trip, writing a
	// different status message each sync. Per-type errors keep the storm
	// idempotent.
	c := newTestXDSController()
	ctx := context.Background()
	resources := testResources()
	version := mustHash(t, resources)

	if err, _ := c.applyXDSConfig(ctx, "node-1", "default/gw", resources); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	c.handleXDSRequest("node-1", resourcev3.ClusterType, version, "")

	c.handleXDSRequest("node-1", resourcev3.ListenerType, "", "bad listener")
	if keys := drainQueue(c); len(keys) != 1 || keys[0] != "default/gw" {
		t.Errorf("first NACK should requeue the gateway once, got %v", keys)
	}
	c.handleXDSRequest("node-1", resourcev3.RouteType, "", "bad route")
	if keys := drainQueue(c); len(keys) != 1 || keys[0] != "default/gw" {
		t.Errorf("a second type's NACK should requeue the gateway once, got %v", keys)
	}

	// The NACK storm repeats both complaints; nothing changed, so no requeues.
	for i := 0; i < 3; i++ {
		c.handleXDSRequest("node-1", resourcev3.ListenerType, "", "bad listener")
		c.handleXDSRequest("node-1", resourcev3.RouteType, "", "bad route")
	}
	if keys := drainQueue(c); len(keys) != 0 {
		t.Errorf("repeated alternating NACKs must not requeue the gateway, got %v", keys)
	}

	err, pending := c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
	if err == nil || !strings.Contains(err.Error(), "bad listener") || !strings.Contains(err.Error(), "bad route") {
		t.Fatalf("the error should report both rejecting types, got err=%v", err)
	}
	if pending {
		t.Errorf("NACKed apply should not be pending")
	}

	// LDS recovers and ACKs the current version: its complaint is dropped and
	// the gateway requeued so the status narrows to the remaining error.
	c.handleXDSRequest("node-1", resourcev3.ListenerType, version, "")
	if keys := drainQueue(c); len(keys) != 1 || keys[0] != "default/gw" {
		t.Errorf("a recovering type should requeue the gateway once, got %v", keys)
	}
	err, _ = c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
	if err == nil || strings.Contains(err.Error(), "bad listener") || !strings.Contains(err.Error(), "bad route") {
		t.Fatalf("the error should only report the still-rejecting type, got err=%v", err)
	}
}

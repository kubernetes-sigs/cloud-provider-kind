package gateway

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	listenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	discoveryv3 "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	envoyproxytypes "github.com/envoyproxy/go-control-plane/pkg/cache/types"
	cachev3 "github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	resourcev3 "github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	statuspb "google.golang.org/genproto/googleapis/rpc/status"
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

func newTestXDSController(t *testing.T) *Controller {
	t.Helper()
	c := &Controller{
		xdscache: cachev3.NewSnapshotCache(false, cachev3.IDHash{}, nil),
		xdsState: make(map[string]*xdsNodeState),
		gatewayqueue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[string](),
			workqueue.TypedRateLimitingQueueConfig[string]{Name: "gateway-test"},
		),
	}
	t.Cleanup(c.gatewayqueue.ShutDown)
	return c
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

// envoyStream plays Envoy's half of an xDS stream against the controller's
// server callbacks: configuration pushes arrive as OnStreamResponse (the sotw
// server invokes it after assigning the nonce, before the response reaches
// gRPC) and Envoy's answers as OnStreamRequest, so tests exercise the same
// contract surface as a live stream, wiring included.
type envoyStream struct {
	cb     *xdsCallbacks
	id     int64
	nodeID string
}

var nextStreamID atomic.Int64

func openEnvoyStream(c *Controller, nodeID string) *envoyStream {
	return &envoyStream{cb: newXDSCallbacks(c), id: nextStreamID.Add(1), nodeID: nodeID}
}

// request sends a DiscoveryRequest: an initial request or an ACK when
// errMessage is empty, a NACK otherwise. versionInfo names the last version
// Envoy accepted for the type and nonce the response being answered.
func (s *envoyStream) request(typeURL, versionInfo, nonce, errMessage string) {
	req := &discoveryv3.DiscoveryRequest{
		Node:          &corev3.Node{Id: s.nodeID},
		TypeUrl:       typeURL,
		VersionInfo:   versionInfo,
		ResponseNonce: nonce,
	}
	if errMessage != "" {
		req.ErrorDetail = &statuspb.Status{Message: errMessage}
	}
	_ = s.cb.OnStreamRequest(context.Background(), s.id, req)
}

// respond records a configuration push for the type under the given nonce.
func (s *envoyStream) respond(typeURL, version, nonce string) {
	s.cb.OnStreamResponse(context.Background(), s.id,
		&discoveryv3.DiscoveryRequest{Node: &corev3.Node{Id: s.nodeID}, TypeUrl: typeURL},
		&discoveryv3.DiscoveryResponse{TypeUrl: typeURL, VersionInfo: version, Nonce: nonce})
}

// ack acknowledges versionInfo for the type. ACKs are correlated by version
// alone, so no response needs to be recorded first.
func (s *envoyStream) ack(typeURL, versionInfo string) {
	s.request(typeURL, versionInfo, "", "")
}

// ackAll acknowledges version for every type testResources requires.
func (s *envoyStream) ackAll(version string) {
	s.ack(resourcev3.ClusterType, version)
	s.ack(resourcev3.ListenerType, version)
	s.ack(resourcev3.RouteType, version)
}

// nack simulates the server sending sentVersion under the given nonce and
// Envoy rejecting that response while still holding heldVersion.
func (s *envoyStream) nack(typeURL, sentVersion, heldVersion, nonce, message string) {
	s.respond(typeURL, sentVersion, nonce)
	s.request(typeURL, heldVersion, nonce, message)
}

// reconnect opens a newer stream for the same node on the same callbacks, as
// when Envoy reconnects to the server.
func (s *envoyStream) reconnect() *envoyStream {
	return &envoyStream{cb: s.cb, id: nextStreamID.Add(1), nodeID: s.nodeID}
}

// close reports the stream closed, as the server does when Envoy disconnects.
func (s *envoyStream) close() {
	s.cb.OnStreamClosed(context.Background(), s.id, &corev3.Node{Id: s.nodeID})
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
	c := newTestXDSController(t)
	envoy := openEnvoyStream(c, "node-1")
	ctx := context.Background()
	resources := testResources()
	version := mustHash(t, resources)

	// The first sync pushes the snapshot and must report pending.
	pending, err := c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
	if err != nil || !pending {
		t.Fatalf("first apply should be pending without error, got err=%v pending=%v", err, pending)
	}

	// A partial ACK (only CDS and LDS) is still pending; the bad-regex NACK
	// arrives on RDS after the other types have ACKed, so a partial ACK must
	// not flip the gateway to Programmed=True.
	envoy.ack(resourcev3.ClusterType, version)
	envoy.ack(resourcev3.ListenerType, version)
	if keys := drainQueue(c); len(keys) != 0 {
		t.Errorf("partial ACK should not requeue the gateway, got %v", keys)
	}
	pending, err = c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
	if err != nil || !pending {
		t.Fatalf("partially ACKed apply should be pending without error, got err=%v pending=%v", err, pending)
	}

	// The final ACK completes the set and requeues the gateway.
	envoy.ack(resourcev3.RouteType, version)
	if keys := drainQueue(c); len(keys) != 1 || keys[0] != "default/gw" {
		t.Errorf("full ACK should requeue the gateway once, got %v", keys)
	}
	pending, err = c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
	if err != nil || pending {
		t.Fatalf("fully ACKed apply should be programmed, got err=%v pending=%v", err, pending)
	}
}

func Test_applyXDSConfig_surfacesNACK(t *testing.T) {
	c := newTestXDSController(t)
	envoy := openEnvoyStream(c, "node-1")
	ctx := context.Background()
	resources := testResources()
	version := mustHash(t, resources)

	if _, err := c.applyXDSConfig(ctx, "node-1", "default/gw", resources); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}

	envoy.ack(resourcev3.ClusterType, version)
	envoy.ack(resourcev3.ListenerType, version)
	envoy.nack(resourcev3.RouteType, version, "", "rds-1", "bad regex")
	if keys := drainQueue(c); len(keys) != 1 || keys[0] != "default/gw" {
		t.Errorf("NACK should requeue the gateway once, got %v", keys)
	}

	pending, err := c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
	if err == nil || !strings.Contains(err.Error(), "bad regex") {
		t.Fatalf("NACKed apply should surface Envoy's error, got err=%v", err)
	}
	if pending {
		t.Errorf("NACKed apply should not be pending")
	}

	// The cache resends the NACKed snapshot (under a fresh nonce) and Envoy
	// NACKs again; identical NACKs must not requeue again or the controller
	// would hot-loop.
	envoy.nack(resourcev3.RouteType, version, "", "rds-2", "bad regex")
	if keys := drainQueue(c); len(keys) != 0 {
		t.Errorf("repeated identical NACK should not requeue the gateway, got %v", keys)
	}

	// Fixing the config (new content hash) clears the NACK and goes back to
	// pending until Envoy confirms the new version.
	fixed := testResources()
	fixed[resourcev3.RouteType] = []envoyproxytypes.Resource{&routev3.RouteConfiguration{Name: "route-81"}}
	pending, err = c.applyXDSConfig(ctx, "node-1", "default/gw", fixed)
	if err != nil || !pending {
		t.Fatalf("apply of changed config should clear the NACK and be pending, got err=%v pending=%v", err, pending)
	}
}

func Test_applyXDSConfig_staleNACKNotAttributed(t *testing.T) {
	c := newTestXDSController(t)
	envoy := openEnvoyStream(c, "node-1")
	ctx := context.Background()
	resources := testResources()
	version := mustHash(t, resources)

	if _, err := c.applyXDSConfig(ctx, "node-1", "default/gw", resources); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}

	// A NACK for a previous config may race with a new push. Its nonce names a
	// response from before the push, so it must not be attributed to the
	// current version, not even transiently: if no further traffic follows for
	// its type (it may have left the required set) the error would never clear.
	envoy.request(resourcev3.RouteType, "", "stale-nonce", "stale error for the old config")
	if keys := drainQueue(c); len(keys) != 0 {
		t.Errorf("a stale NACK should not requeue the gateway, got %v", keys)
	}
	pending, err := c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
	if err != nil || !pending {
		t.Fatalf("a stale NACK should leave the gateway pending without error, got err=%v pending=%v", err, pending)
	}

	envoy.ackAll(version)
	pending, err = c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
	if err != nil || pending {
		t.Fatalf("full ACK should be programmed, got err=%v pending=%v", err, pending)
	}
}

func Test_applyXDSConfig_revertBeforeNACK(t *testing.T) {
	// Good config A is fully ACKed. Bad config B is pushed and the user reverts
	// to A before Envoy has replied. Envoy then NACKs B; ensure config fully processed
	c := newTestXDSController(t)
	envoy := openEnvoyStream(c, "node-1")
	ctx := context.Background()
	good := testResources()
	goodVersion := mustHash(t, good)
	bad := testResources()
	bad[resourcev3.RouteType] = []envoyproxytypes.Resource{&routev3.RouteConfiguration{Name: "route-bad"}}

	if _, err := c.applyXDSConfig(ctx, "node-1", "default/gw", good); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	envoy.ackAll(goodVersion)
	drainQueue(c)
	if pending, err := c.applyXDSConfig(ctx, "node-1", "default/gw", good); err != nil || pending {
		t.Fatalf("precondition: A should be programmed, got err=%v pending=%v", err, pending)
	}

	if _, err := c.applyXDSConfig(ctx, "node-1", "default/gw", bad); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	if _, err := c.applyXDSConfig(ctx, "node-1", "default/gw", good); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}

	badVersion := mustHash(t, bad)
	envoy.ack(resourcev3.ClusterType, goodVersion)
	envoy.ack(resourcev3.ListenerType, goodVersion)
	envoy.nack(resourcev3.RouteType, badVersion, goodVersion, "rds-b", "bad regex in B")
	drainQueue(c)

	pending, err := c.applyXDSConfig(ctx, "node-1", "default/gw", good)
	if err != nil || pending {
		t.Fatalf("NACK for a superseded config must not stick to the current one, got err=%v pending=%v", err, pending)
	}
}

func Test_applyXDSConfig_staleACKOnRevert(t *testing.T) {
	// User reverts config while some Envoy types are still in-flight.
	c := newTestXDSController(t)
	envoy := openEnvoyStream(c, "node-1")
	ctx := context.Background()
	good := testResources()
	goodVersion := mustHash(t, good)
	bad := testResources()
	bad[resourcev3.RouteType] = []envoyproxytypes.Resource{&routev3.RouteConfiguration{Name: "route-b"}}
	badVersion := mustHash(t, bad)

	if _, err := c.applyXDSConfig(ctx, "node-1", "default/gw", good); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	envoy.ackAll(goodVersion)
	drainQueue(c)

	if _, err := c.applyXDSConfig(ctx, "node-1", "default/gw", bad); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	envoy.ack(resourcev3.ClusterType, badVersion)
	envoy.ack(resourcev3.ListenerType, badVersion)

	if _, err := c.applyXDSConfig(ctx, "node-1", "default/gw", good); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	envoy.ack(resourcev3.ClusterType, goodVersion)
	envoy.ack(resourcev3.ListenerType, goodVersion)
	drainQueue(c)

	pending, err := c.applyXDSConfig(ctx, "node-1", "default/gw", good)
	if err != nil || !pending {
		t.Fatalf("RDS has not ACKed the current version yet, got err=%v pending=%v", err, pending)
	}

	// Envoy finally answers B's RDS response: it rejects it, still holding A.
	// That NACK is the only confirmation that RDS is on A.
	envoy.nack(resourcev3.RouteType, badVersion, goodVersion, "rds-b", "bad B")
	if keys := drainQueue(c); len(keys) != 1 || keys[0] != "default/gw" {
		t.Errorf("completing the ACK set should requeue the gateway once, got %v", keys)
	}
	pending, err = c.applyXDSConfig(ctx, "node-1", "default/gw", good)
	if err != nil || pending {
		t.Fatalf("all types confirm the current version, got err=%v pending=%v", err, pending)
	}
}

func Test_applyXDSConfig_revertAfterNACK(t *testing.T) {
	// Ensure recovery when user reverts back to good config.
	c := newTestXDSController(t)
	envoy := openEnvoyStream(c, "node-1")
	ctx := context.Background()
	good := testResources()
	goodVersion := mustHash(t, good)
	bad := testResources()
	bad[resourcev3.RouteType] = []envoyproxytypes.Resource{&routev3.RouteConfiguration{Name: "route-bad"}}
	badVersion := mustHash(t, bad)

	if _, err := c.applyXDSConfig(ctx, "node-1", "default/gw", good); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	envoy.ackAll(goodVersion)
	drainQueue(c)

	if _, err := c.applyXDSConfig(ctx, "node-1", "default/gw", bad); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	envoy.ack(resourcev3.ClusterType, badVersion)
	envoy.ack(resourcev3.ListenerType, badVersion)
	envoy.nack(resourcev3.RouteType, badVersion, goodVersion, "rds-b", "bad regex in B")
	drainQueue(c)

	pending, err := c.applyXDSConfig(ctx, "node-1", "default/gw", bad)
	if err == nil || pending {
		t.Fatalf("B is NACKed and must surface the error, got err=%v pending=%v", err, pending)
	}

	// Revert to A: CDS and LDS re-ACK (their watches are at B's version), but
	// no RDS traffic follows.
	if _, err := c.applyXDSConfig(ctx, "node-1", "default/gw", good); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	envoy.ack(resourcev3.ClusterType, goodVersion)
	envoy.ack(resourcev3.ListenerType, goodVersion)
	drainQueue(c)

	pending, err = c.applyXDSConfig(ctx, "node-1", "default/gw", good)
	if err != nil || pending {
		t.Fatalf("revert to the NACK's last accepted version should be programmed, got err=%v pending=%v", err, pending)
	}
}

func Test_applyXDSConfig_retainsAcksWhenPushFails(t *testing.T) {
	// A failed push must not erase the record of what Envoy holds: on a revert
	// to the version Envoy kept, the cache sees matching versions and never
	// responds, so the retained ACKs are the only path to Programmed.
	c := newTestXDSController(t)
	envoy := openEnvoyStream(c, "node-1")
	ctx := context.Background()
	good := testResources()
	goodVersion := mustHash(t, good)
	bad := testResources()
	bad["type.googleapis.com/not.a.real.Type"] = []envoyproxytypes.Resource{&clusterv3.Cluster{Name: "bogus"}}

	if _, err := c.applyXDSConfig(ctx, "node-1", "default/gw", good); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	envoy.ackAll(goodVersion)
	drainQueue(c)

	if _, err := c.applyXDSConfig(ctx, "node-1", "default/gw", bad); err == nil {
		t.Fatal("expected the snapshot push to fail for an unknown resource type")
	}

	// Revert to the config Envoy still holds; no xDS requests follow because
	// the cache does not respond when request and snapshot versions match.
	pending, err := c.applyXDSConfig(ctx, "node-1", "default/gw", good)
	if err != nil || pending {
		t.Fatalf("revert to the version Envoy holds should be programmed, got err=%v pending=%v", err, pending)
	}
}

func Test_applyXDSConfig_ackBeforeFirstSync(t *testing.T) {
	// After a controller restart Envoy reconnects already holding the current
	// configuration and reports its version before any gateway sync has
	// registered state.
	c := newTestXDSController(t)
	envoy := openEnvoyStream(c, "node-1")
	ctx := context.Background()
	resources := testResources()
	version := mustHash(t, resources)

	envoy.ackAll(version)
	if keys := drainQueue(c); len(keys) != 0 {
		t.Errorf("requests for an unregistered node should not requeue anything, got %v", keys)
	}

	pending, err := c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
	if err != nil || pending {
		t.Fatalf("apply after restart with matching ACKs should be programmed immediately, got err=%v pending=%v", err, pending)
	}
}

func Test_forgetXDSNode(t *testing.T) {
	c := newTestXDSController(t)
	envoy := openEnvoyStream(c, "node-1")
	ctx := context.Background()
	resources := testResources()
	version := mustHash(t, resources)

	if _, err := c.applyXDSConfig(ctx, "node-1", "default/gw", resources); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	c.forgetXDSNode("node-1")

	// A new Envoy for the node must not be served the old version before the
	// next sync makes it current again.
	if snapshot, err := c.xdscache.GetSnapshot("node-1"); err == nil {
		t.Errorf("forgetting the node should drop its snapshot, still serving version %s",
			snapshot.GetVersion(resourcev3.ClusterType))
	}

	// Requests for a forgotten node must not requeue the deleted gateway.
	envoy.ack(resourcev3.RouteType, version)
	if keys := drainQueue(c); len(keys) != 0 {
		t.Errorf("requests after forgetXDSNode should not requeue, got %v", keys)
	}
}

func Test_applyXDSConfig_containerRecreate(t *testing.T) {
	c := newTestXDSController(t)
	envoy := openEnvoyStream(c, "node-1")
	ctx := context.Background()
	resources := testResources()
	version := mustHash(t, resources)

	if _, err := c.applyXDSConfig(ctx, "node-1", "default/gw", resources); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	envoy.ackAll(version)
	drainQueue(c)
	if pending, err := c.applyXDSConfig(ctx, "node-1", "default/gw", resources); err != nil || pending {
		t.Fatalf("precondition: config should be programmed, got err=%v pending=%v", err, pending)
	}

	// The container is recreated (ensureGatewayContainer runs before
	// applyXDSConfig in the same sync).
	c.forgetXDSNode("node-1")
	pending, err := c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
	if err != nil || !pending {
		t.Fatalf("after a container recreate the config must be pending again, got err=%v pending=%v", err, pending)
	}

	// The new Envoy connects with nothing, receives the snapshot and ACKs it.
	envoy.ackAll(version)
	if keys := drainQueue(c); len(keys) != 1 || keys[0] != "default/gw" {
		t.Errorf("the new Envoy's full ACK should requeue the gateway once, got %v", keys)
	}
	pending, err = c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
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
	c := newTestXDSController(t)
	envoy := openEnvoyStream(c, "node-1")
	ctx := context.Background()
	resources := testResources()
	version := mustHash(t, resources)

	if _, err := c.applyXDSConfig(ctx, "node-1", "default/gw", resources); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	envoy.ack(resourcev3.ClusterType, version)

	envoy.nack(resourcev3.ListenerType, version, "", "lds-0", "bad listener")
	if keys := drainQueue(c); len(keys) != 1 || keys[0] != "default/gw" {
		t.Errorf("first NACK should requeue the gateway once, got %v", keys)
	}
	envoy.nack(resourcev3.RouteType, version, "", "rds-0", "bad route")
	if keys := drainQueue(c); len(keys) != 1 || keys[0] != "default/gw" {
		t.Errorf("a second type's NACK should requeue the gateway once, got %v", keys)
	}

	// The NACK storm repeats both complaints under fresh nonces; nothing
	// changed, so no requeues.
	for i := 0; i < 3; i++ {
		envoy.nack(resourcev3.ListenerType, version, "", fmt.Sprintf("lds-%d", i+1), "bad listener")
		envoy.nack(resourcev3.RouteType, version, "", fmt.Sprintf("rds-%d", i+1), "bad route")
	}
	if keys := drainQueue(c); len(keys) != 0 {
		t.Errorf("repeated alternating NACKs must not requeue the gateway, got %v", keys)
	}

	pending, err := c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
	if err == nil || !strings.Contains(err.Error(), "bad listener") || !strings.Contains(err.Error(), "bad route") {
		t.Fatalf("the error should report both rejecting types, got err=%v", err)
	}
	if pending {
		t.Errorf("NACKed apply should not be pending")
	}

	// LDS recovers and ACKs the current version: its complaint is dropped and
	// the gateway requeued so the status narrows to the remaining error.
	envoy.ack(resourcev3.ListenerType, version)
	if keys := drainQueue(c); len(keys) != 1 || keys[0] != "default/gw" {
		t.Errorf("a recovering type should requeue the gateway once, got %v", keys)
	}
	_, err = c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
	if err == nil || strings.Contains(err.Error(), "bad listener") || !strings.Contains(err.Error(), "bad route") {
		t.Fatalf("the error should only report the still-rejecting type, got err=%v", err)
	}
}

func Test_applyXDSConfig_nackOfCurrentVersionResend(t *testing.T) {
	// A Gateway with two listeners: with non-ADS subscriptions Envoy can ACK an
	// RDS response naming only the first route — setting its RDS version_info
	// to the current version — and then subscribe to the second route. The
	// cache re-responds with the SAME version, and Envoy's NACK of that
	// response carries version_info equal to the current version. The NACK
	// rejects the current configuration and must gate Programmed; nothing
	// arrives later to correct the record, because the cache has already
	// marked both routes as returned and goes silent.
	c := newTestXDSController(t)
	envoy := openEnvoyStream(c, "node-1")
	ctx := context.Background()
	resources := testResources()
	resources[resourcev3.RouteType] = []envoyproxytypes.Resource{
		&routev3.RouteConfiguration{Name: "route-80"},
		&routev3.RouteConfiguration{Name: "route-8080"},
	}
	version := mustHash(t, resources)

	if _, err := c.applyXDSConfig(ctx, "node-1", "default/gw", resources); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	envoy.ackAll(version)
	drainQueue(c)
	if pending, err := c.applyXDSConfig(ctx, "node-1", "default/gw", resources); err != nil || pending {
		t.Fatalf("precondition: config should be programmed, got err=%v pending=%v", err, pending)
	}

	// Envoy subscribes to the second route; the cache responds again under the
	// same version and Envoy rejects it, still reporting the current version.
	envoy.nack(resourcev3.RouteType, version, version, "rds-resend", "bad route-8080")
	if keys := drainQueue(c); len(keys) != 1 || keys[0] != "default/gw" {
		t.Errorf("a NACK of the current version should requeue the gateway once, got %v", keys)
	}
	_, err := c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
	if err == nil || !strings.Contains(err.Error(), "bad route-8080") {
		t.Fatalf("a NACK of the current version must surface even when version_info matches it, got err=%v", err)
	}

	// A reconnecting Envoy replays the rejection under a fresh nonce; nothing
	// changed, so no requeue.
	envoy.nack(resourcev3.RouteType, version, version, "rds-resend-2", "bad route-8080")
	if keys := drainQueue(c); len(keys) != 0 {
		t.Errorf("a repeated identical NACK should not requeue the gateway, got %v", keys)
	}
}

func Test_applyXDSConfig_staleNACKOnDroppedType(t *testing.T) {
	// The Gateway loses its listeners, so RDS drops out of the required set.
	// An in-flight RDS NACK from the previous version, delivered after CDS and
	// LDS already completed the new version's ACK set, must not be recorded:
	// no RDS traffic ever follows to clear it, and the error would wedge
	// Programmed=False on a healthy gateway.
	c := newTestXDSController(t)
	envoy := openEnvoyStream(c, "node-1")
	ctx := context.Background()
	withRoutes := testResources()
	withRoutesVersion := mustHash(t, withRoutes)
	clustersOnly := map[resourcev3.Type][]envoyproxytypes.Resource{
		resourcev3.ClusterType: {&clusterv3.Cluster{Name: "cluster-a"}},
	}
	clustersOnlyVersion := mustHash(t, clustersOnly)

	if _, err := c.applyXDSConfig(ctx, "node-1", "default/gw", withRoutes); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	envoy.ack(resourcev3.ClusterType, withRoutesVersion)
	envoy.ack(resourcev3.ListenerType, withRoutesVersion)
	envoy.nack(resourcev3.RouteType, withRoutesVersion, "", "rds-v1", "bad regex")
	drainQueue(c)

	// The listeners are removed; CDS and LDS confirm the new version.
	if _, err := c.applyXDSConfig(ctx, "node-1", "default/gw", clustersOnly); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	envoy.ack(resourcev3.ClusterType, clustersOnlyVersion)
	envoy.ack(resourcev3.ListenerType, clustersOnlyVersion)
	drainQueue(c)

	// The cache's resend of the old RDS snapshot was still in flight; Envoy's
	// NACK of it arrives last.
	envoy.request(resourcev3.RouteType, "", "rds-v1", "bad regex")
	if keys := drainQueue(c); len(keys) != 0 {
		t.Errorf("a stale NACK on a dropped type should not requeue the gateway, got %v", keys)
	}
	pending, err := c.applyXDSConfig(ctx, "node-1", "default/gw", clustersOnly)
	if err != nil || pending {
		t.Fatalf("a stale NACK on a dropped type must not gate Programmed, got err=%v pending=%v", err, pending)
	}
}

func Test_applyXDSConfig_nackBeforeFirstSync(t *testing.T) {
	// Envoy reconnects after a controller restart and NACKs a response (e.g. a
	// stale snapshot) before any sync has registered state: with no version to
	// attribute it to, the NACK must be ignored rather than read as an
	// acknowledgement of the current (still unknown) configuration.
	c := newTestXDSController(t)
	envoy := openEnvoyStream(c, "node-1")
	ctx := context.Background()
	resources := testResources()

	envoy.nack(resourcev3.RouteType, "stale-version", "", "rds-stale", "stale snapshot bad")
	if keys := drainQueue(c); len(keys) != 0 {
		t.Errorf("a NACK before the first sync should not requeue anything, got %v", keys)
	}

	pending, err := c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
	if err != nil || !pending {
		t.Fatalf("the first sync should push and report pending without error, got err=%v pending=%v", err, pending)
	}
}

func Test_streamCloseDropsTracking(t *testing.T) {
	// Stream IDs are never reused, so the tracking entries of a closed stream
	// can only leak; the close callback must drop them.
	c := newTestXDSController(t)
	envoy := openEnvoyStream(c, "node-1")

	envoy.respond(resourcev3.RouteType, "v1", "rds-1")
	envoy.ack(resourcev3.RouteType, "v1")
	envoy.close()

	envoy.cb.mu.Lock()
	defer envoy.cb.mu.Unlock()
	if len(envoy.cb.responses) != 0 {
		t.Errorf("closing the stream should drop its response tracking, got %v", envoy.cb.responses)
	}
}

func Test_applyXDSConfig_staleNACKKeepsRejection(t *testing.T) {
	// A Gateway with two listeners: Envoy holds the current version for the
	// first route and rejects the second. A stale NACK, whose version_info
	// also names the current version, must not clear the live rejection: no
	// NACK shows that the type is clean.
	c := newTestXDSController(t)
	envoy := openEnvoyStream(c, "node-1")
	ctx := context.Background()
	resources := testResources()
	resources[resourcev3.RouteType] = []envoyproxytypes.Resource{
		&routev3.RouteConfiguration{Name: "route-80"},
		&routev3.RouteConfiguration{Name: "route-8080"},
	}
	version := mustHash(t, resources)

	if _, err := c.applyXDSConfig(ctx, "node-1", "default/gw", resources); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	envoy.respond(resourcev3.RouteType, version, "rds-1")
	envoy.ackAll(version)
	envoy.nack(resourcev3.RouteType, version, version, "rds-2", "bad route-8080")
	drainQueue(c)

	// A NACK answering the superseded response arrives late.
	envoy.request(resourcev3.RouteType, version, "rds-1", "bad route-8080")
	if keys := drainQueue(c); len(keys) != 0 {
		t.Errorf("a stale NACK should not requeue the gateway, got %v", keys)
	}
	_, err := c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
	if err == nil || !strings.Contains(err.Error(), "bad route-8080") {
		t.Fatalf("a stale NACK must not clear the live rejection, got err=%v", err)
	}
}

func Test_applyXDSConfig_supersededStream(t *testing.T) {
	// Envoy reconnects and confirms the current version on the new stream.
	// A request still in flight on the old stream, reporting what Envoy held
	// before, must not overwrite that confirmation: the cache does not
	// respond to a node already holding the current version, so nothing would
	// ever correct the record and the gateway would stay pending.
	tests := []struct {
		name         string
		errMessage   string
		closeCurrent bool
	}{
		{name: "delayed ACK"},
		{name: "delayed NACK", errMessage: "bad regex"},
		{name: "delayed ACK after newer stream closes", closeCurrent: true},
		{name: "delayed NACK after newer stream closes", errMessage: "bad regex", closeCurrent: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newTestXDSController(t)
			old := openEnvoyStream(c, "node-1")
			ctx := context.Background()
			resources := testResources()
			version := mustHash(t, resources)

			if _, err := c.applyXDSConfig(ctx, "node-1", "default/gw", resources); err != nil {
				t.Fatalf("unexpected apply error: %v", err)
			}
			old.respond(resourcev3.RouteType, version, "rds-old")
			current := old.reconnect()
			current.ackAll(version)
			drainQueue(c)
			if tt.closeCurrent {
				current.close()
			}

			old.request(resourcev3.RouteType, "", "rds-old", tt.errMessage)
			if keys := drainQueue(c); len(keys) != 0 {
				t.Errorf("a request from a superseded stream should not requeue the gateway, got %v", keys)
			}
			pending, err := c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
			if err != nil || pending {
				t.Fatalf("a superseded stream must not undo the confirmation, got err=%v pending=%v", err, pending)
			}
		})
	}
}

func Test_applyXDSConfig_reconnectKeepsRejection(t *testing.T) {
	// Envoy rejected the current version and keeps the previous one. When it
	// reconnects, its initial request reports the previous version; that is
	// no verdict on the current version, so the rejection stands until Envoy
	// answers the resent configuration.
	c := newTestXDSController(t)
	envoy := openEnvoyStream(c, "node-1")
	ctx := context.Background()
	previous := testResources()
	previousVersion := mustHash(t, previous)
	current := testResources()
	current[resourcev3.RouteType] = []envoyproxytypes.Resource{&routev3.RouteConfiguration{Name: "route-81"}}
	currentVersion := mustHash(t, current)

	if _, err := c.applyXDSConfig(ctx, "node-1", "default/gw", previous); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	envoy.ackAll(previousVersion)
	if _, err := c.applyXDSConfig(ctx, "node-1", "default/gw", current); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	envoy.nack(resourcev3.RouteType, currentVersion, previousVersion, "rds-1", "bad regex")
	drainQueue(c)

	envoy.reconnect().ack(resourcev3.RouteType, previousVersion)
	if keys := drainQueue(c); len(keys) != 0 {
		t.Errorf("a reconnect reporting the previous version should not requeue the gateway, got %v", keys)
	}
	_, err := c.applyXDSConfig(ctx, "node-1", "default/gw", current)
	if err == nil || !strings.Contains(err.Error(), "bad regex") {
		t.Fatalf("a reconnect must not clear the rejection of the current version, got err=%v", err)
	}
}

func Test_applyXDSConfig_restartedEnvoyOnNewStream(t *testing.T) {
	// A restarted Envoy holds nothing and says so on its new stream; unlike a
	// report from a superseded stream, that one counts.
	c := newTestXDSController(t)
	envoy := openEnvoyStream(c, "node-1")
	ctx := context.Background()
	resources := testResources()
	version := mustHash(t, resources)

	if _, err := c.applyXDSConfig(ctx, "node-1", "default/gw", resources); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	envoy.ackAll(version)
	drainQueue(c)

	envoy.reconnect().ack(resourcev3.RouteType, "")
	pending, err := c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
	if err != nil || !pending {
		t.Fatalf("a restarted Envoy holding nothing must make the config pending, got err=%v pending=%v", err, pending)
	}
}

func Test_applyXDSConfig_emptyPushThenRecreate(t *testing.T) {
	c := newTestXDSController(t)
	envoy := openEnvoyStream(c, "node-1")
	ctx := context.Background()
	resources := testResources()
	version := mustHash(t, resources)

	if _, err := c.applyXDSConfig(ctx, "node-1", "default/gw", resources); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	envoy.ackAll(version)
	drainQueue(c)

	// The gateway is deleted: deleteGatewayResources pushes the empty
	// configuration, but the container delete fails, so the node is not
	// forgotten.
	emptyResources := map[resourcev3.Type][]envoyproxytypes.Resource{
		resourcev3.ListenerType: {},
		resourcev3.RouteType:    {},
		resourcev3.ClusterType:  {},
		resourcev3.EndpointType: {},
	}
	emptyVersion := mustHash(t, emptyResources)
	if _, err := c.applyXDSConfig(ctx, "node-1", "", emptyResources); err != nil {
		t.Fatalf("unexpected apply error for the empty configuration: %v", err)
	}
	envoy.ack(resourcev3.ClusterType, emptyVersion)
	envoy.ack(resourcev3.ListenerType, emptyVersion)
	if keys := drainQueue(c); len(keys) != 0 {
		t.Errorf("deprogramming a deleted gateway should not requeue it, got %v", keys)
	}

	// The gateway is recreated with the same spec while the old container
	// still runs: the configuration must be pushed again.
	pending, err := c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
	if err != nil || !pending {
		t.Fatalf("the recreated gateway must wait for Envoy, got err=%v pending=%v", err, pending)
	}
	snapshot, err := c.xdscache.GetSnapshot("node-1")
	if err != nil {
		t.Fatalf("no snapshot for the node: %v", err)
	}
	if got := snapshot.GetVersion(resourcev3.ListenerType); got != version {
		t.Fatalf("the cache still holds version %q, want the configuration %q pushed again", got, version)
	}

	envoy.ackAll(version)
	drainQueue(c)
	pending, err = c.applyXDSConfig(ctx, "node-1", "default/gw", resources)
	if err != nil || pending {
		t.Fatalf("config should be programmed once Envoy ACKs it again, got err=%v pending=%v", err, pending)
	}
}

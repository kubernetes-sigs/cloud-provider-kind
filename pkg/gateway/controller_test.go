package gateway

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	fcache "k8s.io/client-go/tools/cache/testing"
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

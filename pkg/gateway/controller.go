/*
Copyright 2024 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/protobuf/proto"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	clusterv3service "github.com/envoyproxy/go-control-plane/envoy/service/cluster/v3"
	discoveryv3 "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	endpointv3 "github.com/envoyproxy/go-control-plane/envoy/service/endpoint/v3"
	listenerv3service "github.com/envoyproxy/go-control-plane/envoy/service/listener/v3"
	routev3service "github.com/envoyproxy/go-control-plane/envoy/service/route/v3"
	runtimev3 "github.com/envoyproxy/go-control-plane/envoy/service/runtime/v3"
	secretv3 "github.com/envoyproxy/go-control-plane/envoy/service/secret/v3"
	envoyproxytypes "github.com/envoyproxy/go-control-plane/pkg/cache/types"
	cachev3 "github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	resourcev3 "github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	serverv3 "github.com/envoyproxy/go-control-plane/pkg/server/v3"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	corev1informers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/cloud-provider-kind/pkg/config"
	"sigs.k8s.io/cloud-provider-kind/pkg/tunnels"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewayclient "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned"
	gatewayinformers "sigs.k8s.io/gateway-api/pkg/client/informers/externalversions/apis/v1"
	gatewaylisters "sigs.k8s.io/gateway-api/pkg/client/listers/apis/v1"
)

const (
	controllerName = "kind.sigs.k8s.io/gateway-controller"
	GWClassName    = "cloud-provider-kind"
	maxRetries     = 5
	workers        = 5
)

const (
	grpcKeepaliveTime        = 30 * time.Second
	grpcKeepaliveTimeout     = 5 * time.Second
	grpcKeepaliveMinTime     = 30 * time.Second
	grpcMaxConcurrentStreams = 1000000
)

type ControllerError struct {
	Reason  string
	Message string
}

// Error implements the error interface.
func (e *ControllerError) Error() string {
	return e.Message
}

type Controller struct {
	clusterName       string
	clusterNameserver string

	client   kubernetes.Interface
	gwClient gatewayclient.Interface

	namespaceLister       corev1listers.NamespaceLister
	namespaceListerSynced cache.InformerSynced

	serviceLister       corev1listers.ServiceLister
	serviceListerSynced cache.InformerSynced

	secretLister       corev1listers.SecretLister
	secretListerSynced cache.InformerSynced

	gatewayClassLister       gatewaylisters.GatewayClassLister
	gatewayClassListerSynced cache.InformerSynced

	gatewayLister       gatewaylisters.GatewayLister
	gatewayListerSynced cache.InformerSynced
	gatewayqueue        workqueue.TypedRateLimitingInterface[string]

	httprouteLister       gatewaylisters.HTTPRouteLister
	httprouteListerSynced cache.InformerSynced

	grpcrouteLister       gatewaylisters.GRPCRouteLister
	grpcrouteListerSynced cache.InformerSynced

	referenceGrantLister       gatewaylisters.ReferenceGrantLister
	referenceGrantListerSynced cache.InformerSynced

	xdscache        cachev3.SnapshotCache
	xdsserver       serverv3.Server
	xdsLocalAddress string
	xdsLocalPort    int
	xdsStateMu      sync.Mutex
	xdsState        map[string]*xdsNodeState

	tunnelManager *tunnels.TunnelManager
}

func New(
	clusterName string,
	client *kubernetes.Clientset,
	gwClient *gatewayclient.Clientset,
	namespaceInformer corev1informers.NamespaceInformer,
	serviceInformer corev1informers.ServiceInformer,
	secretInformer corev1informers.SecretInformer,
	gatewayClassInformer gatewayinformers.GatewayClassInformer,
	gatewayInformer gatewayinformers.GatewayInformer,
	httprouteInformer gatewayinformers.HTTPRouteInformer,
	grpcrouteInformer gatewayinformers.GRPCRouteInformer,
	referenceGrantInformer gatewayinformers.ReferenceGrantInformer,
) (*Controller, error) {
	c := &Controller{
		clusterName:              clusterName,
		client:                   client,
		namespaceLister:          namespaceInformer.Lister(),
		namespaceListerSynced:    namespaceInformer.Informer().HasSynced,
		serviceLister:            serviceInformer.Lister(),
		serviceListerSynced:      serviceInformer.Informer().HasSynced,
		secretLister:             secretInformer.Lister(),
		secretListerSynced:       secretInformer.Informer().HasSynced,
		gwClient:                 gwClient,
		gatewayClassLister:       gatewayClassInformer.Lister(),
		gatewayClassListerSynced: gatewayClassInformer.Informer().HasSynced,
		gatewayLister:            gatewayInformer.Lister(),
		gatewayListerSynced:      gatewayInformer.Informer().HasSynced,
		gatewayqueue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[string](),
			workqueue.TypedRateLimitingQueueConfig[string]{Name: "gateway"},
		),
		httprouteLister:            httprouteInformer.Lister(),
		httprouteListerSynced:      httprouteInformer.Informer().HasSynced,
		grpcrouteLister:            grpcrouteInformer.Lister(),
		grpcrouteListerSynced:      grpcrouteInformer.Informer().HasSynced,
		referenceGrantLister:       referenceGrantInformer.Lister(),
		referenceGrantListerSynced: referenceGrantInformer.Informer().HasSynced,
		xdsState:                   make(map[string]*xdsNodeState),
	}
	_, err := gatewayClassInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
			if err == nil {
				c.syncGatewayClass(key)
			}
		},
		UpdateFunc: func(oldObj, newObj interface{}) {
			key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(newObj)
			if err == nil {
				c.syncGatewayClass(key)
			}
		},
		DeleteFunc: func(obj interface{}) {
			key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
			if err == nil {
				c.syncGatewayClass(key)
			}
		},
	})
	if err != nil {
		return nil, err
	}

	_, err = gatewayInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			gw := obj.(*gatewayv1.Gateway)
			if !c.isOurGateway(gw) {
				return
			}
			key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
			if err == nil {
				c.gatewayqueue.Add(key)
			}
		},
		UpdateFunc: func(oldObj, newObj interface{}) {
			gw := newObj.(*gatewayv1.Gateway)
			if !c.isOurGateway(gw) {
				return
			}
			key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(newObj)
			if err == nil {
				c.gatewayqueue.Add(key)
			}
		},
		DeleteFunc: func(obj interface{}) {
			gw, ok := obj.(*gatewayv1.Gateway)
			if !ok {
				tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
				if !ok {
					runtime.HandleError(fmt.Errorf("couldn't get object from tombstone %#v", obj))
					return
				}
				gw, ok = tombstone.Obj.(*gatewayv1.Gateway)
				if !ok {
					runtime.HandleError(fmt.Errorf("tombstone contained object that is not a Gateway: %#v", obj))
					return
				}
			}
			if !c.isOurGateway(gw) {
				return
			}
			key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
			if err == nil {
				c.gatewayqueue.Add(key)
			}
		},
	})
	if err != nil {
		return nil, err
	}

	_, err = httprouteInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			httproute := obj.(*gatewayv1.HTTPRoute)
			c.processGateways(httproute.Spec.ParentRefs, httproute.Namespace)
		},
		UpdateFunc: func(oldObj, newObj interface{}) {
			oldHTTPRoute := oldObj.(*gatewayv1.HTTPRoute)
			newHTTPRoute := newObj.(*gatewayv1.HTTPRoute)
			c.processGateways(append(oldHTTPRoute.Spec.ParentRefs, newHTTPRoute.Spec.ParentRefs...), newHTTPRoute.Namespace)
		},
		DeleteFunc: func(obj interface{}) {
			httproute, ok := obj.(*gatewayv1.HTTPRoute)
			if !ok {
				tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
				if !ok {
					runtime.HandleError(fmt.Errorf("couldn't get object from tombstone %#v", obj))
					return
				}
				httproute, ok = tombstone.Obj.(*gatewayv1.HTTPRoute)
				if !ok {
					runtime.HandleError(fmt.Errorf("tombstone contained object that is not a HTTPRoute: %#v", obj))
					return
				}
			}
			c.processGateways(httproute.Spec.ParentRefs, httproute.Namespace)
		},
	})
	if err != nil {
		return nil, err
	}

	_, err = grpcrouteInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			grpcroute := obj.(*gatewayv1.GRPCRoute)
			c.processGateways(grpcroute.Spec.ParentRefs, grpcroute.Namespace)
		},
		UpdateFunc: func(oldObj, newObj interface{}) {
			oldGRPCRoute := oldObj.(*gatewayv1.GRPCRoute)
			newGRPCRoute := newObj.(*gatewayv1.GRPCRoute)
			c.processGateways(append(oldGRPCRoute.Spec.ParentRefs, newGRPCRoute.Spec.ParentRefs...), newGRPCRoute.Namespace)
		},
		DeleteFunc: func(obj interface{}) {
			grpcroute, ok := obj.(*gatewayv1.GRPCRoute)
			if !ok {
				tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
				if !ok {
					runtime.HandleError(fmt.Errorf("couldn't get object from tombstone %#v", obj))
					return
				}
				grpcroute, ok = tombstone.Obj.(*gatewayv1.GRPCRoute)
				if !ok {
					runtime.HandleError(fmt.Errorf("tombstone contained object that is not a GRPCRoute: %#v", obj))
					return
				}
			}
			c.processGateways(grpcroute.Spec.ParentRefs, grpcroute.Namespace)
		},
	})
	if err != nil {
		return nil, err
	}

	_, err = referenceGrantInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    c.processReferenceGrant,
		UpdateFunc: func(old, new interface{}) { c.processReferenceGrant(new) },
		DeleteFunc: c.processReferenceGrant,
	})
	if err != nil {
		return nil, err
	}

	if config.DefaultConfig.LoadBalancerConnectivity == config.Tunnel {
		c.tunnelManager = tunnels.NewTunnelManager()
	}

	return c, nil
}

func (c *Controller) Init(ctx context.Context) error {
	defer runtime.HandleCrashWithContext(ctx)

	klog.Info("Waiting for gateway informer caches to sync")
	if !cache.WaitForNamedCacheSync(controllerName, ctx.Done(),
		c.gatewayClassListerSynced,
		c.gatewayListerSynced,
		c.httprouteListerSynced,
		c.grpcrouteListerSynced,
		c.namespaceListerSynced,
		c.serviceListerSynced,
		c.secretListerSynced,
		c.referenceGrantListerSynced,
	) {
		return fmt.Errorf("timed out waiting for caches to sync")
	}

	kindGwClass := gatewayv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: GWClassName,
		},
		Spec: gatewayv1.GatewayClassSpec{
			ControllerName: controllerName,
			Description:    ptr.To("cloud-provider-kind gateway API"),
		},
	}

	_, err := c.gwClient.GatewayV1().GatewayClasses().Get(ctx, GWClassName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = c.gwClient.GatewayV1().GatewayClasses().Create(ctx, &kindGwClass, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("failed to create cloud-provider-kind GatewayClass: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("failed to get cloud-provider-kind GatewayClass: %w", err)
	}

	// This is kind/kubeadm specific as it uses kube-system/kube-dns as the nameserver
	err = wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 10*time.Second, true, func(ctx context.Context) (bool, error) {
		svc, err := c.serviceLister.Services(metav1.NamespaceSystem).Get("kube-dns")
		if err != nil {
			return false, nil
		}
		if svc.Spec.ClusterIP == "" {
			return false, nil
		}
		c.clusterNameserver = svc.Spec.ClusterIP
		return true, nil
	})

	if err != nil {
		return fmt.Errorf("failed to get kube-dns service: %w", err)
	}
	return nil
}

func (c *Controller) syncGatewayClass(key string) {
	startTime := time.Now()
	klog.V(2).Infof("Started syncing gatewayclass %q (%v)", key, time.Since(startTime))
	defer func() {
		klog.V(2).Infof("Finished syncing gatewayclass %q (%v)", key, time.Since(startTime))
	}()

	gwc, err := c.gatewayClassLister.Get(key)
	if err != nil {
		if apierrors.IsNotFound(err) {
			klog.V(2).Infof("GatewayClass %q has been deleted", key)
		}
		return
	}

	// We only care about the GatewayClass that matches our controller name.
	if gwc.Spec.ControllerName != controllerName {
		return
	}

	newGwc := gwc.DeepCopy()
	// Set the "Accepted" condition to True and update the observedGeneration.
	meta.SetStatusCondition(&newGwc.Status.Conditions, metav1.Condition{
		Type:               string(gatewayv1.GatewayClassConditionStatusAccepted),
		Status:             metav1.ConditionTrue,
		Reason:             string(gatewayv1.GatewayClassReasonAccepted),
		Message:            "GatewayClass is accepted by this controller.",
		ObservedGeneration: gwc.Generation,
	})
	// Advertise the features this controller supports (GEP-2162).
	newGwc.Status.SupportedFeatures = supportedFeaturesForChannel(config.DefaultConfig.GatewayReleaseChannel)

	// Update the status on the API server.
	if _, err := c.gwClient.GatewayV1().GatewayClasses().UpdateStatus(context.Background(), newGwc, metav1.UpdateOptions{}); err != nil {
		klog.Errorf("failed to update gatewayclass status: %v", err)
	}
}

func (c *Controller) Run(ctx context.Context) error {
	logger := klog.FromContext(ctx).WithName("gateway")
	ctx = klog.NewContext(ctx, logger)
	defer runtime.HandleCrashWithContext(ctx)

	logger.Info("Starting Envoy proxy controller")
	c.xdscache = cachev3.NewSnapshotCache(false, cachev3.IDHash{}, nil)
	c.xdsserver = serverv3.NewServer(ctx, c.xdscache, newXDSCallbacks(c))

	var grpcOptions []grpc.ServerOption
	grpcOptions = append(grpcOptions,
		grpc.MaxConcurrentStreams(grpcMaxConcurrentStreams),
		grpc.KeepaliveParams(keepalive.ServerParameters{
			Time:    grpcKeepaliveTime,
			Timeout: grpcKeepaliveTimeout,
		}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             grpcKeepaliveMinTime,
			PermitWithoutStream: true,
		}),
	)
	grpcServer := grpc.NewServer(grpcOptions...)

	discoveryv3.RegisterAggregatedDiscoveryServiceServer(grpcServer, c.xdsserver)
	endpointv3.RegisterEndpointDiscoveryServiceServer(grpcServer, c.xdsserver)
	clusterv3service.RegisterClusterDiscoveryServiceServer(grpcServer, c.xdsserver)
	routev3service.RegisterRouteDiscoveryServiceServer(grpcServer, c.xdsserver)
	listenerv3service.RegisterListenerDiscoveryServiceServer(grpcServer, c.xdsserver)
	secretv3.RegisterSecretDiscoveryServiceServer(grpcServer, c.xdsserver)
	runtimev3.RegisterRuntimeDiscoveryServiceServer(grpcServer, c.xdsserver)

	address, err := GetControlPlaneAddress()
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", fmt.Sprintf("%s:0", address))
	if err != nil {
		return err
	}
	defer listener.Close()

	addr := listener.Addr()
	tcpAddr, ok := addr.(*net.TCPAddr)
	if !ok {
		return fmt.Errorf("could not assert listener address to TCPAddr: %s", addr.String())
	}

	c.xdsLocalAddress = address
	c.xdsLocalPort = tcpAddr.Port
	go func() {
		logger.Info(
			"XDS management server listening",
			"address", c.xdsLocalAddress,
			"port", c.xdsLocalPort)
		if err = grpcServer.Serve(listener); err != nil {
			logger.Error(err, "gRPC server error:")
		}
		grpcServer.Stop()
	}()

	defer c.gatewayqueue.ShutDown()
	logger.Info("Starting Gateway API controller")

	for i := 0; i < workers; i++ {
		go wait.UntilWithContext(ctx, c.runGatewayWorker, time.Second)
	}

	<-ctx.Done()
	logger.Info("Stopping Gateway API controller")
	return nil
}

func (c *Controller) processGateways(references []gatewayv1.ParentReference, localNamespace string) {
	gatewaysToEnqueue := make(map[string]struct{})
	for _, ref := range references {
		if (ref.Group != nil && string(*ref.Group) != gatewayv1.GroupName) ||
			(ref.Kind != nil && string(*ref.Kind) != "Gateway") {
			continue
		}
		namespace := localNamespace
		if ref.Namespace != nil {
			namespace = string(*ref.Namespace)
		}
		key := namespace + "/" + string(ref.Name)
		gatewaysToEnqueue[key] = struct{}{}
	}

	for key := range gatewaysToEnqueue {
		c.gatewayqueue.Add(key)
	}
}

// processReferenceGrant finds all Gateways that may be affected by a change to a
// ReferenceGrant and enqueues them for reconciliation. This function handles grants
// for both cross-namespace BackendRefs (from Routes) and cross-namespace
// SecretRefs (from Gateways).
func (c *Controller) processReferenceGrant(obj interface{}) {
	grant, ok := obj.(*gatewayv1.ReferenceGrant)
	if !ok {
		tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
		if !ok {
			klog.Errorf("error decoding object, invalid type")
			return
		}
		grant, ok = tombstone.Obj.(*gatewayv1.ReferenceGrant)
		if !ok {
			klog.Errorf("error decoding object tombstone, invalid type")
			return
		}
	}

	gatewaysToEnqueue := make(map[string]struct{})
	// The ReferenceGrant lives in the namespace of the resource being referenced (the "To" side).
	targetNamespace := grant.Namespace

	// Check for Grants allowing Routes to reference Services
	for _, from := range grant.Spec.From {
		// As the controller supports more route types, they should be added here.
		if !CloudProviderSupportedKinds.Has(from.Kind) {
			continue
		}

		// Check if the grant allows references TO a Service.
		isServiceGrant := false
		for _, to := range grant.Spec.To {
			if to.Kind == "Service" {
				isServiceGrant = true
				break
			}
		}
		if !isServiceGrant {
			continue
		}

		// Find all routes in the "From" namespace that could be affected.
		httpRoutes, err := c.httprouteLister.HTTPRoutes(string(from.Namespace)).List(labels.Everything())
		if err != nil {
			klog.Errorf("Failed to list HTTPRoutes in namespace %s: %v", from.Namespace, err)
			continue
		}

		for _, route := range httpRoutes {
			if routeReferencesBackendInNamespace(route, targetNamespace) {
				// This route is affected. Find its parent Gateways and add them to the queue.
				for _, parentRef := range route.Spec.ParentRefs {
					if (parentRef.Group != nil && string(*parentRef.Group) != gatewayv1.GroupName) ||
						(parentRef.Kind != nil && string(*parentRef.Kind) != "Gateway") {
						continue
					}
					gwNamespace := route.Namespace
					if parentRef.Namespace != nil {
						gwNamespace = string(*parentRef.Namespace)
					}
					key := gwNamespace + "/" + string(parentRef.Name)
					gatewaysToEnqueue[key] = struct{}{}
				}
			}
		}
	}

	// Check for Grants allowing Gateways to reference Secrets
	for _, from := range grant.Spec.From {
		// We are looking for grants FROM Gateways.
		if from.Group != gatewayv1.GroupName || from.Kind != "Gateway" {
			continue
		}

		// Check if the grant allows references TO a Secret.
		isSecretGrant := false
		for _, to := range grant.Spec.To {
			if to.Kind == "Secret" {
				isSecretGrant = true
				break
			}
		}
		if !isSecretGrant {
			continue
		}

		// Find all Gateways in the "From" namespace that could be affected.
		gateways, err := c.gatewayLister.Gateways(string(from.Namespace)).List(labels.Everything())
		if err != nil {
			klog.Errorf("Failed to list Gateways in namespace %s: %v", from.Namespace, err)
			continue
		}

		for _, gw := range gateways {
			if gatewayReferencesSecretInNamespace(gw, targetNamespace) {
				// This Gateway is affected. Add it to the queue.
				key := gw.Namespace + "/" + gw.Name
				gatewaysToEnqueue[key] = struct{}{}
			}
		}
	}

	// Enqueue all unique Gateways that were found to be affected.
	for key := range gatewaysToEnqueue {
		c.gatewayqueue.Add(key)
	}
}

// routeReferencesBackendInNamespace is a helper to check if an HTTPRoute has a backendRef
// pointing to the specified namespace.
func routeReferencesBackendInNamespace(route *gatewayv1.HTTPRoute, namespace string) bool {
	for _, rule := range route.Spec.Rules {
		for _, backendRef := range rule.BackendRefs {
			backendNamespace := route.Namespace
			if backendRef.Namespace != nil {
				backendNamespace = string(*backendRef.Namespace)
			}
			if backendNamespace == namespace {
				return true
			}
		}
	}
	return false
}

// gatewayReferencesSecretInNamespace is a helper to check if a Gateway has a certificateRef
// pointing to a Secret in the specified namespace.
func gatewayReferencesSecretInNamespace(gateway *gatewayv1.Gateway, namespace string) bool {
	for _, listener := range gateway.Spec.Listeners {
		if listener.TLS == nil {
			continue
		}
		for _, certRef := range listener.TLS.CertificateRefs {
			// We only care about references to Secrets.
			if (certRef.Group != nil && *certRef.Group != "") || (certRef.Kind != nil && *certRef.Kind != "Secret") {
				continue
			}
			secretNamespace := gateway.Namespace
			if certRef.Namespace != nil {
				secretNamespace = string(*certRef.Namespace)
			}
			if secretNamespace == namespace {
				return true
			}
		}
	}
	return false
}

func (c *Controller) runGatewayWorker(ctx context.Context) {
	for c.processNextGatewayItem(ctx) {
	}
}

func (c *Controller) processNextGatewayItem(ctx context.Context) bool {
	key, quit := c.gatewayqueue.Get()
	if quit {
		return false
	}
	defer c.gatewayqueue.Done(key)

	err := c.syncGateway(ctx, key)
	c.handleGatewayErr(err, key)
	return true
}

func (c *Controller) handleGatewayErr(err error, key string) {
	if err == nil {
		c.gatewayqueue.Forget(key)
		return
	}

	if c.gatewayqueue.NumRequeues(key) < maxRetries {
		klog.Infof("Error syncing Gateway %v: %v", key, err)
		c.gatewayqueue.AddRateLimited(key)
		return
	}

	c.gatewayqueue.Forget(key)
	runtime.HandleError(err)
	klog.Infof("Dropping Gateway %q out of the queue: %v", key, err)
}

func GetControlPlaneAddress() (string, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}

	sort.Slice(interfaces, func(i, j int) bool {
		nameI := interfaces[i].Name
		nameJ := interfaces[j].Name

		if nameI == "docker0" {
			return true
		}
		if nameJ == "docker0" {
			return false
		}

		if nameI == "eth0" {
			return nameJ != "docker0"
		}
		if nameJ == "eth0" {
			return false
		}

		return nameI < nameJ
	})

	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}

		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}

		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if ok && ipNet.IP.To4() != nil && !ipNet.IP.IsLinkLocalUnicast() && !ipNet.IP.IsLoopback() {
				return ipNet.IP.String(), nil
			}
		}
	}

	return "", fmt.Errorf("no suitable global unicast IPv4 address found on any active non-loopback interface")
}

func (c *Controller) UpdateXDSServer(ctx context.Context, nodeid, version string, resources map[resourcev3.Type][]envoyproxytypes.Resource) error {
	snapshot, err := cachev3.NewSnapshot(version, resources)
	if err != nil {
		return fmt.Errorf("failed to create new snapshot cache: %v", err)

	}

	if err := c.xdscache.SetSnapshot(ctx, nodeid, snapshot); err != nil {
		return fmt.Errorf("failed to update resource snapshot in management server: %v", err)
	}
	logger := klog.FromContext(ctx).WithValues("nodeID", nodeid)
	logger.V(4).Info("Updated snapshot cache with resource snapshot...")
	return nil
}

// xdsNodeState tracks the xDS conversation with a single Envoy instance (one
// per Gateway). Guarded by Controller.xdsStateMu.
type xdsNodeState struct {
	gatewayKey string
	version    string
	required   sets.Set[string]
	held       map[string]string
	// nackErrs is keyed by type URL: several types can reject the same
	// version, and the sotw cache resends a NACKed snapshot indefinitely, so
	// a single slot would report a change on every alternation and requeue
	// the gateway once per NACK round-trip.
	nackErrs map[string]error
}

func newXDSNodeState() *xdsNodeState {
	return &xdsNodeState{held: make(map[string]string), nackErrs: make(map[string]error)}
}

// recordHeld records the version Envoy reports holding for one type URL,
// returning true when the report completes the required set for the current
// version.
func (s *xdsNodeState) recordHeld(typeURL string, versionInfo string) bool {
	wasHeld := s.holdsCurrent()
	s.held[typeURL] = versionInfo
	return !wasHeld && s.holdsCurrent()
}

// newVersion transitions the state to a new version about to be pushed and
// prunes and returns the held entries of other versions.
func (s *xdsNodeState) newVersion(version string, required sets.Set[string]) map[string]string {
	s.version = version
	s.required = required
	clear(s.nackErrs)
	pruned := make(map[string]string)
	for t, v := range s.held {
		if v != s.version {
			pruned[t] = v
			delete(s.held, t)
		}
	}
	return pruned
}

// reinstateHeld restores pruned held entries after a failed push so its
// earlier reports count again; without them a revert to a version Envoy kept
// would never get a response from the cache and the gateway would stay
// pending.
func (s *xdsNodeState) reinstateHeld(pruned map[string]string) {
	for t, v := range pruned {
		if _, ok := s.held[t]; !ok {
			s.held[t] = v
		}
	}
}

// Update the error state for one type URL, returning true if its error changed.
func (s *xdsNodeState) updateNackError(typeURL string, err error) bool {
	prevError, ok := s.nackErrs[typeURL]
	s.nackErrs[typeURL] = err
	return !ok || prevError.Error() != err.Error()
}

// clearNackError drops the error state for one type URL, returning true if
// there was one.
func (s *xdsNodeState) clearNackError(typeURL string) bool {
	if _, ok := s.nackErrs[typeURL]; !ok {
		return false
	}
	delete(s.nackErrs, typeURL)
	return true
}

// nackError aggregates the per-type NACK errors into a single error, ordered
// by type URL so the message is stable however the NACKs arrive.
func (s *xdsNodeState) nackError() error {
	if len(s.nackErrs) == 0 {
		return nil
	}
	typeURLs := make([]string, 0, len(s.nackErrs))
	for t := range s.nackErrs {
		typeURLs = append(typeURLs, t)
	}
	sort.Strings(typeURLs)
	messages := make([]string, 0, len(typeURLs))
	for _, t := range typeURLs {
		messages = append(messages, s.nackErrs[t].Error())
	}
	return errors.New(strings.Join(messages, "; "))
}

// holdsCurrent reports whether Envoy holds the current version for every
// required type URL.
func (s *xdsNodeState) holdsCurrent() bool {
	if s.version == "" {
		return false
	}
	for t := range s.required {
		if s.held[t] != s.version {
			return false
		}
	}
	return true
}

// requiredACKTypes returns the type URLs whose ACK is required before the
// given snapshot counts as accepted by Envoy.
//
// NOTE: requiring RDS whenever both listeners and route configurations are
// present assumes a listener references a route configuration. That holds
// for HTTP(S) listeners, but when adding support for lower-layer listeners
// (e.g. TCP listener), this needs updating.
func requiredACKTypes(resources map[resourcev3.Type][]envoyproxytypes.Resource) sets.Set[string] {
	required := sets.New(resourcev3.ClusterType, resourcev3.ListenerType)
	if len(resources[resourcev3.ListenerType]) > 0 && len(resources[resourcev3.RouteType]) > 0 {
		required.Insert(resourcev3.RouteType)
	}
	return required
}

// computeResourcesHash returns a SHA-256 content hash of the given xDS
// resources, used as the snapshot version string.
func computeResourcesHash(resources map[resourcev3.Type][]envoyproxytypes.Resource) (string, error) {
	h := sha256.New()
	typeKeys := make([]string, 0, len(resources))
	for t := range resources {
		typeKeys = append(typeKeys, t)
	}
	sort.Strings(typeKeys)
	// Length-prefix every chunk so distinct resource sets cannot concatenate
	// to the same byte stream.
	var sizeBuf [binary.MaxVarintLen64]byte
	writeChunk := func(b []byte) {
		n := binary.PutUvarint(sizeBuf[:], uint64(len(b)))
		h.Write(sizeBuf[:n])
		h.Write(b)
	}
	for _, t := range typeKeys {
		rs := resources[t]
		serialised := make([][]byte, len(rs))
		for i, r := range rs {
			b, err := proto.MarshalOptions{Deterministic: true}.Marshal(r)
			if err != nil {
				return "", fmt.Errorf("failed to serialise %s resource for hashing: %w", t, err)
			}
			serialised[i] = b
		}
		slices.SortFunc(serialised, bytes.Compare)
		writeChunk([]byte(t))
		for _, b := range serialised {
			writeChunk(b)
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (c *Controller) applyXDSConfig(ctx context.Context, nodeID, gatewayKey string, resources map[resourcev3.Type][]envoyproxytypes.Resource) (pending bool, xdsErr error) {
	version, err := computeResourcesHash(resources)
	if err != nil {
		return false, err
	}

	c.xdsStateMu.Lock()
	state, ok := c.xdsState[nodeID]
	if !ok {
		state = newXDSNodeState()
		c.xdsState[nodeID] = state
	}
	state.gatewayKey = gatewayKey
	push := state.version != version
	var pruned map[string]string
	if push {
		pruned = state.newVersion(version, requiredACKTypes(resources))
	}
	c.xdsStateMu.Unlock()

	if push {
		if err := c.UpdateXDSServer(ctx, nodeID, version, resources); err != nil {
			c.xdsStateMu.Lock()
			state.version = "" // force a re-push on the next sync
			state.reinstateHeld(pruned)
			c.xdsStateMu.Unlock()
			return false, err
		}
	}

	c.xdsStateMu.Lock()
	defer c.xdsStateMu.Unlock()
	if err := state.nackError(); err != nil {
		return false, err
	}
	return !state.holdsCurrent(), nil
}

// xdsVerdict is what a request from Envoy says about the current version.
type xdsVerdict int

const (
	// noVerdict: the request says nothing about the current version.
	noVerdict xdsVerdict = iota
	acceptsCurrent
	rejectsCurrent
)

// interpret Envoy's DiscoveryRequest to determine its verdict or returning
// noVerdict if the version is not current.
func (s *xdsNodeState) verdict(req *discoveryv3.DiscoveryRequest, lastResponse *xdsResponse) xdsVerdict {
	switch {
	case s.version == "":
		// No push is in effect, so there is nothing to judge.
		return noVerdict
	case req.ErrorDetail == nil:
		// An ACK, or an initial request, names the version Envoy accepted.
		if req.VersionInfo == s.version {
			return acceptsCurrent
		}
		return noVerdict
	case lastResponse != nil && lastResponse.nonce == req.ResponseNonce && lastResponse.version == s.version:
		// A NACK rejects the response its nonce names. Its version_info
		// cannot tell which one: it names what Envoy still holds, and with
		// xDS subscriptions Envoy can hold the current version for a subset
		// of a type's resources (e.g. the first listener's route) and then
		// reject the response that adds the rest.
		return rejectsCurrent
	default:
		// A NACK of an earlier response, e.g. of a since-reverted push.
		return noVerdict
	}
}

// nackReason returns Envoy's explanation of a NACK.
func nackReason(req *discoveryv3.DiscoveryRequest) string {
	if message := req.ErrorDetail.GetMessage(); message != "" {
		return message
	}
	return "unknown error"
}

// handleXDSRequest processes a DiscoveryRequest from Envoy: an initial
// request, an ACK or a NACK. It records the version Envoy reports holding,
// then the request's verdict on the current version.
func (c *Controller) handleXDSRequest(req *discoveryv3.DiscoveryRequest, lastResponse *xdsResponse) {
	nodeID := req.Node.GetId()
	if nodeID == "" {
		return
	}
	typeURL := req.TypeUrl

	c.xdsStateMu.Lock()
	state, ok := c.xdsState[nodeID]
	if !ok {
		// Envoy connected before this gateway was synced. Record what Envoy reports
		// so the first sync can tell whether its config is already acknowledged.
		state = newXDSNodeState()
		c.xdsState[nodeID] = state
	}
	gatewayKey := state.gatewayKey

	changed := state.recordHeld(typeURL, req.VersionInfo)
	if changed {
		klog.V(2).Infof("xDS node %s holds configuration version %s for every required type", nodeID, req.VersionInfo)
	}
	switch state.verdict(req, lastResponse) {
	case acceptsCurrent:
		// Only an ACK clears a rejection: with several resources of a type,
		// Envoy can hold the current version for some while rejecting the rest.
		if state.clearNackError(typeURL) {
			changed = true
		}
	case rejectsCurrent:
		nackErr := fmt.Errorf("Envoy rejected the configuration (type %s): %s", typeURL, nackReason(req)) // nolint:staticcheck
		if state.updateNackError(typeURL, nackErr) {
			changed = true
			klog.Warningf("xDS NACK from node %s: %v", nodeID, nackErr)
		}
	case noVerdict:
		if req.ErrorDetail != nil {
			klog.V(2).Infof("xDS node %s rejected a superseded configuration (type %s) and holds version %q: %s", nodeID, typeURL, req.VersionInfo, nackReason(req))
		}
	}
	c.xdsStateMu.Unlock()

	if changed && gatewayKey != "" {
		c.gatewayqueue.Add(gatewayKey)
	}
}

// forgetXDSNode clears the snapshot and the ACK/NACK tracking state of a node,
// for a deleted gateway or before its container is recreated.
//
// Clearing the snapshot also drops the cache's open watches of the node, so
// this must run while no Envoy of the node is connected.
func (c *Controller) forgetXDSNode(nodeID string) {
	c.xdscache.ClearSnapshot(nodeID)
	c.xdsStateMu.Lock()
	defer c.xdsStateMu.Unlock()
	delete(c.xdsState, nodeID)
}

var _ serverv3.Callbacks = &xdsCallbacks{}

// xdsCallbacks receives the sotw server's stream events. It owns the
// per-stream state: the latest response sent for each stream and type URL,
// so that a request's response_nonce can be correlated with the response it
// answers, and the newest stream of each node and type URL, so that requests
// from a superseded stream are ignored. Node-level ACK/NACK state stays with
// the controller.
type xdsCallbacks struct {
	ctrl *Controller

	mu        sync.Mutex
	responses map[xdsResponseKey]*xdsResponse
	newest    map[xdsSubscriptionKey]int64
}

func newXDSCallbacks(ctrl *Controller) *xdsCallbacks {
	return &xdsCallbacks{
		ctrl:      ctrl,
		responses: make(map[xdsResponseKey]*xdsResponse),
		newest:    make(map[xdsSubscriptionKey]int64),
	}
}

// xdsSubscriptionKey identifies a node's subscription to a type URL, which
// one stream at a time serves.
type xdsSubscriptionKey struct {
	nodeID  string
	typeURL string
}

// xdsResponseKey identifies the stream and type URL a DiscoveryResponse was
// sent on.
type xdsResponseKey struct {
	streamID int64
	typeURL  string
}

// xdsResponse is the version and nonce of the latest response sent to Envoy
// for one stream and type URL.
type xdsResponse struct {
	version string
	nonce   string
}

// recordResponse remembers the latest response sent on a stream for a type
// URL. The sotw server assigns the nonce and invokes OnStreamResponse before
// handing the response to gRPC, so the entry is always in place before
// Envoy's answer can arrive.
func (cb *xdsCallbacks) recordResponse(streamID int64, resp *discoveryv3.DiscoveryResponse) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	cb.responses[xdsResponseKey{streamID: streamID, typeURL: resp.TypeUrl}] = &xdsResponse{version: resp.VersionInfo, nonce: resp.Nonce}
}

// lastResponse returns the latest response sent on a stream for a type URL,
// nil when none was. Responses are replaced, never modified, so the caller
// can read it without the lock.
func (cb *xdsCallbacks) lastResponse(streamID int64, typeURL string) *xdsResponse {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return cb.responses[xdsResponseKey{streamID: streamID, typeURL: typeURL}]
}

// superseded reports whether a newer stream serves the node's subscription to
// the type URL, recording the stream as the newest otherwise. On one stream
// Envoy's reports arrive in order, but a request still in flight on the old
// stream when Envoy reconnects, or from an old container sharing the node ID
// while it is replaced, can arrive after the new stream's reports and would
// overwrite them with what Envoy held before. The sotw server numbers streams
// in increasing order.
func (cb *xdsCallbacks) superseded(streamID int64, nodeID, typeURL string) bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	key := xdsSubscriptionKey{nodeID: nodeID, typeURL: typeURL}
	if cb.newest[key] > streamID {
		return true
	}
	cb.newest[key] = streamID
	return false
}

// forgetStream drops the tracking for a closed stream. Stream IDs are never
// reused, so the entries could only leak.
func (cb *xdsCallbacks) forgetStream(streamID int64) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	for key := range cb.responses {
		if key.streamID == streamID {
			delete(cb.responses, key)
		}
	}
	for key, id := range cb.newest {
		if id == streamID {
			delete(cb.newest, key)
		}
	}
}

func (cb *xdsCallbacks) OnStreamOpen(ctx context.Context, id int64, typ string) error {
	klog.V(2).Infof("xDS stream %d opened for type %s", id, typ)
	return nil
}
func (cb *xdsCallbacks) OnStreamClosed(ctx context.Context, id int64, node *corev3.Node) {
	nodeID := "unknown"
	if node != nil {
		nodeID = node.GetId()
	}
	klog.V(2).Infof("xDS stream %d closed for node %s", id, nodeID)
	cb.forgetStream(id)
}
func (cb *xdsCallbacks) OnStreamRequest(ctx context.Context, id int64, req *discoveryv3.DiscoveryRequest) error {
	klog.V(5).Infof("xDS stream %d received request for type %s from node %s", id, req.TypeUrl, req.Node.GetId())
	if cb.superseded(id, req.Node.GetId(), req.TypeUrl) {
		klog.V(2).Infof("xDS stream %d of node %s was superseded for type %s, ignoring its request", id, req.Node.GetId(), req.TypeUrl)
		return nil
	}
	cb.ctrl.handleXDSRequest(req, cb.lastResponse(id, req.TypeUrl))
	return nil
}
func (cb *xdsCallbacks) OnStreamResponse(ctx context.Context, id int64, req *discoveryv3.DiscoveryRequest, resp *discoveryv3.DiscoveryResponse) {
	klog.V(5).Infof("xDS stream %d sent response for type %s to node %s", id, resp.TypeUrl, req.Node.GetId())
	cb.recordResponse(id, resp)
}
func (cb *xdsCallbacks) OnFetchRequest(ctx context.Context, req *discoveryv3.DiscoveryRequest) error {
	klog.V(5).Infof("xDS fetch request received for type %s from node %s", req.TypeUrl, req.Node.GetId())
	return nil
}
func (cb *xdsCallbacks) OnFetchResponse(req *discoveryv3.DiscoveryRequest, resp *discoveryv3.DiscoveryResponse) {
	klog.V(5).Infof("xDS fetch response sent for type %s to node %s", resp.TypeUrl, req.Node.GetId())
}
func (cb *xdsCallbacks) OnStreamDeltaRequest(ctx context.Context, id int64, req *discoveryv3.DeltaDiscoveryRequest) error {
	return nil
}
func (cb *xdsCallbacks) OnStreamDeltaResponse(ctx context.Context, id int64, req *discoveryv3.DeltaDiscoveryRequest, resp *discoveryv3.DeltaDiscoveryResponse) {
}
func (cb *xdsCallbacks) OnDeltaStreamClosed(context.Context, int64, *corev3.Node) {}
func (cb *xdsCallbacks) OnDeltaStreamOpen(context.Context, int64, string) error {
	return nil
}

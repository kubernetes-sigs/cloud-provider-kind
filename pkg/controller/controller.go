package controller

import (
	"context"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	cloudprovider "k8s.io/cloud-provider"
	cloudproviderapi "k8s.io/cloud-provider/api"

	nodecontroller "k8s.io/cloud-provider/controllers/node"
	servicecontroller "k8s.io/cloud-provider/controllers/service"
	controllersmetrics "k8s.io/component-base/metrics/prometheus/controllers"
	ccmfeatures "k8s.io/controller-manager/pkg/features"
	"k8s.io/klog/v2"

	gatewayclient "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned"
	gatewayinformers "sigs.k8s.io/gateway-api/pkg/client/informers/externalversions"

	cpkconfig "sigs.k8s.io/cloud-provider-kind/pkg/config"
	"sigs.k8s.io/cloud-provider-kind/pkg/constants"
	"sigs.k8s.io/cloud-provider-kind/pkg/container"
	"sigs.k8s.io/cloud-provider-kind/pkg/gateway"
	"sigs.k8s.io/cloud-provider-kind/pkg/ingress"
	"sigs.k8s.io/cloud-provider-kind/pkg/loadbalancer"
	"sigs.k8s.io/cloud-provider-kind/pkg/provider"
	"sigs.k8s.io/kind/pkg/cluster"
)

var once sync.Once

type Controller struct {
	kind     *cluster.Provider
	filter   ClusterFilter
	clusters map[string]*ccm
}

// ClusterFilter selects which kind clusters a Controller manages. The zero
// value manages every cluster on the host. Entries are path.Match patterns,
// so "ccm-kind*" matches every cluster whose name starts with "ccm-kind".
type ClusterFilter struct {
	// Only lists the clusters to manage; empty means all clusters.
	Only []string
	// Ignore lists clusters never to manage, even when matched by Only.
	Ignore []string
}

// Validate returns an error if any of the patterns is malformed.
func (f ClusterFilter) Validate() error {
	for _, pattern := range slices.Concat(f.Only, f.Ignore) {
		if _, err := path.Match(pattern, ""); err != nil {
			return fmt.Errorf("invalid cluster name pattern %q: %w", pattern, err)
		}
	}
	return nil
}

// Manages reports whether the cluster with the given name passes the filter.
func (f ClusterFilter) Manages(name string) bool {
	matches := func(pattern string) bool {
		ok, _ := path.Match(pattern, name)
		return ok
	}
	if slices.ContainsFunc(f.Ignore, matches) {
		return false
	}
	return len(f.Only) == 0 || slices.ContainsFunc(f.Only, matches)
}

type ccm struct {
	// instance identifies the cluster incarnation the controllers were started
	// for, see clusterInstance.
	instance          string
	factory           informers.SharedInformerFactory
	serviceController *servicecontroller.Controller
	nodeController    *nodecontroller.CloudNodeController
	gatewayController *gateway.Controller
	cancelFn          context.CancelFunc
}

func New(provider *cluster.Provider, filter ClusterFilter) *Controller {
	controllersmetrics.Register()
	return &Controller{
		kind:     provider,
		filter:   filter,
		clusters: make(map[string]*ccm),
	}
}

func (c *Controller) Run(ctx context.Context) {
	logger := klog.FromContext(ctx)
	defer c.cleanup()

	for {
		// get existing kind clusters
		clusters, err := c.kind.List()
		if err != nil {
			logger.Error(err, "Error listing clusters, retrying...")
		}
		clusters = slices.DeleteFunc(clusters, func(name string) bool {
			if c.filter.Manages(name) {
				return false
			}
			logger.V(3).Info("Ignoring cluster not matching the cluster filter", "cluster", name)
			return true
		})

		// add new ones
		for _, cluster := range clusters {
			select {
			case <-ctx.Done():
				return
			default:
			}
			logger := logger.WithValues("cluster", cluster)

			logger.V(3).Info("Processing cluster")
			controlPlaneIDs, err := container.ListByLabel(
				fmt.Sprintf("%s=%s", constants.KindClusterLabelKey, cluster),
				fmt.Sprintf("%s=%s", constants.KindRoleLabelKey, constants.KindControlPlaneRole),
			)
			if err != nil {
				logger.Error(err, "Failed to list cluster control-plane nodes")
				continue
			}
			instance, err := clusterInstance(controlPlaneIDs)
			if err != nil {
				logger.Error(err, "Failed to identify cluster")
				continue
			}
			if existing, ok := c.clusters[cluster]; ok {
				if existing.instance == instance {
					logger.V(3).Info("Cluster already exist")
					continue
				}
				// Assume cluster was recreated and will have a new self-signed CA so
				// we need to recreate.
				logger.Info("Cluster was recreated, restarting cloud controller")
				existing.cancelFn()
				delete(c.clusters, cluster)
			}

			restConfig, err := c.getRestConfig(ctx, cluster)
			if err != nil {
				logger.Error(err, "Failed to create kubeClient")
				continue
			}

			logger.V(2).Info("Creating new cloud provider")
			cloud := provider.New(cluster, c.kind)
			ccm, err := startCloudControllerManager(ctx, cluster, restConfig, cloud)
			if err != nil {
				logger.Error(err, "Failed to start cloud controller")
				continue
			}
			logger.Info("Starting cloud controller")
			ccm.instance = instance
			c.clusters[cluster] = ccm
		}
		// remove expired ones
		clusterSet := sets.New(clusters...)
		for cluster, ccm := range c.clusters {
			_, ok := clusterSet[cluster]
			if !ok {
				logger.Info("Deleting resources", "cluster", cluster)
				ccm.cancelFn()
				delete(c.clusters, cluster)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
}

// clusterInstance identifies a cluster incarnation by the IDs of its
// control-plane node containers.
func clusterInstance(controlPlaneIDs []string) (string, error) {
	if len(controlPlaneIDs) == 0 {
		return "", fmt.Errorf("cluster has no control-plane node containers")
	}
	ids := slices.Clone(controlPlaneIDs)
	slices.Sort(ids)
	return strings.Join(ids, ","), nil
}

func (c *Controller) getKubeConfig(cluster string, internal bool) (*rest.Config, error) {
	kconfig, err := c.kind.KubeConfig(cluster, internal)
	if err != nil {
		klog.Errorf("Failed to get kubeconfig for cluster %s: %v", cluster, err)
		return nil, err
	}

	config, err := clientcmd.RESTConfigFromKubeConfig([]byte(kconfig))
	if err != nil {
		klog.Errorf("Failed to convert kubeconfig for cluster %s: %v", cluster, err)
		return nil, err
	}
	return config, nil
}

// getRestConfig returns a valid rest.Config for the cluster passed as argument
// It tries first to connect to the internal endpoint.
func (c *Controller) getRestConfig(ctx context.Context, cluster string) (*rest.Config, error) {
	logger := klog.FromContext(ctx).WithValues("cluster", cluster)

	addresses := []string{}
	internalConfig, err := c.getKubeConfig(cluster, true)
	if err != nil {
		logger.Error(err, "Failed to get internal kubeconfig")
	} else {
		addresses = append(addresses, internalConfig.Host)
	}
	externalConfig, err := c.getKubeConfig(cluster, false)
	if err != nil {
		logger.Error(err, "Failed to get external kubeconfig")
	} else {
		addresses = append(addresses, externalConfig.Host)
	}

	if len(addresses) == 0 {
		return nil, fmt.Errorf("could not find kubeconfig")
	}

	var host string
	for i := 0; i < 5; i++ {
		host, err = firstSuccessfulProbe(ctx, addresses)
		if err != nil {
			logger.Error(err, "Failed to connect to any address", "addresses", addresses)
			time.Sleep(time.Second * time.Duration(i))
		} else {
			logger.Info("Connected successfully", "host", host)
			break
		}
	}

	return selectRestConfig(internalConfig, externalConfig, host)
}

// selectRestConfig returns the rest.Config whose Host matches the host that was
// successfully probed. internalConfig or externalConfig may be nil when the
// corresponding kubeconfig could not be obtained, so their Host is only
// compared when they are set to avoid a nil pointer dereference.
func selectRestConfig(internalConfig, externalConfig *rest.Config, host string) (*rest.Config, error) {
	switch {
	case internalConfig != nil && host == internalConfig.Host:
		// the first cluster will give us the type of connectivity between
		// cloud-provider-kind and the clusters and load balancer containers.
		// In Linux or containerized cloud-provider-kind this will be direct.
		once.Do(func() {
			cpkconfig.DefaultConfig.ControlPlaneConnectivity = cpkconfig.Direct
		})
		return internalConfig, nil
	case externalConfig != nil && host == externalConfig.Host:
		return externalConfig, nil
	default:
		return nil, fmt.Errorf("restConfig for host %s not avaliable", host)
	}
}

// TODO: implement leader election to not have problems with multiple providers
// ref: https://github.com/kubernetes/kubernetes/blob/d97ea0f705847f90740cac3bc3dd8f6a4026d0b5/cmd/kube-scheduler/app/server.go#L211
func startCloudControllerManager(ctx context.Context, clusterName string, config *rest.Config, cloud cloudprovider.Interface) (*ccm, error) {
	logger := klog.FromContext(ctx).WithValues("cluster", clusterName)

	// TODO: we need to set up the ccm specific feature gates
	// but try to avoid to expose this to users
	featureGates := utilfeature.DefaultMutableFeatureGate
	err := ccmfeatures.SetupCurrentKubernetesSpecificFeatureGates(featureGates)
	if err != nil {
		return nil, err
	}

	kubeClient, err := kubernetes.NewForConfig(config)
	if err != nil {
		logger.Error(err, "Failed to create kubeClient")
		return nil, err
	}

	client := kubeClient.Discovery().RESTClient()
	// wait for health
	err = wait.PollUntilContextTimeout(ctx, 1*time.Second, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		healthStatus := 0
		client.Get().AbsPath("/healthz").Do(ctx).StatusCode(&healthStatus)
		if healthStatus != http.StatusOK {
			return false, nil
		}

		return true, nil
	})
	if err != nil {
		logger.Error(err, "Failed waiting for apiserver to be ready")
		return nil, err
	}

	sharedInformers := informers.NewSharedInformerFactory(kubeClient, 60*time.Second)
	servicesInformer := sharedInformers.Core().V1().Services()
	nodesInformer := sharedInformers.Core().V1().Nodes()
	namespacesInformer := sharedInformers.Core().V1().Namespaces()
	secretsInformer := sharedInformers.Core().V1().Secrets()
	ingressInformer := sharedInformers.Networking().V1().Ingresses()
	ingressClassInformer := sharedInformers.Networking().V1().IngressClasses()

	ccmMetrics := controllersmetrics.NewControllerManagerMetrics(clusterName)
	// Start the service controller
	serviceController, err := servicecontroller.New(
		cloud,
		kubeClient,
		servicesInformer,
		nodesInformer,
		clusterName,
		featureGates,
	)
	if err != nil {
		// This error shouldn't fail. It lives like this as a legacy.
		logger.Error(err, "Failed to start service controller")
		return nil, err
	}

	ctx, cancel := context.WithCancel(ctx)
	go serviceController.Run(ctx, 5, ccmMetrics)

	nodeController := &nodecontroller.CloudNodeController{}

	hasCloudProviderTaint, err := getCloudProviderTaint(ctx, clusterName, kubeClient)
	if err != nil {
		logger.Error(err, "Failed get cluster nodes")
		cancel()
		return nil, err
	}

	if hasCloudProviderTaint {
		// Start the node controller
		nodeController, err = nodecontroller.NewCloudNodeController(
			nodesInformer,
			kubeClient,
			cloud,
			30*time.Second,
			5, // workers
			5,
		)
		if err != nil {
			// This error shouldn't fail. It lives like this as a legacy.
			logger.Error(err, "Failed to start node controller")
			cancel()
			return nil, err
		}
		go nodeController.Run(ctx.Done(), ccmMetrics)
	}

	// Gateway setup
	crdManager, err := gateway.NewCRDManager(config)
	if err != nil {
		logger.Error(err, "Failed to create Gateway API CRD manager")
		cancel()
		return nil, err
	}

	// Only install CRDs if gateway channel is not disabled
	if cpkconfig.DefaultConfig.GatewayReleaseChannel != cpkconfig.Disabled {
		err = crdManager.InstallCRDs(ctx, cpkconfig.DefaultConfig.GatewayReleaseChannel)
		if err != nil {
			logger.Error(err, "Failed to install Gateway API CRDs")
			cancel()
			return nil, err
		}
	} else {
		logger.Info("Gateway API CRDs installation skipped (disabled)")
	}

	var gatewayController *gateway.Controller

	// Only set up Gateway API controllers if not disabled
	if cpkconfig.DefaultConfig.GatewayReleaseChannel != cpkconfig.Disabled {
		gwClient, err := gatewayclient.NewForConfig(config)
		if err != nil {
			// This error shouldn't fail. It lives like this as a legacy.
			logger.Error(err, "Failed to create Gateway API client")
			cancel()
			return nil, err
		}

		sharedGwInformers := gatewayinformers.NewSharedInformerFactory(gwClient, 60*time.Second)
		gwClassInformer := sharedGwInformers.Gateway().V1().GatewayClasses()
		gwInformer := sharedGwInformers.Gateway().V1().Gateways()
		httpRouteInformer := sharedGwInformers.Gateway().V1().HTTPRoutes()
		grpcRouteInformer := sharedGwInformers.Gateway().V1().GRPCRoutes()
		referenceGrantInformer := sharedGwInformers.Gateway().V1().ReferenceGrants()

		gatewayController, err = gateway.New(
			clusterName,
			kubeClient,
			gwClient,
			namespacesInformer,
			servicesInformer,
			secretsInformer,
			gwClassInformer,
			gwInformer,
			httpRouteInformer,
			grpcRouteInformer,
			referenceGrantInformer,
		)
		if err != nil {
			logger.Error(err, "Failed to start gateway controller")
			cancel()
			return nil, err
		}

		// Ingress to Gateway controller migration
		ingressController, err := ingress.NewController(
			kubeClient,
			gwClient,
			gateway.GWClassName,
			ingressInformer,
			ingressClassInformer,
			servicesInformer,
			secretsInformer,
			httpRouteInformer,
			gwInformer,
		)
		if err != nil {
			logger.Error(err, "Failed to create Ingress controller")
			cancel()
			return nil, err
		}

		sharedInformers.Start(ctx.Done())
		sharedGwInformers.Start(ctx.Done())

		err = gatewayController.Init(ctx)
		if err != nil {
			logger.Error(err, "Failed to initialize gateway controller")
			cancel()
			return nil, err
		}

		go func() {
			_ = gatewayController.Run(ctx)
		}()

		err = ingressController.Init(ctx)
		if err != nil {
			logger.Error(err, "Failed to initialize ingress controller")
			cancel()
			return nil, err
		}

		go ingressController.Run(ctx, 5)
	} else {
		logger.Info("Gateway API controllers skipped (disabled)")
		// Start only the core informers, not gateway informers
		sharedInformers.Start(ctx.Done())
	}

	// This has to cleanup all the resources allocated by the cloud provider in this cluster
	// - containers as loadbalancers
	// - in windows and darwin ip addresses on the loopback interface
	// Find all the containers associated to the cluster and then use the cloud provider methods to delete
	// the loadbalancer, we can extract the service name from the container labels.
	cancelFn := func() {
		cancel()

		containers, err := container.ListByLabel(fmt.Sprintf("%s=%s", constants.NodeCCMLabelKey, clusterName))
		if err != nil {
			logger.Error(err, "Failed to list containers")
			return
		}

		lbController, ok := cloud.LoadBalancer()
		// this can not happen
		if !ok {
			return
		}

		for _, name := range containers {
			logger.V(2).Info("Cleaning up container", "container", name)
			cleanupLoadBalancer(lbController, name)
			cleanupGateway(name)
		}
	}

	return &ccm{
		factory:           sharedInformers,
		serviceController: serviceController,
		nodeController:    nodeController,
		gatewayController: gatewayController,
		cancelFn:          cancelFn}, nil
}

// TODO cleanup alias ip on mac
func (c *Controller) cleanup() {
	for cluster, ccm := range c.clusters {
		klog.Infof("Cleaning resources for cluster %s", cluster)
		ccm.cancelFn()
		delete(c.clusters, cluster)
	}
	// final cleanup for containers that be left behind
	containers, err := container.ListByLabel(constants.NodeCCMLabelKey)
	if err != nil {
		klog.Errorf("can't list containers: %v", err)
		return
	}

	for _, name := range containers {
		// leave the containers of clusters managed by another instance alone
		cluster, err := container.GetLabelValue(name, constants.NodeCCMLabelKey)
		if err != nil {
			klog.Errorf("error reading cluster label of container %s : %v", name, err)
			continue
		}
		if !c.filter.Manages(cluster) {
			klog.V(2).Infof("skipping container %s of cluster %s not matching the cluster filter", name, cluster)
			continue
		}
		klog.V(2).Infof("cleaning up container %s", name)
		if err := container.Delete(name); err != nil {
			klog.Errorf("error deleting container %s : %v", name, err)
		}
	}
}

func getCloudProviderTaint(ctx context.Context, clusterName string, kubeClient kubernetes.Interface) (bool, error) {
	nodes, err := kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, fmt.Errorf("failed to list nodes for cluster %s: %w", clusterName, err)
	}
	for _, node := range nodes.Items {
		for _, taint := range node.Spec.Taints {
			if taint.Key == cloudproviderapi.TaintExternalCloudProvider {
				return true, nil
			}
		}
	}
	return false, nil
}

func cleanupLoadBalancer(lbController cloudprovider.LoadBalancer, name string) {
	// create fake service to pass to the cloud provider method
	v, err := container.GetLabelValue(name, constants.LoadBalancerNameLabelKey)
	if err != nil || v == "" {
		klog.Infof("could not get the label for the loadbalancer on container %s : %v", name, err)
		return
	}
	clusterName, service := loadbalancer.ServiceFromLoadBalancerSimpleName(v)
	if service == nil {
		klog.Infof("invalid format for loadbalancer on cluster %s: %s", clusterName, v)
		return
	}
	err = lbController.EnsureLoadBalancerDeleted(context.Background(), clusterName, service)
	if err != nil {
		klog.Infof("error deleting loadbalancer %s/%s on cluster %s : %v", service.Namespace, service.Name, clusterName, err)
		return
	}
}

func cleanupGateway(name string) {
	// create fake service to pass to the cloud provider method
	v, err := container.GetLabelValue(name, constants.GatewayNameLabelKey)
	if err != nil || v == "" {
		klog.Infof("could not get the label for the loadbalancer on container %s : %v", name, err)
		return
	}
	err = container.Delete(name)
	if err != nil {
		klog.Infof("error deleting container %s gateway %s : %v", name, v, err)
		return
	}
}

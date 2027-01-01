package constants

const (
	ProviderName = "kind"
	// cloud-provider-kind
	ContainerPrefix = "kindccm"
	// DefaultProxyImageRegistry is the default registry for the Envoy proxy image
	DefaultProxyImageRegistry = "docker.io"
	// DefaultProxyImageName is the default Envoy proxy image
	DefaultProxyImageName = "envoyproxy/envoy:v1.40.2"
	// KIND constants
	FixedNetworkName = "kind"
	// KindClusterLabelKey holds the cluster name as value.
	KindClusterLabelKey = "io.x-k8s.kind.cluster"
	// KindRoleLabelKey holds the node role as value.
	KindRoleLabelKey = "io.x-k8s.kind.role"
	// KindControlPlaneRole is the KindRoleLabelKey value of control-plane nodes.
	KindControlPlaneRole = "control-plane"
	// NodeCCMLabelKey
	NodeCCMLabelKey = "io.x-k8s.cloud-provider-kind.cluster"
	// LoadBalancerNameLabelKey clustername/serviceNamespace/serviceName
	LoadBalancerNameLabelKey = "io.x-k8s.cloud-provider-kind.loadbalancer.name"
	// GatewayNameLabelKey clustername/gatewayNamespace/gatewayName
	GatewayNameLabelKey = "io.x-k8s.cloud-provider-kind.gateway.name"
)

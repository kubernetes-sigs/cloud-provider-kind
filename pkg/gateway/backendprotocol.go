/*
Copyright 2026 The Kubernetes Authors.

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
	"fmt"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	upstreamsv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/upstreams/http/v3"
	"google.golang.org/protobuf/types/known/anypb"
	corev1 "k8s.io/api/core/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// The Kubernetes Standard Application Protocols (KEP-3726) that GEP-1911
// requires a Gateway to recognize in the appProtocol of a Service port.
const (
	// appProtocolH2C is HTTP/2 over cleartext, which gRPC servers expect.
	appProtocolH2C = "kubernetes.io/h2c"
	// appProtocolWS is WebSocket over cleartext. Upgrades are allowed on
	// every route, so it needs no special handling.
	appProtocolWS = "kubernetes.io/ws"
	// appProtocolWSS is WebSocket over TLS, which needs TLS to the backend.
	appProtocolWSS = "kubernetes.io/wss"
)

// servicePort returns the port of the Service with the given number, or nil
// when the Service has no such port.
func servicePort(service *corev1.Service, port int32) *corev1.ServicePort {
	for i := range service.Spec.Ports {
		if service.Spec.Ports[i].Port == port {
			return &service.Spec.Ports[i]
		}
	}
	return nil
}

// backendSpeaksHTTP2 reports whether the backend port declares HTTP/2 over
// cleartext.
func backendSpeaksHTTP2(service *corev1.Service, port int32) bool {
	servicePort := servicePort(service, port)
	return servicePort != nil && servicePort.AppProtocol != nil && *servicePort.AppProtocol == appProtocolH2C
}

// validateBackendProtocol rejects a backend whose declared protocol is
// unsupported (GEP-1911).
func validateBackendProtocol(service *corev1.Service, port int32) error {
	servicePort := servicePort(service, port)
	if servicePort == nil || servicePort.AppProtocol == nil {
		return nil
	}
	if *servicePort.AppProtocol == appProtocolWSS {
		return &ControllerError{
			Reason: string(gatewayv1.RouteReasonUnsupportedProtocol),
			Message: fmt.Sprintf("appProtocol %s of port %d of service %s/%s is not supported: TLS to backends is not implemented",
				appProtocolWSS, port, service.Namespace, service.Name),
		}
	}
	return nil
}

// http2UpstreamOptions makes a cluster speak HTTP/2 to its endpoints.
func http2UpstreamOptions() (map[string]*anypb.Any, error) {
	protocolOptions, err := anypb.New(&upstreamsv3.HttpProtocolOptions{
		UpstreamProtocolOptions: &upstreamsv3.HttpProtocolOptions_ExplicitHttpConfig_{
			ExplicitHttpConfig: &upstreamsv3.HttpProtocolOptions_ExplicitHttpConfig{
				ProtocolConfig: &upstreamsv3.HttpProtocolOptions_ExplicitHttpConfig_Http2ProtocolOptions{
					Http2ProtocolOptions: &corev3.Http2ProtocolOptions{},
				},
			},
		},
	})
	if err != nil {
		return nil, err
	}
	return map[string]*anypb.Any{
		"envoy.extensions.upstreams.http.v3.HttpProtocolOptions": protocolOptions,
	}, nil
}

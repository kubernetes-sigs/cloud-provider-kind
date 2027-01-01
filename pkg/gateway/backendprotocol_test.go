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
	"errors"
	"testing"

	upstreamsv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/upstreams/http/v3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// multiProtocolService has one port per backend protocol of interest.
func multiProtocolService(clusterIP string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "svc"},
		Spec: corev1.ServiceSpec{
			ClusterIP: clusterIP,
			Ports: []corev1.ServicePort{
				{Port: 8080, TargetPort: intstr.FromInt32(3000)},
				{Port: 8081, TargetPort: intstr.FromInt32(3001), AppProtocol: ptr.To(appProtocolH2C)},
				{Port: 8082, TargetPort: intstr.FromInt32(3002), AppProtocol: ptr.To(appProtocolWS)},
				{Port: 8083, TargetPort: intstr.FromInt32(3003), AppProtocol: ptr.To(appProtocolWSS)},
				{Port: 8084, TargetPort: intstr.FromInt32(3004), AppProtocol: ptr.To("example.com/custom")},
			},
		},
	}
}

func backendRefToPort(port int32) gatewayv1.BackendRef {
	return gatewayv1.BackendRef{BackendObjectReference: gatewayv1.BackendObjectReference{
		Name: "svc",
		Port: ptr.To(gatewayv1.PortNumber(port)),
	}}
}

func TestTranslateBackendRefToClusterHonorsH2C(t *testing.T) {
	for _, clusterIP := range []string{"10.0.0.5", corev1.ClusterIPNone} {
		svcLister := newMockServiceLister(multiProtocolService(clusterIP))
		for _, tt := range []struct {
			port      int32
			wantHTTP2 bool
		}{
			{8080, false},
			{8081, true},
			{8082, false},
			{8084, false},
		} {
			cluster, err := translateBackendRefToCluster(svcLister, "default", backendRefToPort(tt.port))
			if err != nil {
				t.Fatalf("clusterIP %s port %d: unexpected error: %v", clusterIP, tt.port, err)
			}
			if err := cluster.Validate(); err != nil {
				t.Fatalf("clusterIP %s port %d: generated cluster is invalid: %v", clusterIP, tt.port, err)
			}
			options, ok := cluster.TypedExtensionProtocolOptions["envoy.extensions.upstreams.http.v3.HttpProtocolOptions"]
			if ok != tt.wantHTTP2 {
				t.Errorf("clusterIP %s port %d: HTTP/2 upstream options present = %v, want %v", clusterIP, tt.port, ok, tt.wantHTTP2)
			}
			if !ok {
				continue
			}
			protocolOptions := &upstreamsv3.HttpProtocolOptions{}
			if err := options.UnmarshalTo(protocolOptions); err != nil {
				t.Fatalf("failed to unmarshal protocol options: %v", err)
			}
			if protocolOptions.GetExplicitHttpConfig().GetHttp2ProtocolOptions() == nil {
				t.Errorf("clusterIP %s port %d: cluster is not configured for HTTP/2: %v", clusterIP, tt.port, protocolOptions)
			}
		}
	}
}

func TestBuildHTTPRouteActionRejectsUnsupportedProtocol(t *testing.T) {
	svcLister := newMockServiceLister(multiProtocolService("10.0.0.5"))
	noGrants := newFakeReferenceGrantLister(nil, nil)

	for _, port := range []int32{8080, 8081, 8082, 8084} {
		backendRefs := []gatewayv1.HTTPBackendRef{{BackendRef: backendRefToPort(port)}}
		if _, _, err := buildHTTPRouteAction("default", backendRefs, svcLister, noGrants); err != nil {
			t.Errorf("port %d: unexpected error: %v", port, err)
		}
	}

	backendRefs := []gatewayv1.HTTPBackendRef{{BackendRef: backendRefToPort(8083)}}
	_, _, err := buildHTTPRouteAction("default", backendRefs, svcLister, noGrants)
	var controllerErr *ControllerError
	if !errors.As(err, &controllerErr) || controllerErr.Reason != string(gatewayv1.RouteReasonUnsupportedProtocol) {
		t.Fatalf("got error %v, want ControllerError with reason UnsupportedProtocol", err)
	}
}

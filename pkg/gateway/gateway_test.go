package gateway

import (
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gatewaylisters "sigs.k8s.io/gateway-api/pkg/client/listers/apis/v1"
)

func Test_getSupportedKinds(t *testing.T) {
	type args struct {
		listener gatewayv1.Listener
	}
	group := gatewayv1.Group(gatewayv1.GroupName)
	tests := []struct {
		name  string
		args  args
		want  []gatewayv1.RouteGroupKind
		want1 bool
	}{
		{
			name: "default kinds for HTTP protocol",
			args: args{
				listener: gatewayv1.Listener{
					Protocol: gatewayv1.HTTPProtocolType,
				},
			},
			want: []gatewayv1.RouteGroupKind{
				{Group: &group, Kind: "HTTPRoute"},
			},
			want1: true,
		},
		{
			name: "default kinds for HTTPS protocol",
			args: args{
				listener: gatewayv1.Listener{
					Protocol: gatewayv1.HTTPSProtocolType,
				},
			},
			want: []gatewayv1.RouteGroupKind{
				{Group: &group, Kind: "HTTPRoute"},
			},
			want1: true,
		},
		{
			name: "no default kinds for other protocols",
			args: args{
				listener: gatewayv1.Listener{
					Protocol: gatewayv1.TCPProtocolType,
				},
			},
			want:  []gatewayv1.RouteGroupKind{},
			want1: true,
		},
		{
			name: "user defined kinds",
			args: args{
				listener: gatewayv1.Listener{
					Protocol: gatewayv1.HTTPProtocolType,
					AllowedRoutes: &gatewayv1.AllowedRoutes{
						Kinds: []gatewayv1.RouteGroupKind{
							{Kind: "HTTPRoute"},
						},
					},
				},
			},
			want: []gatewayv1.RouteGroupKind{
				{Group: &group, Kind: "HTTPRoute"},
			},
			want1: true,
		},
		{
			name: "user defined kinds with invalid kind",
			args: args{
				listener: gatewayv1.Listener{
					Protocol: gatewayv1.HTTPProtocolType,
					AllowedRoutes: &gatewayv1.AllowedRoutes{
						Kinds: []gatewayv1.RouteGroupKind{
							{Kind: "HTTPRoute"},
							{Kind: "TCPRoute"},
						},
					},
				},
			},
			want: []gatewayv1.RouteGroupKind{
				{Group: &group, Kind: "HTTPRoute"},
			},
			want1: false,
		},
		{
			name: "user defined kinds with invalid group",
			args: args{
				listener: gatewayv1.Listener{
					Protocol: gatewayv1.HTTPProtocolType,
					AllowedRoutes: &gatewayv1.AllowedRoutes{
						Kinds: []gatewayv1.RouteGroupKind{
							{Group: ptr.To(gatewayv1.Group("foo")), Kind: "HTTPRoute"},
						},
					},
				},
			},
			want:  []gatewayv1.RouteGroupKind{},
			want1: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, got1 := getSupportedKinds(tt.args.listener)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("getSupportedKinds() got = %v, want %v", got, tt.want)
			}
			if got1 != tt.want1 {
				t.Errorf("getSupportedKinds() got1 = %v, want %v", got1, tt.want1)
			}
		})
	}
}

func Test_buildEnvoyResourcesForGateway_stableHash(t *testing.T) {
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default"},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: GWClassName,
			Listeners: []gatewayv1.Listener{{
				Name:     "http",
				Port:     80,
				Protocol: gatewayv1.HTTPProtocolType,
			}},
		},
	}
	newRoute := func(name string, hostnames []gatewayv1.Hostname, path string) *gatewayv1.HTTPRoute {
		return &gatewayv1.HTTPRoute{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: gatewayv1.HTTPRouteSpec{
				CommonRouteSpec: gatewayv1.CommonRouteSpec{
					ParentRefs: []gatewayv1.ParentReference{{Name: "gw"}},
				},
				Hostnames: hostnames,
				Rules: []gatewayv1.HTTPRouteRule{{
					Matches: []gatewayv1.HTTPRouteMatch{{
						Path: &gatewayv1.HTTPPathMatch{
							Type:  ptr.To(gatewayv1.PathMatchPathPrefix),
							Value: ptr.To(path),
						},
					}},
					Filters: []gatewayv1.HTTPRouteFilter{{
						Type: gatewayv1.HTTPRouteFilterRequestRedirect,
						RequestRedirect: &gatewayv1.HTTPRequestRedirectFilter{
							Scheme: ptr.To("https"),
						},
					}},
				}},
			},
		}
	}
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	// The implicit virtual hoss should sort predictably
	for _, route := range []*gatewayv1.HTTPRoute{
		newRoute("route-a", []gatewayv1.Hostname{"a.example.com", "b.example.com"}, "/x"),
		newRoute("route-b", []gatewayv1.Hostname{"b.example.com", "c.example.com"}, "/y"),
	} {
		if err := indexer.Add(route); err != nil {
			t.Fatalf("failed to add route: %v", err)
		}
	}
	c := &Controller{httprouteLister: gatewaylisters.NewHTTPRouteLister(indexer)}

	resources, _, _, _ := c.buildEnvoyResourcesForGateway(gw.DeepCopy())
	first := mustHash(t, resources)
	for i := 0; i < 20; i++ {
		resources, _, _, _ := c.buildEnvoyResourcesForGateway(gw.DeepCopy())
		if hash := mustHash(t, resources); hash != first {
			t.Fatalf("hash of an unchanged Gateway differs between builds: %q vs %q", hash, first)
		}
	}
}

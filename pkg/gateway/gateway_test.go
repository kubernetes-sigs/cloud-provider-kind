package gateway

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	envoyproxytypes "github.com/envoyproxy/go-control-plane/pkg/cache/types"
	resourcev3 "github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"k8s.io/apimachinery/pkg/api/meta"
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
	// The implicit virtual hosts should sort predictably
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

// routeNamesForDomain returns the ordered Envoy route names of the virtual
// host serving the given domain.
func routeNamesForDomain(t *testing.T, resources map[resourcev3.Type][]envoyproxytypes.Resource, domain string) []string {
	t.Helper()
	for _, resource := range resources[resourcev3.RouteType] {
		routeConfig, ok := resource.(*routev3.RouteConfiguration)
		if !ok {
			t.Fatalf("unexpected RDS resource type %T", resource)
		}
		for _, vh := range routeConfig.VirtualHosts {
			for _, d := range vh.Domains {
				if d == domain {
					names := make([]string, 0, len(vh.Routes))
					for _, route := range vh.Routes {
						names = append(names, route.Name)
					}
					return names
				}
			}
		}
	}
	t.Fatalf("no virtual host serves domain %q", domain)
	return nil
}

// Test_buildEnvoyResourcesForGateway_preservesRuleOrder guards Gateway API
// rule precedence: ties within an HTTPRoute go to the earlier rule in
// spec.rules. A lexicographic tie-break on the generated route names would
// order "rule10" before "rule2".
func Test_buildEnvoyResourcesForGateway_preservesRuleOrder(t *testing.T) {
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
	// Eleven rules of equal precedence: prefix matches of the same length
	// with no header or query criteria.
	rules := make([]gatewayv1.HTTPRouteRule, 11)
	for i := range rules {
		rules[i] = gatewayv1.HTTPRouteRule{
			Matches: []gatewayv1.HTTPRouteMatch{{
				Path: &gatewayv1.HTTPPathMatch{
					Type:  ptr.To(gatewayv1.PathMatchPathPrefix),
					Value: ptr.To(fmt.Sprintf("/%c", 'a'+i)),
				},
			}},
			Filters: []gatewayv1.HTTPRouteFilter{{
				Type: gatewayv1.HTTPRouteFilterRequestRedirect,
				RequestRedirect: &gatewayv1.HTTPRequestRedirectFilter{
					Scheme: ptr.To("https"),
				},
			}},
		}
	}
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: "default"},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{{Name: "gw"}},
			},
			Hostnames: []gatewayv1.Hostname{"example.com"},
			Rules:     rules,
		},
	}
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := indexer.Add(route); err != nil {
		t.Fatalf("failed to add route: %v", err)
	}
	c := &Controller{httprouteLister: gatewaylisters.NewHTTPRouteLister(indexer)}

	resources, _, _, _ := c.buildEnvoyResourcesForGateway(gw.DeepCopy())
	names := routeNamesForDomain(t, resources, "example.com")
	want := make([]string, len(rules))
	for i := range rules {
		want[i] = fmt.Sprintf("default-r-rule%d-match0", i)
	}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("equal-precedence rules must keep spec.rules order, got %v want %v", names, want)
	}
}

// Test_buildEnvoyResourcesForGateway_oldestRouteWins guards Gateway API
// conflict resolution across HTTPRoutes: equal-precedence ties go to the
// route with the oldest creationTimestamp, regardless of name.
func Test_buildEnvoyResourcesForGateway_oldestRouteWins(t *testing.T) {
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
	newRoute := func(name string, age time.Duration, path string) *gatewayv1.HTTPRoute {
		return &gatewayv1.HTTPRoute{
			ObjectMeta: metav1.ObjectMeta{
				Name:              name,
				Namespace:         "default",
				CreationTimestamp: metav1.NewTime(time.Now().Add(-age)),
			},
			Spec: gatewayv1.HTTPRouteSpec{
				CommonRouteSpec: gatewayv1.CommonRouteSpec{
					ParentRefs: []gatewayv1.ParentReference{{Name: "gw"}},
				},
				Hostnames: []gatewayv1.Hostname{"example.com"},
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
	// The older route sorts last by name: a name-based order would lose.
	for _, route := range []*gatewayv1.HTTPRoute{
		newRoute("z-old", 2*time.Hour, "/x"),
		newRoute("a-new", 1*time.Hour, "/y"),
	} {
		if err := indexer.Add(route); err != nil {
			t.Fatalf("failed to add route: %v", err)
		}
	}
	c := &Controller{httprouteLister: gatewaylisters.NewHTTPRouteLister(indexer)}

	resources, _, _, _ := c.buildEnvoyResourcesForGateway(gw.DeepCopy())
	names := routeNamesForDomain(t, resources, "example.com")
	want := []string{"default-z-old-rule0-match0", "default-a-new-rule0-match0"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("the oldest route must win equal-precedence ties, got %v want %v", names, want)
	}
}

func Test_setProgrammedCondition(t *testing.T) {
	newGw := func(accepted metav1.ConditionStatus) *gatewayv1.Gateway {
		gw := &gatewayv1.Gateway{
			ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "default", Generation: 3},
		}
		meta.SetStatusCondition(&gw.Status.Conditions, metav1.Condition{
			Type:   string(gatewayv1.GatewayConditionAccepted),
			Status: accepted,
			Reason: "Test",
		})
		return gw
	}
	tests := []struct {
		name       string
		accepted   metav1.ConditionStatus
		xdsErr     error
		xdsPending bool
		wantStatus metav1.ConditionStatus
		wantReason string
		wantInMsg  string
	}{
		{
			name:       "not accepted takes precedence over everything",
			accepted:   metav1.ConditionFalse,
			xdsErr:     errors.New("bad regex"),
			xdsPending: true,
			wantStatus: metav1.ConditionFalse,
			wantReason: string(gatewayv1.GatewayReasonInvalid),
			wantInMsg:  "not accepted",
		},
		{
			name:       "xds error takes precedence over pending",
			accepted:   metav1.ConditionTrue,
			xdsErr:     errors.New("bad regex"),
			xdsPending: true,
			wantStatus: metav1.ConditionFalse,
			wantReason: "ReconciliationError",
			wantInMsg:  "bad regex",
		},
		{
			name:       "an oversized rejection is cut to fit a condition",
			accepted:   metav1.ConditionTrue,
			xdsErr:     errors.New("bad regex " + strings.Repeat("x", maxConditionMessageLength)),
			wantStatus: metav1.ConditionFalse,
			wantReason: "ReconciliationError",
			wantInMsg:  "bad regex",
		},
		{
			name:       "pending while Envoy has not answered",
			accepted:   metav1.ConditionTrue,
			xdsPending: true,
			wantStatus: metav1.ConditionUnknown,
			wantReason: string(gatewayv1.GatewayReasonPending),
			wantInMsg:  "Waiting for Envoy",
		},
		{
			name:       "programmed once Envoy acknowledged",
			accepted:   metav1.ConditionTrue,
			wantStatus: metav1.ConditionTrue,
			wantReason: string(gatewayv1.GatewayReasonProgrammed),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gw := newGw(tt.accepted)
			setProgrammedCondition(gw, tt.xdsErr, tt.xdsPending)
			cond := meta.FindStatusCondition(gw.Status.Conditions, string(gatewayv1.GatewayConditionProgrammed))
			if cond == nil {
				t.Fatal("Programmed condition was not set")
			}
			if cond.Status != tt.wantStatus || cond.Reason != tt.wantReason {
				t.Errorf("got %s/%s, want %s/%s", cond.Status, cond.Reason, tt.wantStatus, tt.wantReason)
			}
			if !strings.Contains(cond.Message, tt.wantInMsg) {
				t.Errorf("message %q does not contain %q", cond.Message, tt.wantInMsg)
			}
			if cond.ObservedGeneration != 3 {
				t.Errorf("observedGeneration %d, want 3", cond.ObservedGeneration)
			}
			if len(cond.Message) > maxConditionMessageLength {
				t.Errorf("message length %d exceeds the condition limit %d", len(cond.Message), maxConditionMessageLength)
			}
		})
	}
}

func Test_truncateConditionMessage(t *testing.T) {
	short := "Envoy rejected the configuration"
	if got := truncateConditionMessage(short); got != short {
		t.Errorf("a message within the limit must be kept, got %q", got)
	}
	exact := strings.Repeat("x", maxConditionMessageLength)
	if got := truncateConditionMessage(exact); got != exact {
		t.Errorf("a message of exactly the limit must be kept, got length %d", len(got))
	}

	// Two-byte characters, so that the cut point falls inside one.
	long := strings.Repeat("é", maxConditionMessageLength)
	got := truncateConditionMessage(long)
	if len(got) > maxConditionMessageLength {
		t.Errorf("truncated length %d exceeds the limit %d", len(got), maxConditionMessageLength)
	}
	if !utf8.ValidString(got) {
		t.Error("truncation split a UTF-8 sequence")
	}
	if !strings.HasSuffix(got, "...") {
		t.Errorf("truncation should be marked, got suffix %q", got[len(got)-8:])
	}
}

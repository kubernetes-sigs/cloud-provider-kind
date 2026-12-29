package controller

import (
	"testing"

	"k8s.io/client-go/rest"
)

func Test_selectRestConfig(t *testing.T) {
	internal := &rest.Config{Host: "https://internal:6443"}
	external := &rest.Config{Host: "https://external:6443"}

	tests := []struct {
		name           string
		internalConfig *rest.Config
		externalConfig *rest.Config
		host           string
		want           *rest.Config
		wantErr        bool
	}{
		{
			name:           "internal kubeconfig unavailable, external endpoint answered",
			internalConfig: nil,
			externalConfig: external,
			host:           external.Host,
			want:           external,
		},
		{
			name:           "external kubeconfig unavailable, internal endpoint answered",
			internalConfig: internal,
			externalConfig: nil,
			host:           internal.Host,
			want:           internal,
		},
		{
			name:           "both available, host matches internal",
			internalConfig: internal,
			externalConfig: external,
			host:           internal.Host,
			want:           internal,
		},
		{
			name:           "both available, host matches external",
			internalConfig: internal,
			externalConfig: external,
			host:           external.Host,
			want:           external,
		},
		{
			name:           "host matches neither available config",
			internalConfig: internal,
			externalConfig: external,
			host:           "https://other:6443",
			wantErr:        true,
		},
		{
			name:           "only external available but host does not match",
			internalConfig: nil,
			externalConfig: external,
			host:           internal.Host,
			wantErr:        true,
		},
		{
			name:           "both configs unavailable",
			internalConfig: nil,
			externalConfig: nil,
			host:           internal.Host,
			wantErr:        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := selectRestConfig(tt.internalConfig, tt.externalConfig, tt.host)
			if (err != nil) != tt.wantErr {
				t.Fatalf("selectRestConfig() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("selectRestConfig() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_clusterInstance(t *testing.T) {
	first, err := clusterInstance([]string{"aaa", "bbb"})
	if err != nil {
		t.Fatalf("clusterInstance() error = %v", err)
	}

	// The runtime lists containers in no guaranteed order.
	reordered, err := clusterInstance([]string{"bbb", "aaa"})
	if err != nil {
		t.Fatalf("clusterInstance() error = %v", err)
	}
	if reordered != first {
		t.Errorf("same nodes in another order: got %q, want %q", reordered, first)
	}

	recreated, err := clusterInstance([]string{"ccc", "ddd"})
	if err != nil {
		t.Fatalf("clusterInstance() error = %v", err)
	}
	if recreated == first {
		t.Errorf("recreated cluster has the same instance %q as the original", recreated)
	}

	// An HA cluster that lost or gained a control-plane node is a different
	// incarnation.
	if grown, _ := clusterInstance([]string{"aaa", "bbb", "eee"}); grown == first {
		t.Errorf("cluster with an extra control-plane node has the same instance %q", grown)
	}

	if _, err := clusterInstance(nil); err == nil {
		t.Error("clusterInstance(nil) succeeded, want an error for a cluster without control-plane nodes")
	}
}

func Test_ClusterFilter_Manages(t *testing.T) {
	tests := []struct {
		name   string
		filter ClusterFilter
		want   map[string]bool
	}{
		{
			name:   "zero filter manages everything",
			filter: ClusterFilter{},
			want:   map[string]bool{"kind": true, "ccm-kind": true},
		},
		{
			name:   "only",
			filter: ClusterFilter{Only: []string{"ccm-kind"}},
			want:   map[string]bool{"kind": false, "ccm-kind": true},
		},
		{
			name:   "ignore",
			filter: ClusterFilter{Ignore: []string{"ccm-kind"}},
			want:   map[string]bool{"kind": true, "ccm-kind": false},
		},
		{
			name:   "ignore wins over only",
			filter: ClusterFilter{Only: []string{"kind", "ccm-kind"}, Ignore: []string{"ccm-kind"}},
			want:   map[string]bool{"kind": true, "ccm-kind": false, "other": false},
		},
		{
			name:   "glob patterns",
			filter: ClusterFilter{Ignore: []string{"ccm-kind*"}},
			want:   map[string]bool{"kind": true, "ccm-kind": false, "ccm-kind-1234": false},
		},
		{
			name:   "glob in only",
			filter: ClusterFilter{Only: []string{"dev-?"}},
			want:   map[string]bool{"dev-1": true, "dev-12": false, "kind": false},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.filter.Validate(); err != nil {
				t.Fatalf("Validate() = %v", err)
			}
			for cluster, want := range tt.want {
				if got := tt.filter.Manages(cluster); got != want {
					t.Errorf("Manages(%q) = %v, want %v", cluster, got, want)
				}
			}
		})
	}
}

func Test_ClusterFilter_Validate(t *testing.T) {
	if err := (ClusterFilter{Only: []string{"kind["}}).Validate(); err == nil {
		t.Error("Validate() accepted a malformed pattern")
	}
	if err := (ClusterFilter{Ignore: []string{"kind["}}).Validate(); err == nil {
		t.Error("Validate() accepted a malformed ignore pattern")
	}
}

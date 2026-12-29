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

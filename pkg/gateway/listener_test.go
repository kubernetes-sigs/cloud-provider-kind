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
	"reflect"
	"testing"

	tlsv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/tls/v3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func tlsSecret(namespace, name string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Type:       corev1.SecretTypeTLS,
		Data: map[string][]byte{
			corev1.TLSCertKey:       []byte("-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"),
			corev1.TLSPrivateKeyKey: []byte("-----BEGIN PRIVATE KEY-----\nMIIB\n-----END PRIVATE KEY-----\n"),
		},
	}
}

func newSecretLister(t *testing.T, secrets ...*corev1.Secret) corev1listers.SecretLister {
	t.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for _, secret := range secrets {
		if err := indexer.Add(secret); err != nil {
			t.Fatalf("failed to add secret: %v", err)
		}
	}
	return corev1listers.NewSecretLister(indexer)
}

func httpsListener() gatewayv1.Listener {
	return gatewayv1.Listener{
		Name:     "https",
		Protocol: gatewayv1.HTTPSProtocolType,
		Port:     443,
		Hostname: ptr.To(gatewayv1.Hostname("example.test")),
		TLS: &gatewayv1.ListenerTLSConfig{
			CertificateRefs: []gatewayv1.SecretObjectReference{{Name: "cert"}},
		},
	}
}

// downstreamTLSContext returns the TLS context of the listener's filter chain,
// after checking that Envoy would accept it.
func downstreamTLSContext(t *testing.T, c *Controller, lis gatewayv1.Listener) *tlsv3.DownstreamTlsContext {
	t.Helper()
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "gw"}}
	filterChain, err := c.translateListenerToFilterChain(gw, lis, nil, "route-443", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := filterChain.FilterChainMatch.GetServerNames(); !reflect.DeepEqual(got, []string{string(*lis.Hostname)}) {
		t.Errorf("SNI match = %v, want [%s]", got, *lis.Hostname)
	}
	tlsContext := &tlsv3.DownstreamTlsContext{}
	if err := filterChain.TransportSocket.GetTypedConfig().UnmarshalTo(tlsContext); err != nil {
		t.Fatalf("failed to unmarshal the TLS context: %v", err)
	}
	if err := tlsContext.Validate(); err != nil {
		t.Fatalf("generated TLS context is invalid: %v", err)
	}
	return tlsContext
}

func TestHTTPSListenerAdvertisesHTTP2(t *testing.T) {
	c := &Controller{secretLister: newSecretLister(t, tlsSecret("default", "cert"))}

	common := downstreamTLSContext(t, c, httpsListener()).CommonTlsContext
	if len(common.TlsCertificates) != 1 {
		t.Errorf("got %d certificates, want 1", len(common.TlsCertificates))
	}
	if want := []string{"h2", "http/1.1"}; !reflect.DeepEqual(common.AlpnProtocols, want) {
		t.Errorf("ALPN = %v, want %v", common.AlpnProtocols, want)
	}
}

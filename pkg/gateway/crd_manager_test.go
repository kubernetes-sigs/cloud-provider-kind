package gateway

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"sigs.k8s.io/cloud-provider-kind/pkg/config"
)

func TestYAMLFilesApply(t *testing.T) {
	tests := []struct {
		name    string
		channel config.GatewayReleaseChannel
		// wantPolicies are the ValidatingAdmissionPolicies (and their bindings)
		// expected to be installed alongside the CRDs.
		wantPolicies []string
	}{
		{
			name:         "Stable release channel",
			channel:      config.Standard,
			wantPolicies: []string{"safe-upgrades.gateway.networking.k8s.io"},
		},
		{
			name:         "Experimental release channel",
			channel:      config.Experimental,
			wantPolicies: []string{"safe-upgrades.gateway.networking.k8s.io", "external-auth-headers.gateway.networking.k8s.io"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewSimpleDynamicClient(runtime.NewScheme())
			manager := CRDManager{dynamicClient: client}

			if err := manager.InstallCRDs(t.Context(), tt.channel); err != nil {
				t.Fatalf("couldn't install CRDs: %v", err)
			}

			crdGVR := installableKinds[crdAPIVersion+"/"+crdKind].gvr
			if _, err := client.Resource(crdGVR).Get(t.Context(), "httproutes.gateway.networking.k8s.io", metav1.GetOptions{}); err != nil {
				t.Errorf("HTTPRoute CRD was not installed: %v", err)
			}

			vapGVR := installableKinds[admissionAPIVersion+"/"+vapKind].gvr
			bindingGVR := installableKinds[admissionAPIVersion+"/"+vapBindingKind].gvr
			for _, name := range tt.wantPolicies {
				if _, err := client.Resource(vapGVR).Get(t.Context(), name, metav1.GetOptions{}); err != nil {
					t.Errorf("ValidatingAdmissionPolicy %q was not installed: %v", name, err)
				}
				if _, err := client.Resource(bindingGVR).Get(t.Context(), name, metav1.GetOptions{}); err != nil {
					t.Errorf("ValidatingAdmissionPolicyBinding %q was not installed: %v", name, err)
				}
			}
		})
	}
}

// TestInstallCRDsToleratesMissingPolicyAPI checks that a cluster without the
// admissionregistration.k8s.io/v1 ValidatingAdmissionPolicy resources still
// gets its CRDs installed.
func TestInstallCRDsToleratesMissingPolicyAPI(t *testing.T) {
	client := fake.NewSimpleDynamicClient(runtime.NewScheme())
	client.PrependReactor("create", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
		gvr := action.GetResource()
		if gvr.Group != admissionGroup {
			return false, nil, nil
		}
		return true, nil, errors.NewNotFound(schema.GroupResource{Group: gvr.Group, Resource: gvr.Resource}, "")
	})
	manager := CRDManager{dynamicClient: client}

	if err := manager.InstallCRDs(context.Background(), config.Experimental); err != nil {
		t.Fatalf("installation must not fail when the policy API is missing: %v", err)
	}

	crdGVR := installableKinds[crdAPIVersion+"/"+crdKind].gvr
	if _, err := client.Resource(crdGVR).Get(t.Context(), "httproutes.gateway.networking.k8s.io", metav1.GetOptions{}); err != nil {
		t.Errorf("HTTPRoute CRD was not installed: %v", err)
	}
}

// TestInstallCRDsFailsOnCRDError checks that a CRD that cannot be created is
// still a hard failure.
func TestInstallCRDsFailsOnCRDError(t *testing.T) {
	client := fake.NewSimpleDynamicClient(runtime.NewScheme())
	client.PrependReactor("create", crdResource, func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.NewForbidden(schema.GroupResource{Group: crdGroup, Resource: crdResource}, "", nil)
	})
	manager := CRDManager{dynamicClient: client}

	if err := manager.InstallCRDs(t.Context(), config.Standard); err == nil {
		t.Fatal("expected an error when a CRD cannot be created")
	}
}

package gateway

import (
	"context"
	"embed"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"

	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	"sigs.k8s.io/cloud-provider-kind/pkg/config"
)

//go:embed crds/standard/*.yaml crds/experimental/*.yaml
var crdFS embed.FS

const (
	crdsDir = "crds" // Base directory within the embedded FS
	// use constants to avoid the dependency on apiextensions
	crdKind       = "CustomResourceDefinition"
	crdResource   = "customresourcedefinitions"
	crdGroup      = "apiextensions.k8s.io"
	crdVersion    = "v1"
	crdAPIVersion = "apiextensions.k8s.io/v1"

	admissionGroup      = "admissionregistration.k8s.io"
	admissionVersion    = "v1"
	admissionAPIVersion = "admissionregistration.k8s.io/v1"
	vapKind             = "ValidatingAdmissionPolicy"
	vapResource         = "validatingadmissionpolicies"
	vapBindingKind      = "ValidatingAdmissionPolicyBinding"
	vapBindingResource  = "validatingadmissionpolicybindings"
)

// installableKind describes an object kind found in the embedded bundle and
// where to create it.
type installableKind struct {
	gvr schema.GroupVersionResource
	// optional kinds are skipped with a warning when the API server does not
	// serve them, instead of failing the installation. ValidatingAdmissionPolicy
	// is only available on Kubernetes 1.30 and newer.
	optional bool
}

// installableKinds maps "apiVersion/kind" to the resource it is created as.
var installableKinds = map[string]installableKind{
	crdAPIVersion + "/" + crdKind: {
		gvr: schema.GroupVersionResource{Group: crdGroup, Version: crdVersion, Resource: crdResource},
	},
	admissionAPIVersion + "/" + vapKind: {
		gvr:      schema.GroupVersionResource{Group: admissionGroup, Version: admissionVersion, Resource: vapResource},
		optional: true,
	},
	admissionAPIVersion + "/" + vapBindingKind: {
		gvr:      schema.GroupVersionResource{Group: admissionGroup, Version: admissionVersion, Resource: vapBindingResource},
		optional: true,
	},
}

// CRDManager handles the installation of Gateway API CRDs.
type CRDManager struct {
	dynamicClient dynamic.Interface
}

// NewCRDManager creates a new CRDManager instance.
// It attempts to load in-cluster config first, then falls back to kubeconfig.
func NewCRDManager(config *rest.Config) (*CRDManager, error) {
	dynamicClient, err := dynamic.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("failed to create dynamic client: %w", err)
	}

	return &CRDManager{
		dynamicClient: dynamicClient,
	}, nil
}

// InstallCRDs reads the Gateway API bundle for the channel from the embedded
// filesystem and creates its resources in the cluster.
func (m *CRDManager) InstallCRDs(ctx context.Context, channelDir config.GatewayReleaseChannel) error {
	// embed.FS always uses Unix path names
	targetDir := path.Join(crdsDir, string(channelDir))

	klog.Infof("Walking embedded directory for channel %q: %s", channelDir, targetDir)
	err := fs.WalkDir(crdFS, targetDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("error walking embedded fs at %q: %w", path, err)
		}

		// Skip directories
		if d.IsDir() {
			// Skip the root directory itself, only process files within it
			if path == targetDir {
				klog.V(4).Infof("Entering directory: %s", path)
				return nil
			}
			klog.V(4).Infof("Skipping directory: %s", path)
			return nil // Continue walking
		}

		// Skip the kustomize files
		if strings.HasSuffix(path, "kustomization.yaml") {
			return nil
		}

		// Process only YAML files
		if !strings.HasSuffix(path, ".yaml") && !strings.HasSuffix(path, ".yml") {
			klog.V(4).Infof("Skipping non-yaml file: %s", path)
			return nil
		}

		klog.Infof("Processing embedded CRD file: %s", path)
		file, err := crdFS.Open(path)
		if err != nil {
			return fmt.Errorf("failed to open embedded file %q: %w", path, err)
		}
		defer file.Close()

		// Use a YAML decoder to handle multi-document files
		decoder := yaml.NewYAMLOrJSONDecoder(file, 4096)
		for {
			obj := &unstructured.Unstructured{}
			if err := decoder.Decode(obj); err != nil {
				if err == io.EOF {
					break // End of file
				}
				return fmt.Errorf("failed to decode YAML document from %q: %w", path, err)
			}

			kind, ok := installableKinds[obj.GetAPIVersion()+"/"+obj.GetKind()]
			if !ok {
				klog.Warningf("Skipping object in %q with unexpected kind/apiVersion: %s/%s", path, obj.GetAPIVersion(), obj.GetKind())
				continue
			}

			name := obj.GetName()
			klog.Infof("Attempting to create %s: %s", obj.GetKind(), name)
			_, createErr := m.dynamicClient.Resource(kind.gvr).Create(ctx, obj, metav1.CreateOptions{})
			switch {
			case createErr == nil:
				klog.Infof("Successfully created %s: %s", obj.GetKind(), name)
			case errors.IsAlreadyExists(createErr):
				klog.Infof("%s %q already exists, skipping creation.", obj.GetKind(), name)
				// TODO: Consider updating/patching if needed, but create-if-not-exists is often sufficient.
			case kind.optional && errors.IsNotFound(createErr):
				// A 404 on create means the API server does not serve the resource.
				klog.Warningf("Skipping %s %q: the API server does not serve %s (requires Kubernetes 1.30 or newer): %v", obj.GetKind(), name, kind.gvr.GroupResource(), createErr)
			default:
				return fmt.Errorf("failed to create %s %q from file %q: %w", obj.GetKind(), name, path, createErr)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("error processing embedded Gateway API bundle from %s: %w", targetDir, err)
	}

	klog.Info("Finished processing embedded Gateway API bundle.")
	return nil
}

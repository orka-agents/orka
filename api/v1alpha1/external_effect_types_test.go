package v1alpha1

import (
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
)

func TestExternalEffectRegisteredWithScheme(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	if _, err := scheme.New(GroupVersion.WithKind("ExternalEffect")); err != nil {
		t.Fatalf("ExternalEffect is not registered: %v", err)
	}
}

package api

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func TestAuthorizeRepositoryScanDependencyBundleUse(t *testing.T) {
	scan := func(claim, image string) *corev1alpha1.RepositoryScan {
		return &corev1alpha1.RepositoryScan{
			ObjectMeta: metav1.ObjectMeta{Name: "scan", Namespace: "team-a"},
			Spec: corev1alpha1.RepositoryScanSpec{PatchVerification: &corev1alpha1.RepositoryScanPatchVerificationSpec{
				DependencyResolution: &corev1alpha1.RepositoryScanDependencyResolutionSpec{BundleClaimName: claim, ResolverImage: image},
			}},
		}
	}
	newPoC := scan("bundles", "a")
	newPoC.Spec.PoCExecution = &corev1alpha1.RepositoryScanPoCExecutionSpec{Image: "x"}
	newCommand := scan("bundles", "a")
	newCommand.Spec.PatchVerification.Command = "cat /opt/orka-deps/x"
	for name, tc := range map[string]struct {
		scan     *corev1alpha1.RepositoryScan
		previous *corev1alpha1.RepositoryScanSpec
		allowed  bool
		reviews  int
		wantErr  bool
	}{
		"no resolution":            {scan: &corev1alpha1.RepositoryScan{}},
		"allowed":                  {scan: scan("bundles", "a"), allowed: true, reviews: 1},
		"denied":                   {scan: scan("orka-store", "a"), reviews: 1, wantErr: true},
		"unchanged on update":      {scan: scan("bundles", "a"), previous: &scan("bundles", "a").Spec},
		"changed image on update":  {scan: scan("bundles", "b"), previous: &scan("bundles", "a").Spec, reviews: 1, wantErr: true},
		"changed proof of concept": {scan: newPoC, previous: &scan("bundles", "a").Spec, reviews: 1, wantErr: true},
		"changed command":          {scan: newCommand, previous: &scan("bundles", "a").Spec, reviews: 1, wantErr: true},
		"added resolution on edit": {scan: scan("bundles", "a"), previous: &corev1alpha1.RepositoryScanSpec{}, reviews: 1, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			var reviewed []authorizationv1.ResourceAttributes
			clientset := kubefake.NewSimpleClientset()
			clientset.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
				review := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
				reviewed = append(reviewed, *review.Spec.ResourceAttributes)
				review.Status.Allowed = tc.allowed
				return true, review, nil
			})
			err := authorizeRepositoryScanDependencyBundleUse(context.Background(), clientset,
				&UserInfo{AuthType: AuthTypeTokenReview, Username: "alice"}, tc.scan, tc.previous)
			require.Equal(t, tc.wantErr, err != nil)
			require.Len(t, reviewed, tc.reviews)
			for _, attributes := range reviewed {
				require.Equal(t, authorizationv1.ResourceAttributes{
					Namespace: "team-a", Verb: "use", Version: "v1", Resource: "persistentvolumeclaims",
					Name: tc.scan.Spec.PatchVerification.DependencyResolution.BundleClaimName,
				}, attributes)
			}
		})
	}
}

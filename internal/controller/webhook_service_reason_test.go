package controller

import (
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"syscall"
	"testing"

	"k8s.io/client-go/kubernetes/scheme"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/orka-agents/orka/internal/taskwebhook"
)

func TestResolveWebhookTargetNamesServiceReadFailure(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"timeout": {context.DeadlineExceeded, `validating webhook service "hooks.default.svc": request timed out`},
		"transport timeout": {
			&url.Error{Op: "Get", URL: "https://10.0.0.1:443/api/v1/services", Err: &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}},
			`validating webhook service "hooks.default.svc": request timed out`,
		},
		"refused": {
			&url.Error{Op: "Get", URL: "https://10.0.0.1:443/api/v1/services", Err: &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}},
			`validating webhook service "hooks.default.svc": connection refused`,
		},
		"other": {errors.New("tls: bad certificate for 10.0.0.1"), `validating webhook service "hooks.default.svc": request failed without an API status`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			reader := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(context.Context, ctrlclient.WithWatch, ctrlclient.ObjectKey, ctrlclient.Object, ...ctrlclient.GetOption) error {
					return tc.err
				},
			}).Build()
			_, err := resolveWebhookTarget(t.Context(), reader, "http://hooks.default.svc/notify", "default", taskwebhook.PublicAddressPolicy)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("resolveWebhookTarget() error = %v, want %q", err, tc.want)
			}
		})
	}
}

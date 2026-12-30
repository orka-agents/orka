package controller

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestValidateToolHTTPURLStopsLookupWhenCanceled(t *testing.T) {
	previous := net.DefaultResolver
	t.Cleanup(func() { net.DefaultResolver = previous })
	started := make(chan struct{}, 1)
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			select {
			case started <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = (&ToolReconciler{}).validateToolHTTPURL(ctx, "https://tool.example.com/run", false)
	}()

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the Tool host was not looked up")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the lookup kept running after its context was canceled")
	}
}

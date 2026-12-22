package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/orka-agents/orka/internal/api"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const teammateTestCaller = "system:serviceaccount:orka-system:orka-admission"

type teammateTestStore struct {
	claim storagev1.TeammateClaim
	turn  storagev1.TeammateTurn
	err   error
	calls int
}

func (s *teammateTestStore) ReconcileTeammateClaim(
	context.Context, storagev1.TeammateClaimRequest,
) (storagev1.TeammateClaim, error) {
	s.calls++
	return s.claim, s.err
}

func (s *teammateTestStore) AdvanceTeammateTurn(
	context.Context, storagev1.TeammateTurnRequest,
) (storagev1.TeammateTurn, error) {
	s.calls++
	return s.turn, s.err
}

func teammateTestTokenFile(t *testing.T, token string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func teammateTestClient(t *testing.T, handler http.HandlerFunc) *teammateEvidenceClient {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	evidence, err := newTeammateEvidenceClient(server.URL, teammateTestTokenFile(t, t.Name()))
	if err != nil {
		t.Fatal(err)
	}
	return evidence
}

func teammateTestScope() storagev1.TeammateScope {
	return storagev1.TeammateScope{
		Namespace: "demo", UID: "mate-uid", Issuer: "private-issuer", Subject: "private-subject", Generation: 3,
	}
}

type teammateInspection struct {
	claim    storagev1.TeammateClaim
	claimErr error
	turn     storagev1.TeammateTurn
	turnErr  error
}

func inspectTeammate(t *testing.T, evidence *teammateEvidenceClient, entryID string) teammateInspection {
	t.Helper()
	var got teammateInspection
	got.claim, got.claimErr = evidence.ReconcileTeammateClaim(t.Context(), storagev1.TeammateClaimRequest{
		TeammateScope: teammateTestScope(), Action: "inspect",
	})
	got.turn, got.turnErr = evidence.AdvanceTeammateTurn(t.Context(), storagev1.TeammateTurnRequest{
		TeammateScope: teammateTestScope(), Action: "inspect", EntryID: entryID,
	})
	return got
}

func TestTeammateEvidenceClientReadsControllerRoutes(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := authenticationv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
			review, ok := obj.(*authenticationv1.TokenReview)
			if !ok {
				return errors.New("unexpected create")
			}
			review.Status = authenticationv1.TokenReviewStatus{
				Authenticated: review.Spec.Token == t.Name(),
				Audiences:     review.Spec.Audiences,
				User: authenticationv1.UserInfo{
					Username: teammateTestCaller,
					Extra: map[string]authenticationv1.ExtraValue{
						"authentication.kubernetes.io/pod-name": {"orka-admission-0"},
						"authentication.kubernetes.io/pod-uid":  {"pod-uid"},
					},
				},
			}
			return nil
		},
	}).Build()
	clientset := kubefake.NewClientset()
	clientset.PrependReactor("create", "subjectaccessreviews",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			review := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
			review.Status.Allowed = true
			return true, review, nil
		})
	store := &teammateTestStore{
		claim: storagev1.TeammateClaim{
			UID: "mate-uid", AgentUID: "agent-uid", ServiceAccountUID: "account-uid", State: "Held",
			ActiveEntryID: "entry-1", Generation: 3, StopGeneration: 2, Epoch: 5,
		},
		turn: storagev1.TeammateTurn{
			EntryID: "entry-1", TaskName: "turn-task", TaskUID: "task-uid", State: "Bound",
			ClaimGeneration: 7, StopGeneration: 2, Epoch: 5, LeaseUntil: time.Unix(1_800_000_000, 0).UTC(),
		},
	}
	app := fiber.New()
	api.RegisterTeammateEvidenceRoutes(app, api.TeammateEvidenceConfig{
		Client: kube, Clientset: clientset, Store: store, CallerUsernames: []string{teammateTestCaller},
	})
	evidence := teammateTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		response, err := app.Test(r)
		if err != nil {
			t.Errorf("serve evidence: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		defer func() { _ = response.Body.Close() }()
		w.WriteHeader(response.StatusCode)
		if _, err := io.Copy(w, response.Body); err != nil {
			t.Errorf("copy evidence: %v", err)
		}
	})

	got := inspectTeammate(t, evidence, "entry-1")
	if got.claimErr != nil || got.claim != store.claim {
		t.Fatalf("claim = %+v, %v", got.claim, got.claimErr)
	}
	turn, want := got.turn, store.turn
	if got.turnErr != nil || turn.EntryID != want.EntryID ||
		turn.TaskName != want.TaskName || turn.TaskUID != want.TaskUID ||
		turn.State != want.State || turn.ClaimGeneration != want.ClaimGeneration || turn.Epoch != want.Epoch ||
		turn.StopGeneration != want.StopGeneration || !turn.LeaseUntil.Equal(want.LeaseUntil) {
		t.Fatalf("turn = %+v, %v", turn, got.turnErr)
	}

	store.err = storagev1.ErrNotFound
	got = inspectTeammate(t, evidence, "")
	if !errors.Is(got.claimErr, storagev1.ErrNotFound) || !errors.Is(got.turnErr, storagev1.ErrNotFound) {
		t.Fatalf("absent evidence errors = %v, %v", got.claimErr, got.turnErr)
	}
	if store.calls != 4 {
		t.Fatalf("store calls = %d, want 4", store.calls)
	}
}

func TestTeammateEvidenceClientOnlyInspects(t *testing.T) {
	evidence := teammateTestClient(t, func(http.ResponseWriter, *http.Request) {
		t.Error("a refused action reached the controller")
	})
	for _, action := range []string{"", "reserve", "activate", "suspend", "resume",
		"releasePending", "retire", "purge", "release"} {
		request := storagev1.TeammateClaimRequest{TeammateScope: teammateTestScope(), Action: action}
		if _, err := evidence.ReconcileTeammateClaim(t.Context(), request); !errors.Is(err, errTeammateEvidenceReadOnly) {
			t.Errorf("claim action %q error = %v", action, err)
		}
	}
	for _, action := range []string{"", "claim", "bind", "begin", "replay", "stage", "finish", "adopt"} {
		request := storagev1.TeammateTurnRequest{TeammateScope: teammateTestScope(), Action: action}
		if _, err := evidence.AdvanceTeammateTurn(t.Context(), request); !errors.Is(err, errTeammateEvidenceReadOnly) {
			t.Errorf("turn action %q error = %v", action, err)
		}
	}
}

func TestTeammateEvidenceClientFailsClosed(t *testing.T) {
	respond := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	for _, test := range []struct {
		name    string
		handler http.HandlerFunc
	}{
		{"missing route", respond(http.StatusNotFound, `{"error":"private"}`)},
		{"forbidden", respond(http.StatusForbidden, `{"error":"private"}`)},
		{"redirect", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/elsewhere" {
				t.Error("followed a redirect")
			}
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		}},
		{"malformed", respond(http.StatusOK, `private`)},
		{"no decision", respond(http.StatusOK, `{"namespace":"demo","teammateUID":"mate-uid"}`)},
		{"other Teammate", respond(http.StatusOK, `{"namespace":"demo","teammateUID":"other","found":false}`)},
		{"other namespace", respond(http.StatusOK, `{"namespace":"other","teammateUID":"mate-uid","found":false}`)},
		{"empty record", respond(http.StatusOK, `{"namespace":"demo","teammateUID":"mate-uid","found":true}`)},
		{"mismatched records", respond(http.StatusOK,
			`{"namespace":"demo","teammateUID":"mate-uid","found":true,"claim":{"uid":"other"},"turn":{"entryID":"other"}}`)},
		{"contradiction", respond(http.StatusOK,
			`{"namespace":"demo","teammateUID":"mate-uid","found":false,`+
				`"claim":{"uid":"mate-uid"},"turn":{"entryID":"entry-1"}}`)},
		{"oversized", respond(http.StatusOK, strings.Repeat(" ", teammateEvidenceMaxResponseBytes)+
			`{"namespace":"demo","teammateUID":"mate-uid","found":false}`)},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := inspectTeammate(t, teammateTestClient(t, test.handler), "entry-1")
			for _, err := range []error{got.claimErr, got.turnErr} {
				if err == nil || errors.Is(err, storagev1.ErrNotFound) || strings.Contains(err.Error(), "private") {
					t.Errorf("evidence error = %v", err)
				}
			}
		})
	}
	got := inspectTeammate(t, &teammateEvidenceClient{}, "entry-1")
	if !errors.Is(got.claimErr, errTeammateEvidenceUnconfigured) ||
		!errors.Is(got.turnErr, errTeammateEvidenceUnconfigured) {
		t.Fatalf("unconfigured errors = %v, %v", got.claimErr, got.turnErr)
	}
}

func TestTeammateEvidenceClientSendsOnlyOpaqueScopeAndRotatedToken(t *testing.T) {
	var authorizations []string
	evidence := teammateTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		authorizations = append(authorizations, r.Header.Get("Authorization"))
		if r.Method != http.MethodGet || r.ContentLength > 0 || strings.Contains(r.URL.String(), "private") {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"namespace":"demo","teammateUID":"mate-uid","found":false}`)
	})
	request := storagev1.TeammateClaimRequest{TeammateScope: teammateTestScope(), Action: "inspect"}
	for _, token := range []string{"first", "second"} {
		if err := os.WriteFile(evidence.tokenFile, []byte(token+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := evidence.ReconcileTeammateClaim(t.Context(), request); !errors.Is(err, storagev1.ErrNotFound) {
			t.Fatalf("evidence error = %v", err)
		}
	}
	if len(authorizations) != 2 || authorizations[0] != "Bearer first" || authorizations[1] != "Bearer second" {
		t.Fatal("the client did not reread its token")
	}
	if err := os.Remove(evidence.tokenFile); err != nil {
		t.Fatal(err)
	}
	if _, err := evidence.ReconcileTeammateClaim(t.Context(), request); !errors.Is(err, storagev1.ErrUnavailable) {
		t.Fatalf("missing token error = %v", err)
	}
	if len(authorizations) != 2 {
		t.Fatal("the client sent a request without a token")
	}
}

func TestNewTeammateEvidenceClientValidatesEndpoint(t *testing.T) {
	t.Parallel()
	for rawURL, valid := range map[string]bool{
		"http://orka-api.orka-system.svc:8080":               true,
		"http://orka-api.orka-system.svc.cluster.local:8080": true,
		"https://orka.example.com":                           true,
		"http://127.0.0.1:8080/":                             true,
		"http://orka.example.com":                            false,
		"http://fixture-reader@orka-api.orka-system.svc":     false,
		"https://orka.example.com/base":                      false,
		"https://orka.example.com?namespace=demo":            false,
		"ftp://orka-api.orka-system.svc":                     false,
		"orka-api.orka-system.svc:8080":                      false,
	} {
		_, err := newTeammateEvidenceClient(rawURL, "/token")
		if (err == nil) != valid {
			t.Errorf("endpoint %q error = %v, want valid %t", rawURL, err, valid)
		}
		if err != nil && strings.Contains(err.Error(), "fixture-reader") {
			t.Errorf("endpoint error exposes its input: %v", err)
		}
	}
	if _, err := newTeammateEvidenceClient("https://orka.example.com", " "); err == nil {
		t.Error("an empty token file was accepted")
	}
}

func TestTeammateOptions(t *testing.T) {
	bind := func(t *testing.T, args ...string) teammateOptions {
		t.Helper()
		var opts teammateOptions
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		var usage strings.Builder
		fs.SetOutput(&usage)
		opts.bind(fs)
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		fs.PrintDefaults()
		if strings.Contains(usage.String(), "private-owner") {
			t.Error("flag usage exposes enrolled owners")
		}
		return opts
	}
	for _, name := range []string{
		"ORKA_TEAMMATE_OWNERS", "ORKA_TEAMMATE_EVIDENCE_URL", "ORKA_TEAMMATE_EVIDENCE_TOKEN_FILE",
	} {
		t.Setenv(name, "")
	}
	t.Setenv("ORKA_TEAMMATES_ENABLED", "")

	settings, err := bind(t).resolve()
	if err != nil {
		t.Fatalf("disabled configuration: %v", err)
	}
	enrolled, err := settings.owners.TeammateOwnerEnrolled(t.Context(), "https://login.example.org", "4127")
	if err != nil || enrolled {
		t.Fatalf("empty registry enrolled an owner: %t, %v", enrolled, err)
	}
	if got := inspectTeammate(t, settings.evidence, ""); !errors.Is(got.claimErr, errTeammateEvidenceUnconfigured) {
		t.Fatalf("disabled evidence error = %v", got.claimErr)
	}

	t.Setenv("ORKA_TEAMMATES_ENABLED", "true")
	if _, err := bind(t).resolve(); err == nil {
		t.Error("enabled Teammates started without an evidence endpoint")
	}
	if _, err := bind(t, "--teammate-evidence-url=http://orka-api.orka-system.svc:8080").resolve(); err != nil {
		t.Errorf("enabled configuration: %v", err)
	}
	t.Setenv("ORKA_TEAMMATE_OWNERS", "private-owner")
	if opts := bind(t); opts.owners != "private-owner" {
		t.Error("the owner registry ignored its environment variable")
	}
	if opts := bind(t, "--teammate-owners="); opts.owners != "" {
		t.Error("the owner flag did not override its environment variable")
	}
	t.Setenv("ORKA_TEAMMATES_ENABLED", "sometimes")
	if _, err := bind(t).resolve(); err == nil {
		t.Error("a malformed enabled value was accepted")
	}
}

package workspacecredential

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	testNamespace = "default"
	testUID       = types.UID("secret-uid")
	testDataKey   = "token"
	testTokenOne  = "token-material-one"
	testTokenTwo  = "token-material-two"
)

var (
	testKey            = []byte(strings.Repeat("k", 32))
	testAuthority      = "sha256:" + strings.Repeat("a", 64)
	testOtherAuthority = "sha256:" + strings.Repeat("b", 64)
)

func testSecret(uid types.UID, resourceVersion, token, authority, boundAuthority string) *corev1.Secret {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: "credential", UID: uid, ResourceVersion: resourceVersion},
		Data:       map[string][]byte{testDataKey: []byte(token)},
	}
	if authority != "" {
		secret.Annotations = map[string]string{AuthorityAnnotation: authority}
	}
	if boundAuthority != "" {
		secret.Data[AuthorityBindingKey] = []byte(AuthorityBinding(string(uid), testDataKey, boundAuthority, []byte(token)))
	}
	return secret
}

func TestFreezeRecordsFingerprintAndVerifiedAuthority(t *testing.T) {
	frozen := Freeze(testKey, testSecret(testUID, "1", testTokenOne, testAuthority, testAuthority), testNamespace, testDataKey)
	if frozen.Scheme != SchemeV1 || frozen.SecretUID != string(testUID) || frozen.ResourceVersion != "1" ||
		!ValidFingerprint(frozen.Fingerprint) || frozen.Authority != testAuthority {
		t.Fatalf("Freeze() = %#v", frozen)
	}
	if strings.Contains(frozen.Fingerprint, testTokenOne) {
		t.Fatal("fingerprint contains credential material")
	}
	if unbound := Freeze(testKey, testSecret(testUID, "1", testTokenOne, testAuthority, ""), testNamespace, testDataKey); unbound.Authority != "" {
		t.Fatalf("an annotation without a binding was frozen: %#v", unbound)
	}
	if keyless := Freeze(nil, testSecret(testUID, "1", testTokenOne, testAuthority, testAuthority), testNamespace, testDataKey); keyless.Fingerprint != "" || keyless.Authority != testAuthority {
		t.Fatalf("Freeze() without a key = %#v", keyless)
	}
}

func TestFingerprintIsKeyedAndBoundToSecretAndDataKey(t *testing.T) {
	base := Fingerprint(testKey, testNamespace, string(testUID), testDataKey, []byte(testTokenOne))
	if base != Fingerprint(testKey, testNamespace, string(testUID), testDataKey, []byte(testTokenOne)) {
		t.Fatal("fingerprint is not deterministic")
	}
	for name, other := range map[string]string{
		"key":       Fingerprint([]byte(strings.Repeat("j", 32)), testNamespace, string(testUID), testDataKey, []byte(testTokenOne)),
		"namespace": Fingerprint(testKey, "other", string(testUID), testDataKey, []byte(testTokenOne)),
		"uid":       Fingerprint(testKey, testNamespace, "other-uid", testDataKey, []byte(testTokenOne)),
		"data key":  Fingerprint(testKey, testNamespace, string(testUID), "password", []byte(testTokenOne)),
		"material":  Fingerprint(testKey, testNamespace, string(testUID), testDataKey, []byte(testTokenTwo)),
	} {
		if other == base {
			t.Fatalf("fingerprint does not depend on the %s", name)
		}
	}
	if Fingerprint(nil, testNamespace, string(testUID), testDataKey, []byte(testTokenOne)) != "" {
		t.Fatal("fingerprint without a key must be empty")
	}
}

func TestVerifiedAuthorityRequiresAnExactBinding(t *testing.T) {
	material := []byte(testTokenOne)
	valid := testSecret(testUID, "1", testTokenOne, testAuthority, testAuthority)
	if VerifiedAuthority(valid, testDataKey, material) != testAuthority {
		t.Fatal("a valid binding was not verified")
	}
	trailingNewline := valid.DeepCopy()
	trailingNewline.Data[AuthorityBindingKey] = append(trailingNewline.Data[AuthorityBindingKey], '\n')
	if VerifiedAuthority(trailingNewline, testDataKey, material) != testAuthority {
		t.Fatal("a binding with a trailing newline was not verified")
	}
	copiedFromOtherKey := valid.DeepCopy()
	copiedFromOtherKey.Data[AuthorityBindingKey] = []byte(AuthorityBinding(string(testUID), "password", testAuthority, material))
	uppercase := valid.DeepCopy()
	uppercase.Data[AuthorityBindingKey] = []byte(strings.ToUpper(string(valid.Data[AuthorityBindingKey])))
	otherUID := valid.DeepCopy()
	otherUID.Data[AuthorityBindingKey] = []byte(AuthorityBinding("other-uid", testDataKey, testAuthority, material))
	malformed := valid.DeepCopy()
	malformed.Annotations[AuthorityAnnotation] = "sha256:" + strings.Repeat("A", 64)
	for name, secret := range map[string]*corev1.Secret{
		"binding for another data key": copiedFromOtherKey,
		"uppercase binding":            uppercase,
		"binding for another Secret":   otherUID,
		"malformed annotation":         malformed,
		"stale material":               testSecret(testUID, "2", testTokenTwo, testAuthority, ""),
	} {
		if got := VerifiedAuthority(secret, testDataKey, Material(secret, testDataKey)); got != "" {
			t.Fatalf("%s: VerifiedAuthority() = %q, want none", name, got)
		}
	}
	if VerifiedAuthority(valid, AuthorityBindingKey, material) != "" {
		t.Fatal("the binding key itself cannot be the credential key")
	}
}

//nolint:gocyclo // One table covers every verification rule and code.
func TestVerify(t *testing.T) {
	queued := testSecret(testUID, "1", testTokenOne, testAuthority, testAuthority)
	frozen := Freeze(testKey, queued, testNamespace, testDataKey)
	unannotated := Freeze(testKey, testSecret(testUID, "1", testTokenOne, "", ""), testNamespace, testDataKey)
	keyless := Freeze(nil, queued, testNamespace, testDataKey)
	legacy := Frozen{Namespace: testNamespace, SecretUID: string(testUID), SecretKey: testDataKey, ResourceVersion: "1"}
	staleBinding := testSecret(testUID, "3", testTokenTwo, testAuthority, "")
	staleBinding.Data[AuthorityBindingKey] = queued.Data[AuthorityBindingKey]
	for _, test := range []struct {
		name   string
		frozen Frozen
		secret *corev1.Secret
		key    []byte
		bearer bool
		want   string
	}{
		{name: "unchanged", frozen: frozen, secret: queued, key: testKey, bearer: true},
		{name: "same value re-applied", frozen: unannotated, secret: testSecret(testUID, "2", testTokenOne, "", ""), key: testKey, bearer: true},
		{name: "same authority rotated", frozen: frozen, secret: testSecret(testUID, "2", testTokenTwo, testAuthority, testAuthority), key: testKey, bearer: true},
		{name: "same authority rotated without a key", frozen: keyless, secret: testSecret(testUID, "2", testTokenTwo, testAuthority, testAuthority), bearer: true},
		{name: "keyless binding unchanged", frozen: keyless, secret: queued, bearer: false},
		{name: "keyless binding re-applied", frozen: keyless, secret: testSecret(testUID, "2", testTokenOne, testAuthority, testAuthority), bearer: false, want: CodeAuthorityUnverified},
		{name: "fingerprint key lost", frozen: unannotated, secret: queued, bearer: true, want: CodeAuthorityUnverified},
		{name: "rotated without an authority", frozen: unannotated, secret: testSecret(testUID, "2", testTokenTwo, "", ""), key: testKey, bearer: true, want: CodeAuthorityUnverified},
		{name: "rotated with a stale binding", frozen: frozen, secret: staleBinding, key: testKey, bearer: true, want: CodeAuthorityUnverified},
		{name: "rotated under an authority for a commit signing key", frozen: frozen, secret: testSecret(testUID, "2", testTokenTwo, testAuthority, testAuthority), key: testKey, want: CodeAuthorityUnverified},
		{name: "authority changed", frozen: frozen, secret: testSecret(testUID, "2", testTokenTwo, testOtherAuthority, testOtherAuthority), key: testKey, bearer: true, want: CodeAuthorityChanged},
		{name: "authority changed without new material", frozen: frozen, secret: testSecret(testUID, "2", testTokenOne, testOtherAuthority, testOtherAuthority), key: testKey, bearer: true, want: CodeAuthorityChanged},
		{name: "authority removed", frozen: frozen, secret: testSecret(testUID, "2", testTokenOne, "", ""), key: testKey, bearer: true, want: CodeAuthorityChanged},
		{name: "deleted", frozen: frozen, key: testKey, bearer: true, want: CodeSecretMissing},
		{name: "deleted and recreated", frozen: frozen, secret: testSecret("recreated-uid", "5", testTokenOne, testAuthority, testAuthority), key: testKey, bearer: true, want: CodeSecretReplaced},
		{name: "credential key emptied", frozen: frozen, secret: testSecret(testUID, "2", " \n", testAuthority, ""), key: testKey, bearer: true, want: CodeSecretMissing},
		{name: "legacy unchanged", frozen: legacy, secret: queued, bearer: true},
		{name: "legacy re-applied", frozen: legacy, secret: testSecret(testUID, "2", testTokenOne, testAuthority, testAuthority), key: testKey, bearer: true, want: CodeAuthorityUnverified},
		{name: "legacy replaced", frozen: legacy, secret: testSecret("recreated-uid", "1", testTokenOne, "", ""), bearer: true, want: CodeSecretReplaced},
		{name: "unknown scheme", frozen: Frozen{Scheme: "v2", SecretUID: string(testUID), SecretKey: testDataKey, ResourceVersion: "1"}, secret: queued, key: testKey, bearer: true, want: CodeAuthorityUnverified},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := Verify(test.frozen, test.secret, test.key, test.bearer); got != test.want {
				t.Fatalf("Verify() = %q, want %q", got, test.want)
			}
		})
	}
	for _, code := range []string{CodeSecretMissing, CodeSecretReplaced, CodeAuthorityChanged, CodeAuthorityUnverified} {
		if !IsTerminalCode(code) {
			t.Fatalf("IsTerminalCode(%q) = false", code)
		}
	}
	if IsTerminalCode(CodeBrokerUnavailable) {
		t.Fatal("the unavailable code must stay retryable")
	}
}

func TestVerifyRefusesTheReservedBindingKey(t *testing.T) {
	t.Parallel()
	key := []byte(strings.Repeat("k", 32))
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "credential", UID: "credential-uid", ResourceVersion: "7"},
		Data:       map[string][]byte{AuthorityBindingKey: []byte(strings.Repeat("a", 64))},
	}
	material := Material(secret, AuthorityBindingKey)
	for _, frozen := range []Frozen{
		{Namespace: "default", SecretUID: "credential-uid", SecretKey: AuthorityBindingKey, ResourceVersion: "7"},
		{
			Scheme: SchemeV1, Namespace: "default", SecretUID: "credential-uid", SecretKey: AuthorityBindingKey, ResourceVersion: "7",
			Fingerprint: Fingerprint(key, "default", "credential-uid", AuthorityBindingKey, material),
		},
	} {
		if got := Verify(frozen, secret, key, true); got != CodeAuthorityUnverified {
			t.Fatalf("Verify(scheme %q, reserved key) = %q, want %q", frozen.Scheme, got, CodeAuthorityUnverified)
		}
	}
}

func TestCredentialKeysFollowTheReferenceWithTokenAliases(t *testing.T) {
	t.Parallel()
	data := func(keys ...string) map[string][]byte {
		values := map[string][]byte{}
		for _, key := range keys {
			values[key] = []byte("value")
		}
		return values
	}
	for _, tt := range []struct {
		name, reference, want string
		data                  map[string][]byte
		signing               bool
	}{
		{name: "token wins", data: data("token", "password", "GITHUB_TOKEN"), want: "token"},
		{name: "defaulted key", reference: "token", data: data("password", "GITHUB_TOKEN"), want: "password"},
		{name: "environment name", data: data("GITHUB_TOKEN"), want: "GITHUB_TOKEN"},
		{name: "blank token", data: map[string][]byte{"token": []byte(" \n"), "password": []byte("value")}, want: "password"},
		{name: "named key is exact", reference: "deploy", data: data("token", "password"), want: "deploy"},
		{name: "signing key is exact", signing: true, data: data("password"), want: "token"},
		{name: "nothing usable", data: data("other"), want: "token"},
	} {
		got := SelectKey(tt.data, tt.reference, !tt.signing)
		if got != tt.want {
			t.Errorf("%s: SelectKey() = %q, want %q", tt.name, got, tt.want)
		}
		if !KeyMatchesReference(got, tt.reference, !tt.signing) {
			t.Errorf("%s: the selected key %q does not match its reference", tt.name, got)
		}
	}
	for _, tt := range []struct {
		frozen, reference string
		token             bool
	}{
		{"other", "token", true}, {"password", "deploy", true}, {"password", "token", false}, {AuthorityBindingKey, "token", true}, {"", "", true},
	} {
		if KeyMatchesReference(tt.frozen, tt.reference, tt.token) {
			t.Errorf("frozen key %q must not match reference %q", tt.frozen, tt.reference)
		}
	}
}

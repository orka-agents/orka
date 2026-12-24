package workspacecredential

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"regexp"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

const (
	AuthorityAnnotation = "orka.ai/credential-authority"
	AuthorityBindingKey = "orka-credential-binding"
	DefaultKey          = "token"
	SchemeV1            = "v1"
	FingerprintKeyInfo  = "orka.ai/workspace-credential-fingerprint-key/v1"

	CodeSecretMissing       = "credential_secret_missing"
	CodeSecretReplaced      = "credential_secret_replaced"
	CodeAuthorityChanged    = "credential_authority_changed"
	CodeAuthorityUnverified = "credential_authority_unverified"
	CodeBrokerUnavailable   = "credential_broker_unavailable"

	fingerprintPrefix = "hmac-sha256:"
	fingerprintDomain = "orka.ai/workspace-credential-fingerprint/v1"
)

var (
	tokenKeyAliases = []string{"password", "GITHUB_TOKEN"}

	authorityPattern   = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	fingerprintPattern = regexp.MustCompile(`^hmac-sha256:[a-f0-9]{64}$`)
	bindingPattern     = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

type Frozen struct {
	Scheme          string
	Namespace       string
	SecretUID       string
	SecretKey       string
	ResourceVersion string
	Fingerprint     string
	Authority       string
}

func IsTerminalCode(code string) bool {
	switch code {
	case CodeSecretMissing, CodeSecretReplaced, CodeAuthorityChanged, CodeAuthorityUnverified:
		return true
	default:
		return false
	}
}

func SelectKey(data map[string][]byte, referenceKey string, tokenRole bool) string {
	key := effectiveKey(referenceKey)
	if !tokenRole || key != DefaultKey || len(bytes.TrimSpace(data[key])) > 0 {
		return key
	}
	for _, alias := range tokenKeyAliases {
		if len(bytes.TrimSpace(data[alias])) > 0 {
			return alias
		}
	}
	return key
}

func KeyMatchesReference(frozenKey, referenceKey string, tokenRole bool) bool {
	key := effectiveKey(referenceKey)
	return frozenKey == key || (tokenRole && key == DefaultKey && slices.Contains(tokenKeyAliases, frozenKey))
}

func UsesDefaultKey(referenceKey string) bool {
	return effectiveKey(referenceKey) == DefaultKey
}

func effectiveKey(referenceKey string) string {
	if key := strings.TrimSpace(referenceKey); key != "" {
		return key
	}
	return DefaultKey
}

func ValidAuthority(value string) bool {
	return authorityPattern.MatchString(value)
}

func ValidFingerprint(value string) bool {
	return fingerprintPattern.MatchString(value)
}

func Material(secret *corev1.Secret, dataKey string) []byte {
	if secret == nil {
		return nil
	}
	return bytes.TrimSpace(secret.Data[dataKey])
}

func Freeze(key []byte, secret *corev1.Secret, namespace, dataKey string) Frozen {
	material := Material(secret, dataKey)
	frozen := Frozen{
		Scheme: SchemeV1, Namespace: namespace, SecretKey: dataKey,
		SecretUID: string(secret.UID), ResourceVersion: secret.ResourceVersion,
	}
	if len(material) == 0 {
		return frozen
	}
	frozen.Fingerprint = Fingerprint(key, namespace, string(secret.UID), dataKey, material)
	frozen.Authority = VerifiedAuthority(secret, dataKey, material)
	return frozen
}

func Fingerprint(key []byte, namespace, secretUID, dataKey string, material []byte) string {
	if len(key) == 0 || len(material) == 0 {
		return ""
	}
	mac := hmac.New(sha256.New, key)
	for _, field := range [][]byte{[]byte(fingerprintDomain), []byte(namespace), []byte(secretUID), []byte(dataKey), material} {
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(field)))
		mac.Write(size[:])
		mac.Write(field)
	}
	return fingerprintPrefix + hex.EncodeToString(mac.Sum(nil))
}

func AuthorityBinding(secretUID, dataKey, authority string, material []byte) string {
	mac := hmac.New(sha256.New, material)
	mac.Write([]byte(secretUID + "\n" + dataKey + "\n" + authority))
	return hex.EncodeToString(mac.Sum(nil))
}

func VerifiedAuthority(secret *corev1.Secret, dataKey string, material []byte) string {
	if secret == nil || len(material) == 0 || dataKey == AuthorityBindingKey || secret.UID == "" {
		return ""
	}
	authority := secret.Annotations[AuthorityAnnotation]
	if !ValidAuthority(authority) {
		return ""
	}
	recorded := string(bytes.TrimSpace(secret.Data[AuthorityBindingKey]))
	if !bindingPattern.MatchString(recorded) {
		return ""
	}
	expected := AuthorityBinding(string(secret.UID), dataKey, authority, material)
	if !hmac.Equal([]byte(recorded), []byte(expected)) {
		return ""
	}
	return authority
}

func Verify(frozen Frozen, secret *corev1.Secret, key []byte, bearer bool) string {
	if frozen.SecretKey == AuthorityBindingKey {
		return CodeAuthorityUnverified
	}
	if secret == nil {
		return CodeSecretMissing
	}
	if frozen.SecretUID == "" || string(secret.UID) != frozen.SecretUID {
		return CodeSecretReplaced
	}
	material := Material(secret, frozen.SecretKey)
	if len(material) == 0 {
		return CodeSecretMissing
	}
	switch frozen.Scheme {
	case "":
		if frozen.ResourceVersion == "" || secret.ResourceVersion != frozen.ResourceVersion {
			return CodeAuthorityUnverified
		}
		return ""
	case SchemeV1:
	default:
		return CodeAuthorityUnverified
	}
	if frozen.Authority != "" && secret.Annotations[AuthorityAnnotation] != frozen.Authority {
		return CodeAuthorityChanged
	}
	if frozen.Fingerprint != "" {
		current := Fingerprint(key, frozen.Namespace, string(secret.UID), frozen.SecretKey, material)
		if current != "" && hmac.Equal([]byte(current), []byte(frozen.Fingerprint)) {
			return ""
		}
	} else if frozen.ResourceVersion != "" && secret.ResourceVersion == frozen.ResourceVersion {
		return ""
	}
	if bearer && frozen.Authority != "" && VerifiedAuthority(secret, frozen.SecretKey, material) == frozen.Authority {
		return ""
	}
	return CodeAuthorityUnverified
}

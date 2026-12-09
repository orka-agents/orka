package storageclient

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"

	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
)

const SnapshotKeyBytes = 32

var ErrSnapshotKeyNotActive = errors.New("agent execution snapshot encryption is not configured; snapshot persistence fails closed")

const (
	snapshotVerificationPageSize      = 8
	nativeSessionVerificationPageSize = 1
)

type keyCustody struct {
	aead cipher.AEAD
}

func newKeyCustody(key []byte) (*keyCustody, error) {
	if len(key) != SnapshotKeyBytes {
		return nil, fmt.Errorf("agent execution snapshot key must be exactly %d bytes", SnapshotKeyBytes)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("initialize snapshot cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("initialize snapshot AEAD: %w", err)
	}
	return &keyCustody{aead: aead}, nil
}

var errInvalidNonce = errors.New("invalid encryption nonce")

func (k *keyCustody) seal(additionalData, plaintext []byte) (nonce, ciphertext []byte, err error) {
	nonce = make([]byte, k.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, nil, fmt.Errorf("generate nonce: %w", err)
	}
	return nonce, k.aead.Seal(nil, nonce, plaintext, additionalData), nil
}

func (k *keyCustody) open(nonce, ciphertext, additionalData []byte) ([]byte, error) {
	if len(nonce) != k.aead.NonceSize() {
		return nil, errInvalidNonce
	}
	return k.aead.Open(nil, nonce, ciphertext, additionalData)
}

func (c *Client) ActivateSnapshotKey(ctx context.Context, key []byte) error {
	custody, err := newKeyCustody(key)
	if err != nil {
		return err
	}
	if err := c.verifyRetainedSnapshots(ctx, custody); err != nil {
		return err
	}
	if err := c.verifyRetainedNativeSessions(ctx, custody); err != nil {
		return err
	}
	if err := c.verifyRetainedConnectorCustody(ctx, custody); err != nil {
		return err
	}
	c.custody.Store(custody)
	return nil
}

func (c *Client) activeCustody() (*keyCustody, error) {
	custody := c.custody.Load()
	if custody == nil {
		return nil, ErrSnapshotKeyNotActive
	}
	return custody, nil
}

func (c *Client) skipUnserved(ctx context.Context, err error) bool {
	if !c.partialWire {
		return false
	}
	unserved, ok := errors.AsType[wire.UnservedFamilyError](err)
	if !ok {
		return false
	}
	logf.FromContext(ctx).WithName("storage-client").Info(
		"WARNING: skipping snapshot key verification of a sealed family the storage adapter does not serve; "+
			"it runs once the family is on the wire", "family", unserved.Family)
	return true
}

func (c *Client) verifyRetainedSnapshots(ctx context.Context, custody *keyCustody) error {
	cursor := ""
	for {
		page, err := c.ListSealedAgentExecutionSnapshots(ctx, cursor, snapshotVerificationPageSize)
		if err != nil && cursor == "" && c.skipUnserved(ctx, err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("verify agent execution snapshot key: %w", err)
		}
		if page == nil {
			return fmt.Errorf("verify agent execution snapshot key: %w: the provider returned no page", storagev1.ErrIncompatible)
		}
		for _, sealed := range page.Snapshots {
			body, err := openSnapshotBody(custody, sealed)
			if err != nil {
				return fmt.Errorf(
					"candidate agent execution snapshot key cannot authenticate retained snapshot %s/%s; restore the previous key or wait for reference-aware retention before rotating: %w",
					sealed.Key.TaskUID, sealed.Key.Digest, err,
				)
			}
			if computed := store.CanonicalAgentExecutionSnapshotDigest(body); computed != sealed.Key.Digest {
				return fmt.Errorf("retained agent execution snapshot %s/%s failed integrity verification while activating key", sealed.Key.TaskUID, sealed.Key.Digest)
			}
		}
		if page.NextCursor == "" {
			return nil
		}
		cursor = page.NextCursor
	}
}

func (c *Client) verifyRetainedNativeSessions(ctx context.Context, custody *keyCustody) error {
	cursor := ""
	for {
		page, err := c.ListSealedNativeSessions(ctx, cursor, nativeSessionVerificationPageSize)
		if err != nil && cursor == "" && c.skipUnserved(ctx, err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("verify native session key: %w", err)
		}
		if page == nil {
			return fmt.Errorf("verify native session key: %w: the provider returned no page", storagev1.ErrIncompatible)
		}
		for _, sealed := range page.Sessions {
			if err := verifyNativeSessionSeal(custody, sealed); err != nil {
				return err
			}
		}
		if page.NextCursor == "" {
			return nil
		}
		cursor = page.NextCursor
	}
}

func verifyNativeSessionSeal(custody *keyCustody, sealed storagev1.SealedNativeSession) error {
	if len(sealed.Nonce) != custody.aead.NonceSize() {
		return errors.New("retained native session has invalid nonce")
	}
	body, err := custody.open(sealed.Nonce, sealed.Ciphertext, nativeSessionAAD(sealed.Namespace, sealed.SessionName, sealed.SessionUID, sealed.RecordDigest))
	if err != nil || store.CanonicalBytesDigest(body) != sealed.RecordDigest {
		return errors.New("candidate snapshot key cannot authenticate retained native session; restore the previous key")
	}
	return nil
}

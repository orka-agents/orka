package patchverification

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"

	verificationv1 "github.com/orka-agents/orka/pkg/storage/v1/verification"
)

const (
	ApplicationProtocolVersion       = 1
	FullCheckoutPolicyKey            = "orka.kubernetes.checkout"
	FullCheckoutPolicy               = "full-checkout-v1"
	MaxApplicationSourceContentBytes = 256 << 20
	MaxApplicationSourceBytes        = 320 << 20
	MaxApplicationSourceEntries      = 65536
)

type ApplicationSourceMetadata = verificationv1.ApplicationSourceMetadata

type ApplicationArchiveMetadata = verificationv1.ApplicationArchiveMetadata

func IsFullCheckoutManifest(manifest Manifest) bool {
	return manifest.Environment.Dependencies[FullCheckoutPolicyKey] == FullCheckoutPolicy
}

func ValidateApplicationSourceMetadata(manifest Manifest) error {
	metadata := manifest.ApplicationSourceMetadata
	if !IsFullCheckoutManifest(manifest) {
		if metadata != nil {
			return ErrEvidence
		}
		return nil
	}
	if metadata == nil || metadata.Version != ApplicationProtocolVersion ||
		metadata.Original.ArchiveDigest != manifest.Sources.Original.ArchiveDigest ||
		!validFullCheckoutArchiveMetadata(metadata.Original) {
		return ErrBinding
	}
	if manifest.Action == ValidateReport {
		if metadata.Patched != nil || manifest.Sources.DeltaDigest != "" {
			return ErrBinding
		}
	} else {
		if metadata.Patched == nil || !validFullCheckoutArchiveMetadata(*metadata.Patched) ||
			metadata.Patched.ArchiveDigest != manifest.Sources.Patched.ArchiveDigest {
			return ErrBinding
		}
		if !sha256Pattern.MatchString(manifest.Sources.DeltaDigest) {
			return ErrBinding
		}
	}
	return nil
}

func validFullCheckoutArchiveMetadata(metadata ApplicationArchiveMetadata) bool {
	return sha256Pattern.MatchString(metadata.ArchiveDigest) && metadata.ArchiveBytes >= 512 &&
		metadata.ArchiveBytes <= MaxApplicationSourceBytes && metadata.ContentBytes >= 0 &&
		metadata.ContentBytes <= MaxApplicationSourceContentBytes && metadata.ContentBytes <= metadata.ArchiveBytes &&
		metadata.Entries > 0 && metadata.Entries <= MaxApplicationSourceEntries
}

func RequiredProvenanceDigests(manifest Manifest) ([]string, error) {
	required := map[string]bool{}
	if !IsFullCheckoutManifest(manifest) {
		required[manifest.Sources.Original.ArchiveDigest] = true
		if manifest.Action != ValidateReport {
			required[manifest.Sources.Patched.ArchiveDigest] = true
		}
	} else {
		if err := ValidateApplicationSourceMetadata(manifest); err != nil {
			return nil, err
		}
		content, err := json.Marshal(manifest.ApplicationSourceMetadata)
		if err != nil {
			return nil, err
		}
		required[Digest(content)] = true
	}
	if manifest.Action != ValidateReport {
		required[manifest.Sources.DiffDigest] = true
		if manifest.Sources.PatchDigest != "" {
			required[manifest.Sources.PatchDigest] = true
		}
		if manifest.Sources.DeltaDigest != "" {
			required[manifest.Sources.DeltaDigest] = true
		}
	}
	for _, file := range manifest.Files {
		required[file.Digest] = true
	}
	result := make([]string, 0, len(required))
	for digest := range required {
		if !sha256Pattern.MatchString(digest) {
			return nil, ErrEvidence
		}
		result = append(result, digest)
	}
	slices.Sort(result)
	return result, nil
}

func applicationObjectDigest(kind string, content []byte, identityLength int) string {
	hasher := sha1.New()
	if identityLength == 64 {
		hasher = sha256.New()
	}
	_, _ = fmt.Fprintf(hasher, "%s %d\x00", kind, len(content))
	_, _ = hasher.Write(content)
	return hex.EncodeToString(hasher.Sum(nil))
}

func applicationDirectoryTree(ctx context.Context, directory string, identityLength int) (string, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return "", ErrIntegrity
	}
	sort.Slice(entries, func(i, j int) bool {
		first, second := entries[i].Name(), entries[j].Name()
		if entries[i].IsDir() {
			first += "/"
		}
		if entries[j].IsDir() {
			second += "/"
		}
		return first < second
	})
	tree := make([]byte, 0)
	for _, entry := range entries {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		info, err := entry.Info()
		if err != nil || entry.Type()&os.ModeSymlink != 0 {
			return "", ErrIntegrity
		}
		mode, identity := "40000", ""
		if entry.IsDir() {
			identity, err = applicationDirectoryTree(ctx, filepath.Join(directory, entry.Name()), identityLength)
		} else if info.Mode().IsRegular() {
			mode = "100644"
			if info.Mode().Perm()&0111 != 0 {
				mode = "100755"
			}
			var content []byte
			content, err = os.ReadFile(filepath.Join(directory, entry.Name()))
			if err == nil {
				identity = applicationObjectDigest("blob", content, identityLength)
			}
		} else {
			return "", ErrIntegrity
		}
		if err != nil {
			return "", ErrIntegrity
		}
		rawIdentity, err := hex.DecodeString(identity)
		if err != nil {
			return "", ErrIntegrity
		}
		tree = append(tree, []byte(mode+" "+entry.Name()+"\x00")...)
		tree = append(tree, rawIdentity...)
	}
	return applicationObjectDigest("tree", tree, identityLength), nil
}

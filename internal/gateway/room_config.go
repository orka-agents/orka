package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/orka-agents/orka/internal/replypolicy"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/orka-agents/orka/internal/gateway/protocol"
)

const (
	maxRoomLinksBytes            = 1 << 20
	maxRoomLinkUIDBytes          = 128
	maxRoomLinkTeammateNameBytes = 63
)

var (
	errRoomLinksUnavailable = errors.New("gateway room links are unavailable")
	errRoomLinksInvalid     = errors.New("gateway room links are invalid")
	errRoomLinksConflict    = errors.New("gateway room links reuse a resource")
)

func LoadRoomLinks(path string) ([]RoomLink, error) {
	if path == "" {
		return nil, nil
	}
	data, err := readRoomFile(path)
	if err != nil {
		return nil, err
	}
	links, err := decodeRoomLinks(data)
	if err != nil {
		return nil, err
	}
	if !roomLinksDistinct(links) {
		return nil, errRoomLinksConflict
	}
	return links, nil
}

func readRoomFile(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errRoomLinksUnavailable
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, errRoomLinksUnavailable
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxRoomLinksBytes+1))
	if err != nil {
		return nil, errRoomLinksUnavailable
	}
	if len(data) > maxRoomLinksBytes {
		return nil, errRoomLinksInvalid
	}
	return data, nil
}

func decodeRoomLinks(data []byte) ([]RoomLink, error) {
	if !protocol.ValidJSONUnicode(data) {
		return nil, errRoomLinksInvalid
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('[') {
		return nil, errRoomLinksInvalid
	}
	links := []RoomLink{}
	for decoder.More() {
		link, ok := decodeRoomLink(decoder)
		if !ok || !validRoomLink(link) {
			return nil, errRoomLinksInvalid
		}
		links = append(links, link)
	}
	return links, nil
}

func decodeRoomLink(decoder *json.Decoder) (RoomLink, bool) {
	var link RoomLink
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('{') {
		return RoomLink{}, false
	}
	missing := roomLinkFields(&link)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return RoomLink{}, false
		}
		name, ok := token.(string)
		if !ok {
			return RoomLink{}, false
		}
		target, ok := missing[name]
		if !ok {
			return RoomLink{}, false
		}
		delete(missing, name)
		var value json.RawMessage
		if decoder.Decode(&value) != nil || bytes.Equal(value, []byte("null")) || json.Unmarshal(value, target) != nil {
			return RoomLink{}, false
		}
	}
	closing, err := decoder.Token()
	if err != nil || closing != json.Delim('}') || len(missing) != 0 {
		return RoomLink{}, false
	}
	return link, true
}

func roomLinkFields(link *RoomLink) map[string]any {
	return map[string]any{
		"Namespace":          &link.Namespace,
		"GatewayName":        &link.GatewayName,
		"GatewayUID":         &link.GatewayUID,
		"BindingName":        &link.BindingName,
		"BindingUID":         &link.BindingUID,
		"TeammateName":       &link.TeammateName,
		"TeammateUID":        &link.TeammateUID,
		"AgentName":          &link.AgentName,
		"AgentUID":           &link.AgentUID,
		"GatewayGeneration":  &link.GatewayGeneration,
		"BindingGeneration":  &link.BindingGeneration,
		"AgentGeneration":    &link.AgentGeneration,
		"TeammateGeneration": &link.TeammateGeneration,
		"ClaimGeneration":    &link.ClaimGeneration,
		"StopGeneration":     &link.StopGeneration,
	}
}

type roomLinkResource struct {
	name string
	uid  string
}

func roomLinkResources(link RoomLink) [4]roomLinkResource {
	return [4]roomLinkResource{
		{name: link.GatewayName, uid: link.GatewayUID},
		{name: link.BindingName, uid: link.BindingUID},
		{name: link.TeammateName, uid: link.TeammateUID},
		{name: link.AgentName, uid: link.AgentUID},
	}
}

func validRoomLink(link RoomLink) bool {
	if !roomLinkComplete(link) || len(validation.IsDNS1123Label(link.Namespace)) != 0 ||
		len(link.TeammateName) > maxRoomLinkTeammateNameBytes {
		return false
	}
	for _, resource := range roomLinkResources(link) {
		if len(validation.IsDNS1123Subdomain(resource.name)) != 0 || !validRoomLinkUID(resource.uid) {
			return false
		}
	}
	return true
}

func validRoomLinkUID(uid string) bool {
	if uid == "" || len(uid) > maxRoomLinkUIDBytes {
		return false
	}
	for _, c := range uid {
		if c <= ' ' || c > '~' {
			return false
		}
	}
	return true
}

func roomLinksDistinct(links []RoomLink) bool {
	type resourceKey struct {
		kind      int
		namespace string
		name      string
	}
	names := make(map[resourceKey]struct{})
	uids := make(map[string]struct{})
	for _, link := range links {
		for kind, resource := range roomLinkResources(link) {
			key := resourceKey{kind: kind, namespace: link.Namespace, name: resource.name}
			if _, reused := names[key]; reused {
				return false
			}
			if _, reused := uids[resource.uid]; reused {
				return false
			}
			names[key] = struct{}{}
			uids[resource.uid] = struct{}{}
		}
	}
	return true
}

func loadRoomPolicy(dir string) (*replypolicy.Policy, error) {
	invalid := errors.New("a mounted room reply policy with public Agent configuration and content rules is required")
	if dir == "" {
		return nil, invalid
	}
	data := map[string][]byte{}
	for _, key := range []string{replypolicy.DeniedTermsKey, replypolicy.IdentifierPatternsKey, replypolicy.AgentConfigurationKey} {
		path := filepath.Join(dir, key)
		b, err := readRoomFile(path)
		if err != nil {
			return nil, invalid
		}
		data[key] = b
	}
	if string(bytes.TrimSpace(data[replypolicy.AgentConfigurationKey])) != replypolicy.ConfigurationPublic {
		return nil, invalid
	}
	policy, err := replypolicy.Parse(data)
	if err != nil {
		return nil, invalid
	}
	return policy, nil
}

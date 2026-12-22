package gateway

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func roomConfigObject(suffix string) map[string]any {
	return map[string]any{
		"Namespace":          "default",
		"GatewayName":        "chat-" + suffix,
		"GatewayUID":         "gateway-uid-" + suffix,
		"BindingName":        "room-" + suffix,
		"BindingUID":         "binding-uid-" + suffix,
		"TeammateName":       "teammate-" + suffix,
		"TeammateUID":        "teammate-uid-" + suffix,
		"AgentName":          "agent-" + suffix,
		"AgentUID":           "agent-uid-" + suffix,
		"GatewayGeneration":  1,
		"BindingGeneration":  2,
		"AgentGeneration":    3,
		"TeammateGeneration": 4,
		"ClaimGeneration":    5,
		"StopGeneration":     6,
	}
}

func roomConfigLink(suffix string) RoomLink {
	return RoomLink{
		Namespace:          "default",
		GatewayName:        "chat-" + suffix,
		GatewayUID:         "gateway-uid-" + suffix,
		BindingName:        "room-" + suffix,
		BindingUID:         "binding-uid-" + suffix,
		TeammateName:       "teammate-" + suffix,
		TeammateUID:        "teammate-uid-" + suffix,
		AgentName:          "agent-" + suffix,
		AgentUID:           "agent-uid-" + suffix,
		GatewayGeneration:  1,
		BindingGeneration:  2,
		AgentGeneration:    3,
		TeammateGeneration: 4,
		ClaimGeneration:    5,
		StopGeneration:     6,
	}
}

func roomConfigJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	require.NoError(t, err)
	return string(data)
}

func roomConfigFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rooms.json")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func requireRoomConfigError(t *testing.T, content string, want error) {
	t.Helper()
	path := roomConfigFile(t, content)
	links, err := LoadRoomLinks(path)
	require.ErrorIs(t, err, want)
	require.Nil(t, links)
	require.Equal(t, want.Error(), err.Error())
	require.NotContains(t, err.Error(), path)
}

func TestLoadRoomLinks(t *testing.T) {
	t.Parallel()
	content := roomConfigJSON(t, []any{roomConfigObject("one"), roomConfigObject("two")})
	want := []RoomLink{roomConfigLink("one"), roomConfigLink("two")}

	links, err := LoadRoomLinks(roomConfigFile(t, content+"\n"))
	require.NoError(t, err)
	require.Equal(t, want, links)

	directory := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(directory, "revision"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(directory, "revision", "rooms.json"), []byte(content), 0o600))
	require.NoError(t, os.Symlink("revision", filepath.Join(directory, "..data")))
	mounted := filepath.Join(directory, "rooms.json")
	require.NoError(t, os.Symlink(filepath.Join("..data", "rooms.json"), mounted))
	links, err = LoadRoomLinks(mounted)
	require.NoError(t, err)
	require.Equal(t, want, links)
}

func TestLoadRoomLinksWithoutRooms(t *testing.T) {
	t.Parallel()
	links, err := LoadRoomLinks("")
	require.NoError(t, err)
	require.Empty(t, links)

	links, err = LoadRoomLinks(roomConfigFile(t, `[]`))
	require.NoError(t, err)
	require.Empty(t, links)
}

func TestLoadRoomLinksUnavailableFile(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	for name, path := range map[string]string{
		"missing":   filepath.Join(directory, "absent-rooms.json"),
		"directory": directory,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			links, err := LoadRoomLinks(path)
			require.ErrorIs(t, err, errRoomLinksUnavailable)
			require.Nil(t, links)
			require.NotContains(t, err.Error(), path)
		})
	}
}

func TestLoadRoomLinksBoundsFileSize(t *testing.T) {
	t.Parallel()
	content := roomConfigJSON(t, []any{roomConfigObject("one")})
	atLimit := content + strings.Repeat(" ", maxRoomLinksBytes-len(content))
	links, err := LoadRoomLinks(roomConfigFile(t, atLimit))
	require.NoError(t, err)
	require.Equal(t, []RoomLink{roomConfigLink("one")}, links)
	requireRoomConfigError(t, atLimit+" ", errRoomLinksInvalid)
}

func TestLoadRoomLinksRejectsMalformedDocuments(t *testing.T) {
	t.Parallel()
	object := roomConfigJSON(t, roomConfigObject("one"))
	for name, content := range map[string]string{
		"empty file":        ``,
		"not JSON":          `private-room-name`,
		"null":              `null`,
		"object":            object,
		"string":            `"rooms"`,
		"unterminated":      `[` + object,
		"trailing comma":    `[` + object + `,]`,
		"trailing array":    `[` + object + `][]`,
		"trailing text":     `[` + object + `] private-room-name`,
		"byte order mark":   "\ufeff[" + object + `]`,
		"null entry":        `[null]`,
		"nested array":      `[[` + object + `]]`,
		"empty entry":       `[{}]`,
		"second entry null": `[` + object + `,null]`,
		"invalid UTF-8":     `[` + strings.Replace(object, "chat-one", "chat-\xff", 1) + `]`,
		"lone surrogate":    `[` + strings.Replace(object, "gateway-uid-one", `gateway-\ud800`, 1) + `]`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			requireRoomConfigError(t, content, errRoomLinksInvalid)
		})
	}
}

func TestLoadRoomLinksRequiresExactFields(t *testing.T) {
	t.Parallel()
	object := roomConfigObject("one")
	for _, field := range slices.Sorted(maps.Keys(object)) {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			value := roomConfigJSON(t, object[field])
			without := maps.Clone(object)
			delete(without, field)
			rest := strings.TrimPrefix(roomConfigJSON(t, without), `{`)
			entry := func(members ...string) string {
				return `[{` + strings.Join(append(members, rest), `,`) + `]`
			}
			member := func(name, value string) string { return `"` + name + `": ` + value }

			links, err := LoadRoomLinks(roomConfigFile(t, entry(member(field, value))))
			require.NoError(t, err)
			require.Equal(t, []RoomLink{roomConfigLink("one")}, links)

			lower := strings.ToLower(field)
			escaped := `\u00` + roomConfigHexByte(field[0]) + field[1:]
			for _, content := range []string{
				entry(),
				entry(member(field, `null`)),
				entry(member(field, `{}`)),
				entry(member(field, `true`)),
				entry(member(lower, value)),
				entry(member(field, value), member(field, value)),
				entry(member(field, value), member(lower, value)),
				entry(member(lower, value), member(field, value)),
				entry(member(field, value), member(escaped, value)),
				entry(member(field, value), member("Unknown", value)),
			} {
				requireRoomConfigError(t, content, errRoomLinksInvalid)
			}
		})
	}
}

func roomConfigHexByte(value byte) string {
	const digits = "0123456789abcdef"
	return string([]byte{digits[value>>4], digits[value&0x0f]})
}

func TestLoadRoomLinksRejectsInvalidValues(t *testing.T) {
	t.Parallel()
	type change struct {
		name  string
		field string
		value any
	}
	changes := append(make([]change, 0, 96), []change{
		{"dotted namespace", "Namespace", "team.default"},
		{"long namespace", "Namespace", strings.Repeat("a", 64)},
		{"long teammate name", "TeammateName", strings.Repeat("a", 64)},
	}...)
	for _, field := range []string{"Namespace", "GatewayName", "BindingName", "TeammateName", "AgentName"} {
		changes = append(changes,
			change{field + " empty", field, ""},
			change{field + " leading space", field, " name"},
			change{field + " trailing newline", field, "name\n"},
			change{field + " uppercase", field, "Name"},
			change{field + " slash", field, "other/name"},
			change{field + " NUL", field, "na\x00me"},
			change{field + " too long", field, strings.Repeat("a", 254)},
		)
	}
	for _, field := range []string{"GatewayUID", "BindingUID", "TeammateUID", "AgentUID"} {
		changes = append(changes,
			change{field + " empty", field, ""},
			change{field + " space", field, "resource uid"},
			change{field + " trailing tab", field, "resource-uid\t"},
			change{field + " delete", field, "resource\x7fuid"},
			change{field + " no-break space", field, "resource uid"},
			change{field + " zero-width space", field, "resource\u200buid"},
			change{field + " too long", field, strings.Repeat("a", maxRoomLinkUIDBytes+1)},
		)
	}
	for _, field := range []string{
		"GatewayGeneration", "BindingGeneration", "AgentGeneration",
		"TeammateGeneration", "ClaimGeneration", "StopGeneration",
	} {
		changes = append(changes,
			change{field + " zero", field, 0},
			change{field + " negative", field, -1},
			change{field + " string", field, "1"},
			change{field + " fraction", field, 1.5},
			change{field + " overflow", field, json.RawMessage("9223372036854775808")},
		)
	}
	for _, test := range changes {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			object := roomConfigObject("one")
			object[test.field] = test.value
			requireRoomConfigError(t, roomConfigJSON(t, []any{object}), errRoomLinksInvalid)
		})
	}
}

func TestLoadRoomLinksRejectsReusedResources(t *testing.T) {
	t.Parallel()
	first := roomConfigObject("one")
	for _, field := range []string{
		"GatewayName", "GatewayUID", "BindingName", "BindingUID",
		"TeammateName", "TeammateUID", "AgentName", "AgentUID",
	} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			second := roomConfigObject("two")
			second[field] = first[field]
			requireRoomConfigError(t, roomConfigJSON(t, []any{first, second}), errRoomLinksConflict)
		})
	}
	t.Run("UID across kinds", func(t *testing.T) {
		t.Parallel()
		second := roomConfigObject("two")
		second["AgentUID"] = first["TeammateUID"]
		requireRoomConfigError(t, roomConfigJSON(t, []any{first, second}), errRoomLinksConflict)
	})
	t.Run("UID within one link", func(t *testing.T) {
		t.Parallel()
		object := roomConfigObject("one")
		object["GatewayUID"] = object["BindingUID"]
		requireRoomConfigError(t, roomConfigJSON(t, []any{object}), errRoomLinksConflict)
	})
	t.Run("UID across namespaces", func(t *testing.T) {
		t.Parallel()
		second := roomConfigObject("two")
		second["Namespace"] = "other"
		second["TeammateUID"] = first["TeammateUID"]
		requireRoomConfigError(t, roomConfigJSON(t, []any{first, second}), errRoomLinksConflict)
	})
}

func TestLoadRoomLinksAllowsNamesInSeparateScopes(t *testing.T) {
	t.Parallel()
	first, second := roomConfigObject("one"), roomConfigObject("two")
	wantFirst, wantSecond := roomConfigLink("one"), roomConfigLink("two")
	second["Namespace"], wantSecond.Namespace = "other", "other"
	for _, field := range []string{"GatewayName", "BindingName", "TeammateName", "AgentName"} {
		first[field], second[field] = "shared", "shared"
	}
	for _, link := range []*RoomLink{&wantFirst, &wantSecond} {
		link.GatewayName, link.BindingName, link.TeammateName, link.AgentName = "shared", "shared", "shared", "shared"
	}
	links, err := LoadRoomLinks(roomConfigFile(t, roomConfigJSON(t, []any{first, second})))
	require.NoError(t, err)
	require.Equal(t, []RoomLink{wantFirst, wantSecond}, links)
}

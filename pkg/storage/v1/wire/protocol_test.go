package wire

import (
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLibraryVersionNamesTheCodeThatWasBuilt(t *testing.T) {
	adapter := debug.Module{Path: "example.com/adapter", Version: "(devel)"}
	for name, test := range map[string]struct {
		build debug.BuildInfo
		want  string
	}{
		"the storage module is the main module": {
			build: debug.BuildInfo{Main: debug.Module{Path: modulePath, Version: "v1.4.0"}},
			want:  "v1.4.0",
		},
		"a required version": {
			build: debug.BuildInfo{Main: adapter, Deps: []*debug.Module{{Path: modulePath, Version: "v1.4.0"}}},
			want:  "v1.4.0",
		},
		"a module replaced by another version": {
			build: debug.BuildInfo{Main: adapter, Deps: []*debug.Module{{
				Path: modulePath, Version: "v1.4.0",
				Replace: &debug.Module{Path: "example.com/fork/storage", Version: "v1.4.1-fork"},
			}}},
			want: "v1.4.1-fork",
		},
		"a module replaced by a directory": {
			build: debug.BuildInfo{Main: adapter, Deps: []*debug.Module{{
				Path: modulePath, Version: "v1.4.0",
				Replace: &debug.Module{Path: "../vendor/orka-storage"},
			}}},
			want: develVersion,
		},
		"no storage module": {
			build: debug.BuildInfo{Main: adapter},
			want:  unknownName,
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, test.want, libraryVersionIn(&test.build))
		})
	}
}

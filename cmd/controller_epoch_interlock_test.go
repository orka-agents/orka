package main

import (
	"flag"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestControllerEpochInterlockFlag(t *testing.T) {
	for _, tc := range []struct {
		name, env string
		args      []string
		want      bool
	}{
		{"default", "", nil, false},
		{"invalid", "yes", nil, false},
		{"environment", "TrUe", nil, true},
		{"enable", "", []string{"--controller-epoch-interlock-hold"}, true},
		{"disable", "true", []string{"--controller-epoch-interlock-hold=false"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ORKA_CONTROLLER_EPOCH_INTERLOCK_HOLD", tc.env)
			flags := flag.NewFlagSet("controller", flag.ContinueOnError)
			var enabled bool
			registerControllerEpochInterlockFlag(flags, &enabled)
			require.NoError(t, flags.Parse(tc.args))
			require.Equal(t, tc.want, enabled)
		})
	}
}

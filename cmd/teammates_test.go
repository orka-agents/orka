package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTeammateStartup(t *testing.T) {
	const issuer = "https://identity.example.com"
	o := teammateOptions{}
	registry, err := o.registry("", "", false)
	require.NoError(t, err)
	require.False(t, registry.IsEnrolled(issuer, "owner"))
	o.enabled = true
	_, err = o.registry(issuer, "orka", true)
	require.Error(t, err)
	o.claim = "personal_sign_in"
	o.value = "yes"
	_, err = o.registry(issuer, "orka", false)
	require.Error(t, err)
	registry, err = o.registry(issuer, "orka", true)
	require.NoError(t, err)
	require.Zero(t, registry.Len())
	o.owners = issuer + "#owner"
	registry, err = o.registry(issuer, "orka", true)
	require.NoError(t, err)
	require.True(t, registry.IsEnrolled(issuer, "owner"))
	o.owners = issuer + "#*"
	_, err = o.registry(issuer, "orka", true)
	require.Error(t, err)
}

/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package teammate

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	testOwnerIssuer  = "https://login.example.org"
	testOwnerSubject = "4127"
)

func TestRegistryMatchesOnlyExactPairs(t *testing.T) {
	t.Parallel()
	registry, err := NewRegistry(
		Enrollment{Issuer: testOwnerIssuer, Subject: testOwnerSubject},
		Enrollment{Issuer: "https://other.example.org/tenant", Subject: "Person|A"},
	)
	require.NoError(t, err)
	require.Equal(t, 2, registry.Len())
	require.True(t, registry.IsEnrolled(testOwnerIssuer, testOwnerSubject))
	require.True(t, registry.IsEnrolled("https://other.example.org/tenant", "Person|A"))

	for name, pair := range map[string]Enrollment{
		"another subject":        {testOwnerIssuer, "4128"},
		"subject prefix":         {testOwnerIssuer, "412"},
		"padded subject":         {testOwnerIssuer, testOwnerSubject + " "},
		"wildcard subject":       {testOwnerIssuer, "*"},
		"empty subject":          {testOwnerIssuer, ""},
		"empty issuer":           {"", testOwnerSubject},
		"issuer slash":           {testOwnerIssuer + "/", testOwnerSubject},
		"issuer case":            {"https://LOGIN.example.org", testOwnerSubject},
		"subject case":           {"https://other.example.org/tenant", "person|a"},
		"subject of other owner": {testOwnerIssuer, "Person|A"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.False(t, registry.IsEnrolled(pair.Issuer, pair.Subject))
		})
	}
}

func TestRegistryWithoutEnrollmentsDeniesEveryone(t *testing.T) {
	t.Parallel()
	empty, err := NewRegistry()
	require.NoError(t, err)
	parsed, err := ParseRegistry("")
	require.NoError(t, err)
	for name, registry := range map[string]*Registry{"nil": nil, "zero": {}, "empty": empty, "parsed": parsed} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.Zero(t, registry.Len())
			require.False(t, registry.IsEnrolled(testOwnerIssuer, testOwnerSubject))
			require.False(t, registry.IsEnrolled("", ""))
		})
	}
}

func TestRegistryKeepsItsOwnCopy(t *testing.T) {
	t.Parallel()
	enrollments := []Enrollment{{Issuer: testOwnerIssuer, Subject: testOwnerSubject}}
	registry, err := NewRegistry(enrollments...)
	require.NoError(t, err)

	enrollments[0].Subject = "9000"

	require.True(t, registry.IsEnrolled(testOwnerIssuer, testOwnerSubject))
	require.False(t, registry.IsEnrolled(testOwnerIssuer, "9000"))
}

func TestRegistryRevocationLeavesOtherOwnersEnrolled(t *testing.T) {
	t.Parallel()
	before, err := ParseRegistry(testOwnerIssuer + "#" + testOwnerSubject + "," + testOwnerIssuer + "#9000")
	require.NoError(t, err)
	require.True(t, before.IsEnrolled(testOwnerIssuer, testOwnerSubject))

	after, err := ParseRegistry(testOwnerIssuer + "#9000")
	require.NoError(t, err)
	require.False(t, after.IsEnrolled(testOwnerIssuer, testOwnerSubject))
	require.True(t, after.IsEnrolled(testOwnerIssuer, "9000"))
}

func TestNewRegistryRefusesInexactEnrollments(t *testing.T) {
	t.Parallel()
	for name, enrollment := range map[string]Enrollment{
		"empty issuer":           {"", testOwnerSubject},
		"relative issuer":        {"login.example.org", testOwnerSubject},
		"issuer without host":    {"https://", testOwnerSubject},
		"remote http issuer":     {"http://login.example.org", testOwnerSubject},
		"issuer wildcard":        {"https://*.example.org", testOwnerSubject},
		"issuer query":           {testOwnerIssuer + "?tenant=a", testOwnerSubject},
		"issuer fragment":        {testOwnerIssuer + "#a", testOwnerSubject},
		"issuer credentials":     {"https://user@login.example.org", testOwnerSubject},
		"issuer whitespace":      {" " + testOwnerIssuer, testOwnerSubject},
		"empty subject":          {testOwnerIssuer, ""},
		"any subject":            {testOwnerIssuer, "*"},
		"subject pattern":        {testOwnerIssuer, "412?"},
		"subject whitespace":     {testOwnerIssuer, testOwnerSubject + " "},
		"subject control":        {testOwnerIssuer, "41\x0027"},
		"subject invalid UTF-8":  {testOwnerIssuer, "41\xff27"},
		"subject too long":       {testOwnerIssuer, strings.Repeat("4", maxEnrolledSubjectBytes+1)},
		"Kubernetes workload":    {testOwnerIssuer, "system:serviceaccount:default:reader"},
		"scheme that is not web": {"ftp://login.example.org", testOwnerSubject},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			registry, err := NewRegistry(enrollment)
			require.Error(t, err)
			require.Nil(t, registry)
		})
	}
}

func TestNewRegistryAcceptsLoopbackHTTPIssuers(t *testing.T) {
	t.Parallel()
	for _, issuer := range []string{"http://localhost:8080", "http://127.0.0.1:8080", "http://[::1]:8080"} {
		registry, err := NewRegistry(Enrollment{Issuer: issuer, Subject: testOwnerSubject})
		require.NoError(t, err, issuer)
		require.True(t, registry.IsEnrolled(issuer, testOwnerSubject), issuer)
	}
}

func TestParseRegistryRefusesTheWholeListWithoutNamingSubjects(t *testing.T) {
	t.Parallel()
	valid := testOwnerIssuer + "#" + testOwnerSubject
	for name, raw := range map[string]string{
		"missing separator": valid + "," + testOwnerSubject,
		"trailing comma":    valid + ",",
		"spaced entries":    valid + ", " + testOwnerIssuer + "#9000",
		"duplicate":         valid + "," + valid,
		"wildcard":          valid + "," + testOwnerIssuer + "#" + testOwnerSubject + "*",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			registry, err := ParseRegistry(raw)
			require.ErrorContains(t, err, "enrollment 2")
			require.NotContains(t, err.Error(), testOwnerSubject)
			require.Nil(t, registry)
		})
	}
}

func TestParseRegistryKeepsSeparatorsInsideSubjects(t *testing.T) {
	t.Parallel()
	registry, err := ParseRegistry(testOwnerIssuer + "#directory#4127")
	require.NoError(t, err)
	require.True(t, registry.IsEnrolled(testOwnerIssuer, "directory#4127"))
}

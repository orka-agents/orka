package main

import (
	"errors"
	"flag"
	"os"
	"strings"

	"github.com/orka-agents/orka/internal/api"
	"github.com/orka-agents/orka/internal/teammate"
)

type teammateOptions struct {
	enabled         bool
	evidenceCallers string
	owners          string
	claim           string
	value           string
}

func (o *teammateOptions) register(flags *flag.FlagSet) {
	flags.StringVar(&o.evidenceCallers, "teammate-evidence-callers",
		os.Getenv("ORKA_TEAMMATE_EVIDENCE_CALLERS"),
		"Exact ServiceAccount usernames allowed to inspect Teammate admission evidence.")
	flags.BoolVar(&o.enabled, "teammates-enabled",
		envBool("ORKA_TEAMMATES_ENABLED"),
		"Enable private Teammate inboxes and scheduled turns.")
	flags.StringVar(&o.owners, "teammate-owners",
		os.Getenv("ORKA_TEAMMATE_OWNERS"),
		"Comma-separated exact issuer#subject pairs enrolled for Teammate ownership.")
	flags.StringVar(&o.claim, "oidc-personal-sign-in-claim",
		os.Getenv("ORKA_OIDC_PERSONAL_SIGN_IN_CLAIM"),
		"Issuer-controlled claim unique to personal sign-ins.")
	flags.StringVar(&o.value, "oidc-personal-sign-in-value",
		os.Getenv("ORKA_OIDC_PERSONAL_SIGN_IN_VALUE"),
		"Exact string value for personal sign-ins.")
}

func (o *teammateOptions) registry(issuer, audience string, protected bool) (*teammate.Registry, error) {
	if err := (api.OIDCConfig{Issuer: issuer, Audience: audience,
		PersonalSignInClaim: o.claim, PersonalSignInValue: o.value}).ValidatePersonalSignIn(); err != nil {
		return nil, err
	}
	if o.enabled {
		if !protected {
			return nil, errors.New("teammates require Task provenance admission")
		}
		if strings.TrimSpace(issuer) == "" || strings.TrimSpace(audience) == "" || o.claim == "" {
			return nil, errors.New("teammates require a configured OIDC issuer, audience and personal sign-in claim")
		}
	}
	return teammate.ParseRegistry(o.owners)
}

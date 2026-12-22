/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package teammate

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxEnrolledSubjectBytes      = 255
	serviceAccountSubjectPrefix  = "system:serviceaccount:"
	enrollmentWildcardCharacters = "*?"
)

type Enrollment struct {
	Issuer  string
	Subject string
}

type Registry struct {
	enrolled map[Enrollment]struct{}
}

func NewRegistry(enrollments ...Enrollment) (*Registry, error) {
	enrolled := make(map[Enrollment]struct{}, len(enrollments))
	for i, enrollment := range enrollments {
		if err := enrollment.validate(); err != nil {
			return nil, fmt.Errorf("teammate owner enrollment %d: %w", i+1, err)
		}
		if _, duplicate := enrolled[enrollment]; duplicate {
			return nil, fmt.Errorf("teammate owner enrollment %d is listed more than once", i+1)
		}
		enrolled[enrollment] = struct{}{}
	}
	return &Registry{enrolled: enrolled}, nil
}

func ParseRegistry(raw string) (*Registry, error) {
	if raw == "" {
		return NewRegistry()
	}
	var enrollments []Enrollment
	for entry := range strings.SplitSeq(raw, ",") {
		issuer, subject, found := strings.Cut(entry, "#")
		if !found {
			return nil, fmt.Errorf("teammate owner enrollment %d must be <issuer>#<subject>", len(enrollments)+1)
		}
		enrollments = append(enrollments, Enrollment{Issuer: issuer, Subject: subject})
	}
	return NewRegistry(enrollments...)
}

func (r *Registry) IsEnrolled(issuer, subject string) bool {
	if r == nil {
		return false
	}
	_, enrolled := r.enrolled[Enrollment{Issuer: issuer, Subject: subject}]
	return enrolled
}

func (r *Registry) Len() int {
	if r == nil {
		return 0
	}
	return len(r.enrolled)
}

func (e Enrollment) validate() error {
	if err := validateEnrolledIssuer(e.Issuer); err != nil {
		return err
	}
	return validateEnrolledSubject(e.Subject)
}

func validateEnrolledIssuer(issuer string) error {
	if issuer == "" {
		return errors.New("the issuer is empty")
	}
	if strings.TrimSpace(issuer) != issuer {
		return errors.New("the issuer must not have surrounding whitespace")
	}
	if strings.ContainsAny(issuer, enrollmentWildcardCharacters+"#") {
		return errors.New("the issuer must be exact, without wildcards, a query or a fragment")
	}
	parsed, err := url.Parse(issuer)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil {
		return errors.New("the issuer must be an absolute URL without credentials")
	}
	if parsed.Scheme != "https" && (parsed.Scheme != "http" || !loopbackHost(parsed.Hostname())) {
		return errors.New("the issuer must use https, or http only for a loopback host")
	}
	return nil
}

func loopbackHost(host string) bool {
	return host == "localhost" || net.ParseIP(host).IsLoopback()
}

func validateEnrolledSubject(subject string) error {
	switch {
	case subject == "":
		return errors.New("the subject is empty")
	case len(subject) > maxEnrolledSubjectBytes:
		return fmt.Errorf("the subject is longer than %d bytes", maxEnrolledSubjectBytes)
	case strings.TrimSpace(subject) != subject:
		return errors.New("the subject must not have surrounding whitespace")
	case !utf8.ValidString(subject) || strings.ContainsFunc(subject, unicode.IsControl):
		return errors.New("the subject must be printable text")
	case strings.ContainsAny(subject, enrollmentWildcardCharacters):
		return errors.New("the subject must be exact; wildcards are not allowed")
	case strings.HasPrefix(subject, serviceAccountSubjectPrefix):
		return errors.New("a Kubernetes ServiceAccount is not a personal account")
	}
	return nil
}

func (r *Registry) TeammateOwnerEnrolled(_ context.Context, issuer, subject string) (bool, error) {
	return r.IsEnrolled(issuer, subject), nil
}

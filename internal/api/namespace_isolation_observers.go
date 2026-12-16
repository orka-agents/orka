/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package api

import (
	"fmt"
	"slices"
	"strings"

	"github.com/gofiber/fiber/v3"
	utilvalidation "k8s.io/apimachinery/pkg/util/validation"

	"github.com/orka-agents/orka/internal/operatoraccess"
)

const NamespaceIsolationObserversFlag = "namespace-isolation-observers"

const serviceAccountUsernamePrefix = "system:serviceaccount:"

const namespaceIsolationObserverAuditMessage = "namespace isolation relaxed for a listed observer"

type NamespaceIsolationObservers struct {
	usernames map[string]struct{}
}

func ParseNamespaceIsolationObservers(raw string, reservedNamespaces ...string) (NamespaceIsolationObservers, error) {
	if raw == "" {
		return NamespaceIsolationObservers{}, nil
	}
	reserved := map[string]bool{}
	for _, namespace := range reservedNamespaces {
		if namespace = strings.TrimSpace(namespace); namespace != "" {
			reserved[namespace] = true
		}
	}
	usernames := map[string]struct{}{}
	for entry := range strings.SplitSeq(raw, ",") {
		username, err := namespaceIsolationObserverUsername(entry, reserved)
		if err != nil {
			return NamespaceIsolationObservers{}, fmt.Errorf("--%s entry %q: %w", NamespaceIsolationObserversFlag, entry, err)
		}
		if _, duplicate := usernames[username]; duplicate {
			return NamespaceIsolationObservers{}, fmt.Errorf("--%s entry %q is listed more than once", NamespaceIsolationObserversFlag, entry)
		}
		usernames[username] = struct{}{}
	}
	return NamespaceIsolationObservers{usernames: usernames}, nil
}

func namespaceIsolationObserverUsername(entry string, reserved map[string]bool) (string, error) {
	switch {
	case entry == "":
		return "", fmt.Errorf("an entry is empty")
	case strings.TrimSpace(entry) != entry:
		return "", fmt.Errorf("an entry must not have surrounding whitespace")
	case strings.ContainsAny(entry, "*?[]"):
		return "", fmt.Errorf("wildcards are not allowed; name one ServiceAccount as <namespace>/<serviceaccount>")
	case strings.Contains(entry, ":"):
		return "", fmt.Errorf("usernames and groups are not allowed; name one ServiceAccount as <namespace>/<serviceaccount>")
	case strings.Count(entry, "/") != 1:
		return "", fmt.Errorf("an entry must have exactly one / between <namespace> and <serviceaccount>")
	}
	namespace, name, _ := strings.Cut(entry, "/")
	if namespace == "" || name == "" {
		return "", fmt.Errorf("an entry needs both <namespace> and <serviceaccount>")
	}
	if problems := utilvalidation.IsDNS1123Label(namespace); len(problems) > 0 {
		return "", fmt.Errorf("namespace %q is not a namespace name: %s", namespace, strings.Join(problems, "; "))
	}
	if problems := utilvalidation.IsDNS1123Subdomain(name); len(problems) > 0 {
		return "", fmt.Errorf("ServiceAccount %q is not a ServiceAccount name: %s", name, strings.Join(problems, "; "))
	}
	if reserved[namespace] {
		return "", fmt.Errorf("namespace %q is used by Orka; an observer must run in a namespace of its own", namespace)
	}
	return serviceAccountUsernamePrefix + namespace + ":" + name, nil
}

func (o NamespaceIsolationObservers) Len() int {
	return len(o.usernames)
}

func (o NamespaceIsolationObservers) Usernames() []string {
	usernames := make([]string, 0, len(o.usernames))
	for username := range o.usernames {
		usernames = append(usernames, username)
	}
	slices.Sort(usernames)
	return usernames
}

func (o NamespaceIsolationObservers) lists(ui *UserInfo) bool {
	if len(o.usernames) == 0 || ui == nil || ui.ContextToken != nil || !verifiedServiceAccount(ui) {
		return false
	}
	_, listed := o.usernames[ui.Username]
	return listed
}

func (o NamespaceIsolationObservers) observerIdentity(ui *UserInfo) *UserInfo {
	if !o.lists(ui) {
		return ui
	}
	observer := *ui
	observer.namespaceIsolationObserver = true
	return &observer
}

func namespaceIsolationObserver(ui *UserInfo) bool {
	return ui != nil && ui.namespaceIsolationObserver
}

var observerReadVerbs = []string{gatewayVerbGet, apiObjectList, "watch"}

var operatorWorkspaceAccessResources = []string{operatoraccess.ExecResource, operatoraccess.FilesResource}

func (p apiRoutePolicy) observerReadEligible(route string) bool {
	if p.identityOnly || len(p.permissions) == 0 || !strings.HasPrefix(route, fiber.MethodGet+" ") {
		return false
	}
	if p.namespace == apiClusterScoped || p.namespace == apiUsageTeamNamespaces {
		return false
	}
	for _, permission := range p.permissions {
		if !slices.Contains(observerReadVerbs, permission.verb) {
			return false
		}
		if slices.Contains(operatorWorkspaceAccessResources, permission.resource) {
			return false
		}
	}
	return true
}

type observerReadRouteLocalKey struct{}

type observerReadRelaxedLocalKey struct{}

func (h *Handlers) recordObserverReadRoute(c fiber.Ctx, route string, policy apiRoutePolicy, ui *UserInfo) {
	if policy.observerRead && policy.observerReadEligible(route) &&
		namespaceIsolationObserver(ui) && h.namespaceIsolationObservers.lists(ui) {
		c.Locals(observerReadRouteLocalKey{}, route)
	}
}

func (h *Handlers) observerReadRelaxes(c fiber.Ctx, ui *UserInfo, namespace string) bool {
	route, marked := c.Locals(observerReadRouteLocalKey{}).(string)
	if !marked || route == "" {
		return false
	}
	policy, ok := externalAPIPolicies[route]
	return ok && policy.observerRead && policy.observerReadEligible(route) &&
		h.watchNamespace != "" && namespace == h.watchNamespace &&
		namespaceIsolationObserver(ui) && h.namespaceIsolationObservers.lists(ui)
}

func (h *Handlers) auditObserverRead(c fiber.Ctx, route string, routeAuthorized bool, err error) {
	requestedNamespace, relaxed := c.Locals(observerReadRelaxedLocalKey{}).(string)
	if !relaxed {
		return
	}
	ui := GetUserInfo(c)
	if ui == nil {
		return
	}
	status := c.Response().StatusCode()
	if err != nil {
		status, _ = apiErrorStatus(err)
	}
	_, path, _ := strings.Cut(route, " ")
	method := strings.Clone(c.Method())
	auditLog := h.observerAuditLog
	if auditLog.GetSink() == nil {
		auditLog = log
	}
	auditLog.Info(namespaceIsolationObserverAuditMessage,
		"username", ui.Username,
		"identityNamespace", ui.Namespace,
		"requestedNamespace", requestedNamespace,
		"method", method,
		"route", path,
		"routeAuthorized", routeAuthorized,
		"status", status,
	)
}

package api

import (
	"cmp"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/gofiber/fiber/v3"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	gatewayruntime "github.com/orka-agents/orka/internal/gateway"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/usage"
)

const (
	usageMonitorResource = "repositorymonitors"
	usageSessionResource = "sessions"
	usageMaxRecords      = 20000
)

func (h *Handlers) GetUsageReport(c fiber.Ctx) error {
	report, err := h.usageReport(c, false)
	if err != nil {
		return err
	}
	return c.JSON(report)
}

func (h *Handlers) GetUsageWork(c fiber.Ctx) error {
	report, err := h.usageReport(c, true)
	if err != nil {
		return err
	}
	for _, work := range report.Works {
		if work.ID == c.Params("id") {
			return c.JSON(fiber.Map{"selection": report.Selection, "work": work})
		}
	}
	return fiber.NewError(fiber.StatusNotFound, "work request not found")
}

func (h *Handlers) GetUsageOther(c fiber.Ctx) error {
	switch c.Params("category") {
	case "review_only", "other_requests", "unassociated":
	default:
		return fiber.NewError(fiber.StatusNotFound, "usage category not found")
	}
	report, err := h.usageReport(c, false)
	if err != nil {
		return err
	}
	for _, group := range report.OtherWork {
		if group.Category == c.Params("category") {
			return c.JSON(fiber.Map{"selection": report.Selection, "otherWork": group})
		}
	}
	return fiber.NewError(fiber.StatusNotFound, "usage category not found")
}

func (h *Handlers) usageReport(c fiber.Ctx, detail bool) (usage.Report, error) {
	var empty usage.Report
	if err := h.authorizeUsageContextToken(c); err != nil {
		return empty, err
	}
	backend, ok := h.executionEventStore.(store.UsageStore)
	if !ok {
		return empty, fiber.NewError(fiber.StatusNotImplemented, "usage reporting is not configured")
	}
	teams, err := h.usageTeams(c)
	if err != nil {
		return empty, err
	}
	now := h.usageReports.clock()
	filter, err := usageReportFilter(c, teams, detail, now, now)
	if err != nil {
		return empty, err
	}
	page, err := usageReportPage(c)
	if err != nil {
		return empty, err
	}
	reader := h.uncachedReader()
	filter.NamespaceUIDs = make(map[string]string, len(teams))
	for _, team := range teams {
		uid, err := usage.NamespaceUID(c.Context(), reader, team)
		if err != nil {
			return empty, fiber.NewError(fiber.StatusServiceUnavailable, "failed to verify usage namespace identity")
		}
		filter.NamespaceUIDs[team] = uid
	}
	pinned := c.Query("asOf") != ""
	live := usageLiveKey{teams: usageTeamsKey(filter), workID: strings.Clone(filter.WorkID), repository: strings.Clone(filter.Repository),
		kind: strings.Clone(filter.Kind), model: strings.Clone(filter.Model), from: strings.Clone(c.Query("from")), until: strings.Clone(c.Query("until"))}
	if !pinned {
		if at := h.usageReports.liveSnapshot(live, now); !at.Equal(now) {
			if shared, err := usageReportFilter(c, teams, detail, now, at); err == nil {
				shared.NamespaceUIDs = filter.NamespaceUIDs
				filter = shared
			}
		}
	}
	snapshot, err := h.usageReports.snapshot(c.Context(), backend, filter)
	if err != nil {
		if !pinned {
			h.usageReports.forgetLive(live, filter.AsOf)
		}
		if errors.Is(err, store.ErrUsageSelectionTooLarge) {
			return empty, fiber.NewError(fiber.StatusUnprocessableEntity, "usage selection exceeds 20000 retained records; narrow the date, team, repository, model, or asOf filters")
		}
		return empty, storageFailure(err, "failed to load usage report")
	}
	data := snapshot.view()
	if err := h.filterUsageTaskAccess(c, &data, filter.AsOf); err != nil {
		return empty, err
	}
	if err := h.hideTeammateUsage(c, teams, &data); err != nil {
		return empty, err
	}
	for _, team := range teams {
		uid, err := usage.NamespaceUID(c.Context(), reader, team)
		if err != nil || uid != filter.NamespaceUIDs[team] {
			return empty, fiber.NewError(fiber.StatusServiceUnavailable, "usage namespace identity changed")
		}
	}
	report, err := h.usageReports.report(snapshot, data, filter, detail)
	if errors.Is(err, usage.ErrTotalsOutOfRange) {
		return empty, fiber.NewError(fiber.StatusUnprocessableEntity, "usage totals exceed the reporting limit; narrow the selection")
	}
	if err != nil {
		return empty, err
	}
	if !detail {
		report = report.Paged(page, c.Params("category"))
	}
	return report, nil
}

func usageReportPage(c fiber.Ctx) (usage.Page, error) {
	page := usage.Page{Limit: 25}
	for _, param := range []struct {
		name    string
		value   *int
		minimum int
	}{
		{"limit", &page.Limit, 1},
		{"offset", &page.Offset, 0},
	} {
		if raw := c.Query(param.name); raw != "" {
			value, err := strconv.Atoi(raw)
			if err != nil || value < param.minimum {
				return page, fiber.NewError(fiber.StatusBadRequest, "invalid usage "+param.name)
			}
			*param.value = value
		}
	}
	page.Limit = min(page.Limit, 100)
	return page, nil
}

func (h *Handlers) authorizeUsageContextToken(c fiber.Ctx) error {
	for _, scopes := range [][]string{h.contextTokenAuthorization.TaskListScopes, h.contextTokenAuthorization.MonitorReadScopes, h.contextTokenAuthorization.SessionReadScopes} {
		if err := h.authorizeContextTokenAction(c, "usageReport", scopes); err != nil {
			return err
		}
	}
	if ui := GetUserInfo(c); h.contextTokenAuthorization.Enabled() && ui != nil && ui.AuthType == AuthTypeContextToken && ui.ContextToken != nil {
		for key := range ui.ContextToken.TransactionContext {
			if key != toolNamespaceArg {
				if err := h.handleContextTokenAuthorizationFailures(ui.ContextToken, "usageReport", []string{"usage reporting requires a token without object constraints"}); err != nil {
					return err
				}
				break
			}
		}
	}
	return nil
}

func (h *Handlers) usageTeams(c fiber.Ctx) ([]string, error) {
	teams, err := h.usageTeamNamespaces(c)
	if err != nil {
		return nil, err
	}
	if ui := GetUserInfo(c); h.contextTokenAuthorization.Enabled() && ui != nil && ui.AuthType == AuthTypeContextToken && ui.ContextToken != nil {
		if required, ok := contextString(ui.ContextToken.TransactionContext, toolNamespaceArg); ok {
			for _, team := range teams {
				if team != required {
					if err := h.handleContextTokenAuthorizationFailures(ui.ContextToken, "usageReport", []string{"namespace does not match token context"}); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	return teams, nil
}

func usageReportFilter(c fiber.Ctx, teams []string, detail bool, now, snapshot time.Time) (store.UsageFilter, error) {
	var empty store.UsageFilter
	asOf, err := usageDate(c.Query("asOf"), snapshot)
	if err != nil {
		return empty, err
	}
	if asOf.After(now.Add(time.Second)) {
		return empty, fiber.NewError(fiber.StatusBadRequest, "asOf must not be in the future")
	}
	start := time.Date(asOf.Year(), asOf.Month(), 1, 0, 0, 0, 0, time.UTC)
	if detail {
		start = time.Unix(0, 0).UTC()
	}
	from, err := usageDate(c.Query("from"), start)
	if err != nil {
		return empty, err
	}
	until, err := usageDate(c.Query("until"), asOf.Add(time.Nanosecond))
	if err != nil {
		return empty, err
	}
	if !until.After(from) {
		return empty, fiber.NewError(fiber.StatusBadRequest, "until must be after from")
	}
	kind := c.Query("kind")
	if kind != "" && kind != "issue" && kind != githubEventPullRequest {
		return empty, fiber.NewError(fiber.StatusBadRequest, "kind must be issue or pull_request")
	}
	filter := store.UsageFilter{Namespaces: teams, Repository: strings.TrimSpace(c.Query("repository")), Model: strings.TrimSpace(c.Query("model")),
		Kind: kind, From: from, Until: until, AsOf: asOf, MaxRecords: usageMaxRecords}
	if detail {
		filter.WorkID = c.Params("id")
	}
	return filter, nil
}

func (h *Handlers) filterUsageTaskAccess(c fiber.Ctx, data *store.UsageData, asOf time.Time) error {
	data.HiddenTasks = map[string]bool{}
	known := map[string]bool{}
	cache := map[gatewayTaskAuthorizationKey]bool{}
	hiddenWorks := map[string]bool{}
	type prKey struct {
		namespace, namespaceUID, repository string
		number                              int64
	}
	linkedWorks := map[prKey][]string{}
	for _, link := range data.Links {
		if link.Number <= 0 || link.LinkedAt.After(asOf) {
			continue
		}
		key := prKey{link.Namespace, link.NamespaceUID, usageRepositoryFoldKey(link.Repository), link.Number}
		linkedWorks[key] = append(linkedWorks[key], link.WorkID)
	}
	ui := GetUserInfo(c)
	person := ahpPerson(ui)
	loaded := len(data.Works) + len(data.Tasks) + len(data.Observations) + len(data.Links) + len(data.PullRequests)
	ahpObserved := ahpObservedTasks(data.Observations)
	for _, task := range data.Tasks {
		key := task.Namespace + "/" + task.TaskUID
		known[key] = true
		if ahpUsageTaskHidden(ui, person, task, ahpObserved[key]) {
			data.HiddenTasks[key] = true
			if task.WorkID != "" {
				hiddenWorks[task.WorkID] = true
			}
			continue
		}
		owner := task.GatewayOwner
		if owner == nil {
			continue
		}
		identity := gatewayruntime.TaskOwnerIdentity{GatewayNamespace: owner.Namespace, NamespaceUID: owner.NamespaceUID, GatewayName: owner.Name, GatewayUID: owner.UID}
		cacheKey := gatewayTaskAuthorizationKey{GatewayNamespace: owner.Namespace, NamespaceUID: owner.NamespaceUID, GatewayName: owner.Name, GatewayUID: owner.UID}
		allowed, checked := cache[cacheKey]
		if !checked {
			err := h.taskAccess().authorizeGatewayTaskIdentity(c, "usageReport", &corev1alpha1.Task{}, identity, false)
			allowed = err == nil
			var status *fiber.Error
			if err != nil && (!errors.As(err, &status) || (status.Code != fiber.StatusForbidden && status.Code != fiber.StatusNotFound)) {
				return err
			}
			cache[cacheKey] = allowed
		}
		if !allowed {
			data.HiddenTasks[key] = true
			if task.WorkID != "" {
				hiddenWorks[task.WorkID] = true
			}
			if task.PRNumber <= 0 {
				continue
			}
			pr := prKey{task.Namespace, task.NamespaceUID, usageRepositoryFoldKey(task.Repository), task.PRNumber}
			for _, workID := range linkedWorks[pr] {
				hiddenWorks[workID] = true
			}
			delete(linkedWorks, pr)
		}
	}
	placeholders := map[string]int{}
	persisted := len(data.Tasks)
	for _, observation := range data.Observations {
		key := observation.Namespace + "/" + observation.TaskUID
		if observation.TaskUID != "" && !known[key] {
			data.HiddenTasks[key] = true
		}
		_, ahp := ahpSessionName(observation.SessionName)
		if !ahp || !person {
			continue
		}
		if observation.TaskUID == "" {
			data.HiddenTasks[usage.ObservationTaskKey(observation)] = true
		}
		taskKey := usage.ObservationTaskKey(observation)
		if i, added := placeholders[taskKey]; added {
			data.Tasks[i].StartedAt = minTime(data.Tasks[i].StartedAt, observation.ObservedAt)
		} else if !known[taskKey] {
			placeholders[taskKey] = len(data.Tasks)
			data.Tasks = append(data.Tasks, store.UsageTask{Namespace: observation.Namespace, NamespaceUID: observation.NamespaceUID,
				TaskUID: strings.TrimPrefix(taskKey, observation.Namespace+"/"), TaskName: observation.TaskName,
				SessionName: observation.SessionName, StartedAt: observation.ObservedAt})
		}
	}
	if person {
		if err := h.addHiddenAHPSessionTasks(c, ui, data, persisted, asOf, usageMaxRecords-loaded); err != nil {
			return err
		}
		hideAHPSessionBaselines(data)
	}
	if len(hiddenWorks) > 0 {
		data.Works = slices.DeleteFunc(slices.Clone(data.Works), func(work store.UsageWorkRequest) bool { return hiddenWorks[work.ID] })
	}
	return nil
}

func hideAHPSessionBaselines(data *store.UsageData) {
	for _, observation := range data.Observations {
		if session, ahp := ahpSessionName(observation.SessionName); ahp && observation.Scope == store.UsageScopeSession {
			if data.HiddenSessionBaselines == nil {
				data.HiddenSessionBaselines = map[string]bool{}
			}
			data.HiddenSessionBaselines[observation.Namespace+"/"+session] = true
		}
	}
}

func ahpObservedTasks(observations []store.UsageObservation) map[string]bool {
	observed := map[string]bool{}
	for _, observation := range observations {
		if _, ahp := ahpSessionName(observation.SessionName); ahp && observation.TaskUID != "" {
			observed[observation.Namespace+"/"+observation.TaskUID] = true
		}
	}
	return observed
}

func ahpUsageTaskHidden(ui *UserInfo, person bool, task store.UsageTask, observed bool) bool {
	_, ahp := ahpSessionName(task.SessionName)
	return person && (ahp || task.AHPTurn || observed) && ahpUsageHidden(ui, task.Requester)
}

func (h *Handlers) addHiddenAHPSessionTasks(c fiber.Ctx, ui *UserInfo, data *store.UsageData, persisted int, asOf time.Time, remaining int) error {
	backend, ok := h.executionEventStore.(store.UsageStore)
	if !ok {
		return nil
	}
	sessions := map[string]map[string]bool{}
	note := func(namespace, name string) {
		if session, ahp := ahpSessionName(name); ahp {
			if sessions[namespace] == nil {
				sessions[namespace] = map[string]bool{}
			}
			sessions[namespace][session] = true
		}
	}
	known, placeholder, namespaceUIDs, loaded := map[string]bool{}, map[string]bool{}, map[string]string{}, map[string]int{}
	for i, task := range data.Tasks {
		key := task.Namespace + "/" + task.TaskUID
		note(task.Namespace, task.SessionName)
		namespaceUIDs[task.Namespace] = cmp.Or(namespaceUIDs[task.Namespace], task.NamespaceUID)
		if i >= persisted {
			placeholder[key] = true
			continue
		}
		known[key] = true
		if _, ahp := ahpSessionName(task.SessionName); ahp {
			loaded[task.Namespace]++
		}
	}
	for _, observation := range data.Observations {
		if observation.Scope == store.UsageScopeSession {
			note(observation.Namespace, observation.SessionName)
		}
		namespaceUIDs[observation.Namespace] = cmp.Or(namespaceUIDs[observation.Namespace], observation.NamespaceUID)
	}
	tooLarge := fiber.NewError(fiber.StatusUnprocessableEntity, "usage selection exceeds 20000 retained records; narrow the date, team, repository, model, or asOf filters")
	remaining = max(remaining, 0)
	for _, namespace := range slices.Sorted(maps.Keys(sessions)) {
		rows, err := h.usageReports.sessionTasks(c.Context(), backend, namespace, namespaceUIDs[namespace], slices.Sorted(maps.Keys(sessions[namespace])),
			asOf, remaining+loaded[namespace])
		if errors.Is(err, store.ErrUsageSelectionTooLarge) {
			return tooLarge
		}
		if err != nil {
			return storageFailure(err, "failed to load usage report")
		}
		for _, row := range rows {
			key := row.Namespace + "/" + row.TaskUID
			if known[key] {
				continue
			}
			if remaining == 0 {
				return tooLarge
			}
			remaining--
			if placeholder[key] || !ahpUsageHidden(ui, row.Requester) {
				continue
			}
			known[key] = true
			data.Tasks = append(data.Tasks, row)
			data.HiddenTasks[key] = true
		}
	}
	return nil
}

func usageRepositoryFoldKey(repository string) string {
	return strings.Map(func(r rune) rune {
		key := r
		for folded := unicode.SimpleFold(r); folded != r; folded = unicode.SimpleFold(folded) {
			key = min(key, folded)
		}
		return key
	}, repository)
}

func usageDate(raw string, fallback time.Time) (time.Time, error) {
	if raw == "" {
		return fallback, nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.DateOnly} {
		if value, err := time.Parse(layout, raw); err == nil {
			if !time.Unix(0, value.UnixNano()).Equal(value) {
				return time.Time{}, fiber.NewError(fiber.StatusBadRequest, "report date is outside the supported timestamp range")
			}
			return value.UTC(), nil
		}
	}
	return time.Time{}, fiber.NewError(fiber.StatusBadRequest, "report dates must be YYYY-MM-DD or RFC3339 timestamps")
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

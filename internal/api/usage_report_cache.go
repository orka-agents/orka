package api

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/usage"
)

var errUsageReportUnfinished = errors.New("usage report build did not finish")

const (
	usageReportTTL         = 30 * time.Second
	usageReportMaxEntries  = 32
	usageReportMaxRecords  = 5 * usageMaxRecords
	usageReportMaxViews    = 4
	usageReportMaxLive     = 256
	usageReportLoadTimeout = 2 * time.Minute
)

type usageSnapshotKey struct {
	teams, workID, repository, kind, model string
	from, until, asOf                      time.Time
	maxRecords                             int
}

type usageSessionTasksKey struct {
	namespace, namespaceUID, sessions string
	startedBy                         time.Time
	limit                             int
}

type usageLiveKey struct {
	teams, workID, repository, kind, model, from, until string
}

type usageLiveSnapshot struct {
	at, expires time.Time
}

type usageCacheEntry struct {
	value   any
	records int
	expires time.Time
}

type usageSnapshot struct {
	key   usageSnapshotKey
	data  store.UsageData
	mu    sync.Mutex
	views []*usageReportView
}

type usageReportView struct {
	detail          bool
	works           []store.UsageWorkRequest
	added           []store.UsageTask
	hiddenTasks     map[string]bool
	hiddenBaselines map[string]bool
	ready           chan struct{}
	report          usage.Report
	err             error
}

type usageReportCache struct {
	now     func() time.Time
	flights singleflight.Group
	mu      sync.Mutex
	entries map[any]*usageCacheEntry
	order   []any
	records int
	live    map[usageLiveKey]usageLiveSnapshot
	sweeper *time.Timer
}

func newUsageReportCache() *usageReportCache {
	return &usageReportCache{now: time.Now, entries: map[any]*usageCacheEntry{}, live: map[usageLiveKey]usageLiveSnapshot{}}
}

func usageTeamsKey(filter store.UsageFilter) string {
	var key strings.Builder
	for _, team := range filter.Namespaces {
		fmt.Fprintf(&key, "%q=%q;", team, filter.NamespaceUIDs[team])
	}
	return key.String()
}

func usageDataRecords(data store.UsageData) int {
	return len(data.Works) + len(data.Tasks) + len(data.Observations) + len(data.Links) + len(data.PullRequests)
}

func (s *usageSnapshot) view() store.UsageData {
	data := s.data
	data.Tasks = slices.Clip(data.Tasks)
	data.HiddenTasks = nil
	data.HiddenSessionBaselines = maps.Clone(data.HiddenSessionBaselines)
	return data
}

func (cache *usageReportCache) clock() time.Time {
	if cache == nil {
		return time.Now().UTC()
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return cache.now().UTC()
}

func (cache *usageReportCache) snapshot(ctx context.Context, backend store.UsageStore, filter store.UsageFilter) (*usageSnapshot, error) {
	key := usageSnapshotKey{teams: usageTeamsKey(filter), workID: strings.Clone(filter.WorkID), repository: strings.Clone(filter.Repository),
		kind: strings.Clone(filter.Kind), model: strings.Clone(filter.Model),
		from: filter.From.UTC(), until: filter.Until.UTC(), asOf: filter.AsOf.UTC(), maxRecords: filter.MaxRecords}
	value, err := cache.do(ctx, key, func(ctx context.Context) (any, int, error) {
		data, err := backend.LoadUsage(ctx, filter)
		if err != nil {
			return nil, 0, err
		}
		return &usageSnapshot{key: key, data: data}, usageDataRecords(data), nil
	})
	if err != nil {
		return nil, err
	}
	return value.(*usageSnapshot), nil
}

func (v *usageReportView) shows(detail bool, data store.UsageData, added []store.UsageTask) bool {
	return v.detail == detail && maps.Equal(v.hiddenTasks, data.HiddenTasks) && maps.Equal(v.hiddenBaselines, data.HiddenSessionBaselines) &&
		slices.Equal(v.works, data.Works) && slices.EqualFunc(v.added, added, func(a, b store.UsageTask) bool { return reflect.DeepEqual(a, b) })
}

func sameUsageRows[T any](a, b []T) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}

func (s *usageSnapshot) shares(data store.UsageData) bool {
	return len(data.Tasks) >= len(s.data.Tasks) && data.RetainedSince == s.data.RetainedSince && sameUsageRows(s.data.Observations, data.Observations) &&
		sameUsageRows(s.data.Links, data.Links) && sameUsageRows(s.data.PullRequests, data.PullRequests)
}

func usageReportFilterCopy(filter store.UsageFilter) store.UsageFilter {
	owned := filter
	owned.Namespaces = make([]string, len(filter.Namespaces))
	owned.NamespaceUIDs = make(map[string]string, len(filter.Namespaces))
	for i, team := range filter.Namespaces {
		owned.Namespaces[i] = strings.Clone(team)
		owned.NamespaceUIDs[owned.Namespaces[i]] = strings.Clone(filter.NamespaceUIDs[team])
	}
	owned.WorkID, owned.Repository = strings.Clone(filter.WorkID), strings.Clone(filter.Repository)
	owned.Kind, owned.Model = strings.Clone(filter.Kind), strings.Clone(filter.Model)
	return owned
}

func buildUsageReport(data store.UsageData, filter store.UsageFilter, detail bool) (usage.Report, error) {
	if detail {
		return usage.Build(data, filter)
	}
	return usage.BuildSummaries(data, filter)
}

func (cache *usageReportCache) report(snapshot *usageSnapshot, data store.UsageData, filter store.UsageFilter, detail bool) (usage.Report, error) {
	if cache == nil || !snapshot.shares(data) {
		return buildUsageReport(data, filter, detail)
	}
	added := data.Tasks[len(snapshot.data.Tasks):]
	snapshot.mu.Lock()
	for _, view := range snapshot.views {
		if view.shows(detail, data, added) {
			snapshot.mu.Unlock()
			<-view.ready
			return view.report, view.err
		}
	}
	view := &usageReportView{detail: detail, works: data.Works, added: slices.Clone(added), hiddenTasks: maps.Clone(data.HiddenTasks),
		hiddenBaselines: maps.Clone(data.HiddenSessionBaselines), ready: make(chan struct{}), err: errUsageReportUnfinished}
	if len(snapshot.views) < usageReportMaxViews {
		snapshot.views = append(snapshot.views, view)
		cache.grow(snapshot, usageDataRecords(snapshot.data))
	} else {
		snapshot.views = append(snapshot.views[1:], view)
	}
	snapshot.mu.Unlock()
	defer close(view.ready)
	view.report, view.err = buildUsageReport(data, usageReportFilterCopy(filter), detail)
	return view.report, view.err
}

func (cache *usageReportCache) grow(snapshot *usageSnapshot, records int) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if entry := cache.entries[snapshot.key]; entry != nil && entry.value == any(snapshot) {
		entry.records += records
		cache.records += records
		cache.evict(cache.now())
	}
}

func (cache *usageReportCache) sessionTasks(ctx context.Context, backend store.UsageStore, namespace, namespaceUID string, sessions []string,
	startedBy time.Time, limit int) ([]store.UsageTask, error) {
	key := usageSessionTasksKey{namespace: namespace, namespaceUID: namespaceUID, sessions: fmt.Sprintf("%q", sessions), startedBy: startedBy.UTC(), limit: limit}
	value, err := cache.do(ctx, key, func(ctx context.Context) (any, int, error) {
		rows, err := backend.ListUsageTasksInSessions(ctx, namespace, namespaceUID, sessions, startedBy, limit)
		return rows, len(rows), err
	})
	if err != nil {
		return nil, err
	}
	return value.([]store.UsageTask), nil
}

func (cache *usageReportCache) do(ctx context.Context, key any, load func(context.Context) (any, int, error)) (any, error) {
	if cache == nil {
		value, _, err := load(ctx)
		return value, err
	}
	if value, ok := cache.cached(key); ok {
		return value, nil
	}
	value, err, _ := cache.flights.Do(fmt.Sprintf("%#v", key), func() (any, error) {
		if value, ok := cache.cached(key); ok {
			return value, nil
		}
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), usageReportLoadTimeout)
		defer cancel()
		value, records, err := load(loadCtx)
		if err != nil {
			return nil, err
		}
		cache.store(key, value, records)
		return value, nil
	})
	return value, err
}

func (cache *usageReportCache) cached(key any) (any, bool) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	entry := cache.entries[key]
	if entry == nil || !cache.now().Before(entry.expires) {
		return nil, false
	}
	return entry.value, true
}

func (cache *usageReportCache) store(key, value any, records int) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	now := cache.now()
	if stale := cache.entries[key]; stale != nil {
		cache.records -= stale.records
		cache.order = slices.DeleteFunc(cache.order, func(other any) bool { return other == key })
	}
	cache.entries[key] = &usageCacheEntry{value: value, records: records, expires: now.Add(usageReportTTL)}
	cache.order = append(cache.order, key)
	cache.records += records
	cache.evict(now)
	cache.scheduleSweep()
}

func (cache *usageReportCache) evict(now time.Time) {
	for len(cache.order) > 0 {
		oldest := cache.entries[cache.order[0]]
		if now.Before(oldest.expires) && len(cache.order) <= usageReportMaxEntries && cache.records <= usageReportMaxRecords {
			return
		}
		cache.records -= oldest.records
		delete(cache.entries, cache.order[0])
		cache.order = slices.Delete(cache.order, 0, 1)
	}
}

func (cache *usageReportCache) scheduleSweep() {
	if cache.sweeper == nil {
		cache.sweeper = time.AfterFunc(usageReportTTL, cache.sweep)
	}
}

func (cache *usageReportCache) sweep() {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	now := cache.now()
	cache.evict(now)
	maps.DeleteFunc(cache.live, func(_ usageLiveKey, alias usageLiveSnapshot) bool { return !now.Before(alias.expires) })
	cache.sweeper = nil
	if len(cache.order) > 0 || len(cache.live) > 0 {
		cache.scheduleSweep()
	}
}

func (cache *usageReportCache) liveSnapshot(key usageLiveKey, now time.Time) time.Time {
	if cache == nil {
		return now
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if alias, ok := cache.live[key]; ok && now.Before(alias.expires) {
		return alias.at
	}
	if len(cache.live) >= usageReportMaxLive {
		maps.DeleteFunc(cache.live, func(_ usageLiveKey, alias usageLiveSnapshot) bool { return !now.Before(alias.expires) })
	}
	if len(cache.live) < usageReportMaxLive {
		cache.live[key] = usageLiveSnapshot{at: now, expires: now.Add(usageReportTTL)}
		cache.scheduleSweep()
	}
	return now
}

func (cache *usageReportCache) forgetLive(key usageLiveKey, at time.Time) {
	if cache == nil {
		return
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if alias, ok := cache.live[key]; ok && alias.at.Equal(at) {
		delete(cache.live, key)
	}
}

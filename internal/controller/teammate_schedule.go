package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	cron "github.com/robfig/cron/v3"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	teammateInputWake    = "wake"
	teammateWakeDeadline = 100 * time.Second

	teammateWakeReportPrefix = "The wake scheduled for "

	teammateWakeSkippedPrefix      = "Skipped"
	teammateWakeSkippedSuspended   = "SkippedSuspended"
	teammateWakeSkippedMissed      = "SkippedMissed"
	teammateWakeSkippedWaiting     = "SkippedWaiting"
	teammateWakeSkippedHourlyLimit = "SkippedHourlyLimit"
	teammateWakeSkippedDailyLimit  = "SkippedDailyLimit"
)

func ParseTeammateSchedule(expression, timeZone string) (cron.Schedule, *time.Location, error) {
	expression = strings.TrimSpace(expression)
	if expression == "" {
		return nil, time.UTC, nil
	}
	if strings.Contains(expression, "TZ=") {
		return nil, nil, errors.New("the schedule must not contain a time zone")
	}
	schedule, err := parseRepositorySchedule(expression)
	if err != nil {
		return nil, nil, err
	}
	if _, relative := schedule.(cron.ConstantDelaySchedule); relative {
		return nil, nil, errors.New("the schedule must name fixed times")
	}
	if schedule.Next(time.Unix(0, 0).UTC()).IsZero() {
		return nil, nil, errors.New("the schedule never matches a date")
	}
	location, err := time.LoadLocation(strings.TrimSpace(timeZone))
	if err != nil {
		return nil, nil, err
	}
	return schedule, location, nil
}

func teammateWakeDue(schedule cron.Schedule, anchor, now time.Time) (due, next time.Time, missed bool) {
	next = schedule.Next(now)
	horizon := now.Add(-teammateWakeDeadline)
	start := anchor.In(now.Location())
	if start.Before(horizon) {
		first := schedule.Next(start)
		missed = !first.IsZero() && !first.After(horizon)
		start = horizon
	}
	for tick := schedule.Next(start); !tick.IsZero() && !tick.After(now); tick = schedule.Next(tick) {
		missed = missed || !due.IsZero()
		due = tick
	}
	return due, next, missed
}

func teammateWakeSkip(state, instant string) (reason, message string) {
	cause := "a wake is waiting or the limit was reached"
	switch state {
	case teammateWakeSkippedMissed:
		return teammateReasonWakeMissed, teammateWakeReportPrefix + instant + " was missed and skipped"
	case teammateWakeSkippedWaiting:
		cause = "an earlier wake is still waiting"
	case teammateWakeSkippedHourlyLimit:
		cause = "the hourly wake limit was reached"
	case teammateWakeSkippedDailyLimit:
		cause = "the daily wake limit was reached"
	case teammateWakeSkippedSuspended:
		cause = "the Teammate was suspended"
	}
	return teammateReasonWakeLimited, teammateWakeReportPrefix + instant + " was skipped because " + cause
}

func teammateReportedWake(conditions []metav1.Condition) time.Time {
	condition := meta.FindStatusCondition(conditions, teammateConditionWake)
	if condition == nil {
		return time.Time{}
	}
	report, found := strings.CutPrefix(condition.Message, teammateWakeReportPrefix)
	if !found {
		return time.Time{}
	}
	instant, _, _ := strings.Cut(report, " ")
	reported, err := time.Parse(time.RFC3339, instant)
	if err != nil {
		return time.Time{}
	}
	return reported
}

func (p *teammatePass) wakeAnchor() time.Time {
	anchor := p.teammate.CreationTimestamp.Time
	if last := p.teammate.Status.LastWakeTime; last != nil && last.After(anchor) {
		anchor = last.Time
	}
	if reported := teammateReportedWake(p.teammate.Status.Conditions); reported.After(anchor) {
		anchor = reported
	}
	suspended := meta.FindStatusCondition(p.teammate.Status.Conditions, teammateConditionSuspended)
	if suspended == nil || suspended.Status != metav1.ConditionFalse {
		return p.now
	}
	if suspended.LastTransitionTime.After(anchor) {
		anchor = suspended.LastTransitionTime.Time
	}
	return anchor
}

func (p *teammatePass) wake(ctx context.Context) error {
	schedule, location, err := ParseTeammateSchedule(p.teammate.Spec.Wake.Schedule, p.teammate.Spec.Wake.TimeZone)
	if err != nil {
		return teammateBlocked(teammateReasonInvalidSchedule, "The wake schedule or time zone is invalid")
	}
	if schedule == nil {
		meta.RemoveStatusCondition(&p.teammate.Status.Conditions, teammateConditionWake)
		return nil
	}
	due, next, missed := teammateWakeDue(schedule, p.wakeAnchor(), p.now.In(location))
	p.nextWake = next
	if due.IsZero() {
		if missed {
			p.setCondition(teammateConditionWake, metav1.ConditionFalse, teammateReasonWakeMissed, "Earlier scheduled wakes were missed and skipped")
		}
		return nil
	}
	instant := due.UTC().Format(time.RFC3339)
	receipt, err := p.Inbox.AdmitTeammateInput(ctx, storagev1.TeammateInput{
		TeammateScope: p.scope(), Kind: teammateInputWake, ScheduledAt: due.UTC(),
		Text: fmt.Sprintf("Scheduled wake for %s. Follow your charter and report what changed since your last reply.", instant),
	})
	if errors.Is(err, storagev1.ErrCapacity) || (err == nil && strings.HasPrefix(receipt.State, teammateWakeSkippedPrefix)) {
		reason, message := teammateWakeSkip(receipt.State, instant)
		p.setCondition(teammateConditionWake, metav1.ConditionFalse, reason, message)
		return nil
	}
	if err != nil {
		return err
	}
	last := metav1.NewTime(due)
	p.teammate.Status.LastWakeTime = &last
	p.setCondition(teammateConditionWake, metav1.ConditionTrue, teammateReasonWakeQueued, teammateWakeReportPrefix+instant+" was queued")
	return p.inspect(ctx)
}

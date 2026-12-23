/*
Copyright (c) 2026.
MIT License - see LICENSE file for details.
*/
package main

import (
	"context"
	"errors"
	"net"
	"syscall"
	"time"

	"github.com/go-logr/logr"

	publisherservice "github.com/orka-agents/orka/internal/publisher/service"
)

const startupRetryBudget = 90 * time.Second

type startupRetry struct {
	log            logr.Logger
	deadline       time.Time
	initialDelay   time.Duration
	maxDelay       time.Duration
	afterTransient func(error, time.Duration) time.Duration
}

func newStartupRetry(log logr.Logger, now time.Time) startupRetry {
	return startupRetry{
		log: log, deadline: now.Add(startupRetryBudget), initialDelay: time.Second, maxDelay: 8 * time.Second,
	}
}

func (retry startupRetry) forPublisher() startupRetry {
	retry.initialDelay = min(retry.initialDelay, 100*time.Millisecond)
	return retry
}

func (retry startupRetry) publisherReadTimeout(window time.Duration) time.Duration {
	if retry.deadline.IsZero() {
		return 10 * time.Second
	}
	return min(window, time.Until(retry.deadline))
}

const publisherInitialWindow = 250 * time.Millisecond

type publisherProbe struct {
	window       time.Duration
	initialDelay time.Duration
	until        time.Time
	shortWaits   int
}

func (probe *publisherProbe) nextDelay(err error, delay time.Duration) time.Duration {
	cause := publisherservice.TransportCause(err)
	_, dns := errors.AsType[*net.DNSError](cause)
	refused := !dns && errors.Is(cause, syscall.ECONNREFUSED)
	now := time.Now()
	if refused && probe.until.IsZero() {
		probe.until = now.Add(2 * time.Second)
	}
	if probe.shortWaits < 20 && now.Before(probe.until) {
		probe.shortWaits++
		probe.window = publisherInitialWindow
		return probe.initialDelay
	}
	if !refused {
		probe.window = min(2*probe.window, 10*time.Second)
	}
	return delay
}

func retryStartupStep[T any](
	ctx context.Context,
	retry startupRetry,
	dependency string,
	isTransient func(error) bool,
	step func() (T, error),
) (T, error) {
	start := time.Now()
	delay := retry.initialDelay
	for attempt := 1; ; attempt++ {
		result, err := step()
		elapsed := time.Since(start).Round(time.Millisecond).String()
		if err == nil {
			if attempt > 1 {
				retry.log.Info("Startup dependency is reachable", "dependency", dependency,
					"attempts", attempt, "elapsed", elapsed)
			}
			return result, nil
		}
		reason := startupFailureClass(err)
		transient := isTransient(err)
		if transient && retry.afterTransient != nil {
			delay = retry.afterTransient(err, delay)
		}
		if !transient || ctx.Err() != nil || time.Now().Add(delay).After(retry.deadline) {
			retry.log.Info("Startup dependency failed", "dependency", dependency,
				"attempts", attempt, "elapsed", elapsed, "reason", reason)
			return result, err
		}
		retry.log.Info("Startup dependency is not reachable yet; retrying", "dependency", dependency,
			"attempt", attempt, "retryAfter", delay.String(), "elapsed", elapsed, "reason", reason)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return result, err
		case <-timer.C:
		}
		if ctx.Err() != nil || time.Now().After(retry.deadline) {
			return result, err
		}
		delay = min(2*delay, retry.maxDelay)
	}
}

func isTransientConnectError(err error) bool {
	if err == nil {
		return false
	}
	for _, errno := range []syscall.Errno{
		syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.EHOSTUNREACH, syscall.ENETUNREACH,
	} {
		if errors.Is(err, errno) {
			return true
		}
	}
	if dnsErr, ok := errors.AsType[*net.DNSError](err); ok {
		return dnsErr.IsTimeout || dnsErr.IsTemporary
	}
	netErr, ok := errors.AsType[net.Error](err)
	return ok && netErr.Timeout()
}

func isTransientPublisherError(err error) bool {
	cause := publisherservice.TransportCause(err)
	if dns, ok := errors.AsType[*net.DNSError](cause); ok {
		return !dns.IsNotFound && (dns.IsTimeout || dns.IsTemporary)
	}
	return isTransientConnectError(cause)
}

func startupFailureClass(err error) string {
	if cause := publisherservice.TransportCause(err); cause != nil {
		err = cause
	}
	if dns, ok := errors.AsType[*net.DNSError](err); ok {
		if dns.IsNotFound {
			return "dns-not-found"
		}
		if !dns.IsTemporary && !dns.IsTimeout {
			return "dns-permanent"
		}
		return "dns"
	}
	if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() {
		return "timeout"
	}
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection-refused"
	case errors.Is(err, syscall.ECONNRESET):
		return "connection-reset"
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH):
		return "unreachable"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	default:
		return "other"
	}
}

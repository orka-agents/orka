package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"math"

	"github.com/orka-agents/orka/internal/store"
)

const transcriptOrderFloor = -math.MaxInt64

type transcriptWindow struct {
	SessionName  string `json:"sessionName"`
	FromOrder    int64  `json:"fromOrder"`
	FromID       int64  `json:"fromID"`
	ThroughOrder int64  `json:"throughOrder"`
}

func loadTranscriptWindows(
	ctx context.Context, q taskDataExecutor, namespace string, bounds []store.TranscriptSearchHistoryBound,
) ([]transcriptWindow, error) {
	windows := make([]transcriptWindow, 0, len(bounds))
	positions := make(map[string]int, len(bounds))
	for _, bound := range bounds {
		window, err := loadTranscriptWindow(ctx, q, namespace, bound)
		if err != nil {
			return nil, err
		}
		position, seen := positions[bound.SessionName]
		if !seen {
			positions[bound.SessionName] = len(windows)
			windows = append(windows, window)
			continue
		}
		windows[position] = intersectTranscriptWindows(windows[position], window)
	}
	return windows, nil
}

func loadTranscriptWindow(
	ctx context.Context, q taskDataExecutor, namespace string, bound store.TranscriptSearchHistoryBound,
) (transcriptWindow, error) {
	window := transcriptWindow{SessionName: bound.SessionName, FromOrder: transcriptOrderFloor, ThroughOrder: math.MaxInt64}
	if bound.ThroughMessageID != "" {
		err := q.QueryRowContext(ctx, `SELECT sort_order FROM session_messages
			WHERE namespace = ? AND session_name = ? AND message_id = ? AND message_id <> ''`,
			namespace, bound.SessionName, bound.ThroughMessageID,
		).Scan(&window.ThroughOrder)
		if errors.Is(err, sql.ErrNoRows) {
			window.ThroughOrder = transcriptOrderFloor
			return window, nil
		}
		if err != nil {
			return transcriptWindow{}, err
		}
	}
	if bound.MaxMessages <= 0 {
		return window, nil
	}
	for _, ordered := range []string{` AND sort_order > 0 ORDER BY sort_order DESC`, ` ORDER BY sort_order DESC, id DESC`} {
		err := q.QueryRowContext(ctx, `SELECT sort_order, id FROM session_messages
			WHERE namespace = ? AND session_name = ? AND sort_order <= ?`+ordered+` LIMIT 1 OFFSET ?`,
			namespace, bound.SessionName, window.ThroughOrder, bound.MaxMessages-1,
		).Scan(&window.FromOrder, &window.FromID)
		if err == nil {
			return window, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return transcriptWindow{}, err
		}
	}
	return window, nil
}

func intersectTranscriptWindows(a, b transcriptWindow) transcriptWindow {
	if b.FromOrder > a.FromOrder || b.FromOrder == a.FromOrder && b.FromID > a.FromID {
		a.FromOrder, a.FromID = b.FromOrder, b.FromID
	}
	a.ThroughOrder = min(a.ThroughOrder, b.ThroughOrder)
	return a
}

func transcriptWindowsStartInHistory(windows []transcriptWindow, filter store.TranscriptSearchFilter) bool {
	started := make(map[string]bool, len(windows))
	for _, window := range windows {
		started[window.SessionName] = window.FromOrder > 0
	}
	if filter.SessionName != "" {
		return started[filter.SessionName]
	}
	names := compactStrings(filter.SessionNames)
	for _, name := range names {
		if !started[name] {
			return false
		}
	}
	return len(names) > 0
}

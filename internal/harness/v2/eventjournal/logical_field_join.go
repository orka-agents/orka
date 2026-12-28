package eventjournal

import (
	"sync"

	executionevents "github.com/orka-agents/orka/internal/events"
)

const (
	maxLogicalFieldJoinCacheBytes = 16 << 20
	logicalFieldJoinEntryOverhead = 64
)

type logicalFieldJoin struct {
	sensitive           bool
	wholeSuffix         string
	wholeTruncates      bool
	openAssignment      bool
	openAssignmentValue bool
}

type logicalFieldJoinCache struct {
	mu       sync.Mutex
	limit    int
	bytes    int
	misses   int
	current  map[string]logicalFieldJoin
	previous map[string]logicalFieldJoin
}

var logicalFieldJoins = &logicalFieldJoinCache{limit: maxLogicalFieldJoinCacheBytes}

func evaluateLogicalFieldJoin(joined string) logicalFieldJoin {
	if executionevents.RedactExecutionEventText(joined) != joined {
		return logicalFieldJoin{sensitive: true}
	}
	compact := compactLogicalFieldWhitespace(joined)
	join := logicalFieldJoin{wholeSuffix: logicalFieldSuffix(compact)}
	join.wholeTruncates = logicalFieldTruncatesAssignment(compact, join.wholeSuffix)
	if assignment := logicalFieldOpenAssignmentRe.FindStringSubmatchIndex(joined); assignment != nil {
		join.openAssignment = true
		join.openAssignmentValue = assignment[2] >= 0
	}
	return join
}

func (c *logicalFieldJoinCache) lookup(joined string) logicalFieldJoin {
	c.mu.Lock()
	join, ok := c.current[joined]
	if !ok {
		if join, ok = c.previous[joined]; ok {
			c.storeLocked(joined, join)
		}
	}
	c.mu.Unlock()
	if ok {
		return join
	}
	join = evaluateLogicalFieldJoin(joined)
	c.mu.Lock()
	c.misses++
	c.storeLocked(joined, join)
	c.mu.Unlock()
	return join
}

func (c *logicalFieldJoinCache) storeLocked(joined string, join logicalFieldJoin) {
	size := len(joined) + len(join.wholeSuffix) + logicalFieldJoinEntryOverhead
	if c.current == nil || c.bytes+size > c.limit {
		c.previous = c.current
		c.current = make(map[string]logicalFieldJoin)
		c.bytes = 0
	}
	if _, exists := c.current[joined]; !exists {
		c.bytes += size
	}
	c.current[joined] = join
}

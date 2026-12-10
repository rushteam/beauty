package agent

import (
	"context"
	"sync"

	"github.com/rushteam/beauty/contrib/llm"
)

// toolLanes 将共享组的调用放在同一个串行队列，独立调用各占一条队列。
func toolLanes(tools map[string]Tool, calls []llm.ToolCall) [][]int {
	lanes := make([][]int, 0, len(calls))
	groups := make(map[string]int)
	for i, call := range calls {
		if key := tools[call.Name].SerialGroup; key != "" {
			if lane, ok := groups[key]; ok {
				lanes[lane] = append(lanes[lane], i)
				continue
			}
			groups[key] = len(lanes)
		}
		lanes = append(lanes, []int{i})
	}
	return lanes
}

type toolSerialGroups struct {
	mu     sync.Mutex
	groups map[string]*toolSerialGroup
}

type toolSerialGroup struct {
	token chan struct{}
	users int
}

func (s *toolSerialGroups) acquire(ctx context.Context, key string) (func(), error) {
	s.mu.Lock()
	if s.groups == nil {
		s.groups = make(map[string]*toolSerialGroup)
	}
	group := s.groups[key]
	if group == nil {
		group = &toolSerialGroup{token: make(chan struct{}, 1)}
		s.groups[key] = group
	}
	group.users++
	s.mu.Unlock()

	select {
	case group.token <- struct{}{}:
		release := func() {
			<-group.token
			s.release(key, group)
		}
		if err := ctx.Err(); err != nil {
			release()
			return nil, err
		}
		return release, nil
	case <-ctx.Done():
		s.release(key, group)
		return nil, ctx.Err()
	}
}

func (s *toolSerialGroups) release(key string, group *toolSerialGroup) {
	s.mu.Lock()
	defer s.mu.Unlock()
	group.users--
	if group.users == 0 {
		delete(s.groups, key)
	}
}

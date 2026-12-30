// Package period 按输入时间所在时区计算日历窗口。用 t.In(loc) 指定其他时区。
package period

import (
	"errors"
	"time"
)

// Window 是左闭右开的日历区间 [Start, End)。
type Window struct {
	Start, End time.Time
}

// Contains 判断 t 是否位于窗口内。
func (w Window) Contains(t time.Time) bool {
	return !t.Before(w.Start) && t.Before(w.End)
}

// Day 返回 t 所在的自然日。夏令时切换时可能不足或超过 24 小时。
func Day(t time.Time) Window {
	date := calendarDate(t)
	return window(date, date.AddDate(0, 0, 1), t.Location())
}

// ErrWeekday 表示周起始日不在 Sunday 到 Saturday 之间。
var ErrWeekday = errors.New("period: invalid first weekday")

// Week 返回包含 t、以 first 为第一天的自然周。
func Week(t time.Time, first time.Weekday) (Window, error) {
	if first < time.Sunday || first > time.Saturday {
		return Window{}, ErrWeekday
	}
	offset := (int(t.Weekday()) - int(first) + 7) % 7
	date := calendarDate(t).AddDate(0, 0, -offset)
	return window(date, date.AddDate(0, 0, 7), t.Location()), nil
}

// Month 返回 t 所在的自然月。
func Month(t time.Time) Window {
	date := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	return window(date, date.AddDate(0, 1, 0), t.Location())
}

// 先在 UTC 上做纯日期运算，避免本地午夜跳变影响下一条边界。
func calendarDate(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func window(start, end time.Time, loc *time.Location) Window {
	return Window{Start: boundary(start, loc), End: boundary(end, loc)}
}

// boundary 返回本地日期的第一个有效时刻。午夜可能缺失或重复，
// 在每个固定偏移区间内反推当地零点，跳过整天时取下一个有效日期。
func boundary(date time.Time, loc *time.Location) time.Time {
	// 从最早可能的本地零点之前开始，按时区转换点向后查找。
	probe := date.Add(-24 * time.Hour).In(loc)
	for {
		_, offset := probe.Zone()
		midnight := date.Add(-time.Duration(offset) * time.Second).In(loc)
		start, end := probe.ZoneBounds()
		if midnight.Before(start) && !start.IsZero() {
			return start
		}
		// 远期时区规则有时只给出近似年界，必须保证查找严格向前。
		if end.IsZero() || !end.After(probe) || midnight.Before(end) {
			return midnight
		}
		probe = end
	}
}

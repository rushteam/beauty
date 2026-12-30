package questlog_test

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/rushteam/beauty/pkg/game/questlog"
)

func ExampleEvaluate_maximum() {
	// 已确认上报值非负，旧的累计值不回退进度。
	var cur questlog.Cursor
	for _, reported := range []int64{10, 8, 12} {
		delta := max(reported-cur.Value, 0)
		next, crossed, err := questlog.Evaluate([]int64{10, 12}, cur, delta)
		if err != nil {
			panic(err)
		}
		fmt.Println(next.Value, crossed)
		cur = next
	}
	// Output:
	// 10 [{1 10}]
	// 10 []
	// 12 [{2 12}]
}

func ExampleEvaluateCycle() {
	before := questlog.CycleCursor{Value: 4}
	next, crossings, err := questlog.EvaluateCycle([]int64{5, 10}, before, 22)
	if err != nil {
		panic(err)
	}
	fmt.Println(next.Completed, next.Value)
	for c := range crossings {
		fmt.Println(c.Round, c.Stage, c.Threshold)
	}
	// Output:
	// 2 6
	// 1 1 5
	// 1 2 10
	// 2 1 5
	// 2 2 10
	// 3 1 5
}

func TestCycleAgainstUnitSteps(t *testing.T) {
	targets := []int64{2, 5, 7}
	for value := range int64(7) {
		prev := questlog.CycleCursor{Completed: 3, Value: value}
		want := prev
		var events []questlog.CycleCrossing
		for delta := range int64(35) {
			next, crossed, err := questlog.EvaluateCycle(targets, prev, delta)
			if err != nil || next != want || !slices.Equal(slices.Collect(crossed), events) {
				t.Fatalf("prev=%+v delta=%d, got %+v err=%v, want %+v and %v", prev, delta, next, err, want, events)
			}
			// 单步累加作为对照，先记录末档再换轮。
			want.Value++
			for i, target := range targets {
				if want.Value == target {
					events = append(events, questlog.CycleCrossing{Round: want.Completed + 1, Crossing: questlog.Crossing{Stage: i + 1, Threshold: target}})
				}
			}
			if want.Value == 7 {
				want.Completed++
				want.Value = 0
			}
		}
	}
}

func TestCycleExtremeValues(t *testing.T) {
	targets := []int64{1}
	next, all, err := questlog.EvaluateCycle(targets, questlog.CycleCursor{}, math.MaxInt64)
	if err != nil || next.Completed != math.MaxInt64 || next.Value != 0 {
		t.Fatalf("%+v, %v", next, err)
	}
	targets[0] = 2
	// 极大增量只读取前两条，重复遍历不依赖原阈值切片。
	for range 2 {
		var count int64
		for event := range all {
			count++
			if event.Round != count || event.Stage != 1 || event.Threshold != 1 {
				t.Fatal(event)
			}
			if count == 2 {
				break
			}
		}
		if count != 2 {
			t.Fatal(count)
		}
	}
	next, all, err = questlog.EvaluateCycle([]int64{math.MaxInt64}, questlog.CycleCursor{Value: math.MaxInt64 - 1}, math.MaxInt64)
	if err != nil || next.Completed != 1 || next.Value != math.MaxInt64-1 || len(slices.Collect(all)) != 1 {
		t.Fatalf("%+v, %v", next, err)
	}
	next, all, err = questlog.EvaluateCycle([]int64{1}, questlog.CycleCursor{Completed: math.MaxInt64 - 1}, 1)
	if err != nil || next.Completed != math.MaxInt64 || len(slices.Collect(all)) != 1 {
		t.Fatalf("%+v, %v", next, err)
	}
}

func TestCycleErrors(t *testing.T) {
	for _, tc := range []struct {
		targets []int64
		prev    questlog.CycleCursor
		delta   int64
		want    error
	}{
		{[]int64{1, 1}, questlog.CycleCursor{}, 1, questlog.ErrThresholds},
		{[]int64{5}, questlog.CycleCursor{Value: 5}, 1, questlog.ErrProgress},
		{[]int64{5}, questlog.CycleCursor{Completed: -1}, 1, questlog.ErrProgress},
		{[]int64{5}, questlog.CycleCursor{Value: -1}, 1, questlog.ErrProgress},
		{[]int64{5}, questlog.CycleCursor{}, -1, questlog.ErrDelta},
		{[]int64{5}, questlog.CycleCursor{Completed: math.MaxInt64}, 1, questlog.ErrRoundOverflow},
		{[]int64{5}, questlog.CycleCursor{Completed: math.MaxInt64 - 1}, 10, questlog.ErrRoundOverflow},
	} {
		next, iter, err := questlog.EvaluateCycle(tc.targets, tc.prev, tc.delta)
		if next != tc.prev || iter != nil || !errors.Is(err, tc.want) {
			t.Fatalf("%+v: got %+v, %v", tc, next, err)
		}
	}
}

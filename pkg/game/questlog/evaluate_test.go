package questlog_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"testing"

	"github.com/rushteam/beauty/pkg/game/questlog"
)

func ExampleEvaluate() {
	targets := []int64{5, 10, 20}
	before := questlog.Cursor{Value: 4}
	after, stages, err := questlog.Evaluate(targets, before, 8)
	fmt.Println(before.Value, after.Value, stages, err)
	next, stages, err := questlog.Evaluate(targets, after, 1)
	fmt.Println(next.Value, len(stages), err)
	// Output:
	// 4 12 [{1 5} {2 10}] <nil>
	// 13 0 <nil>
}

func TestEvaluateInvalidInput(t *testing.T) {
	for _, tc := range []struct {
		name        string
		targets     []int64
		prev, delta int64
		want        error
	}{
		{"empty", nil, 0, 1, questlog.ErrThresholds},
		{"zero", []int64{0, 1}, 0, 1, questlog.ErrThresholds},
		{"negative", []int64{-1}, 0, 1, questlog.ErrThresholds},
		{"duplicate", []int64{1, 2, 2}, 0, 1, questlog.ErrThresholds},
		{"descending", []int64{2, 1}, 0, 0, questlog.ErrThresholds},
		{"below zero", []int64{5}, -1, 1, questlog.ErrProgress},
		{"above cap", []int64{5}, 6, 1, questlog.ErrProgress},
		{"negative delta", []int64{5}, 5, -1, questlog.ErrDelta},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := slices.Clone(tc.targets)
			before := questlog.Cursor{Value: tc.prev}
			got, stages, err := questlog.Evaluate(tc.targets, before, tc.delta)
			if !errors.Is(err, tc.want) || got != before || len(stages) != 0 || !slices.Equal(original, tc.targets) {
				t.Fatalf("Evaluate = (%v, %v, %v), thresholds = %v", got, stages, err, tc.targets)
			}
		})
	}
}

func TestEvaluateBoundaries(t *testing.T) {
	targets := []int64{5, 10, 20}
	for _, tc := range []struct {
		prev, delta, want int64
		crossed           []questlog.Crossing
	}{
		{0, 0, 0, nil},
		{4, 1, 5, []questlog.Crossing{{Stage: 1, Threshold: 5}}},
		{5, 5, 10, []questlog.Crossing{{Stage: 2, Threshold: 10}}},
		{10, 0, 10, nil},
		{12, 1, 13, nil},
		{13, 9, 20, []questlog.Crossing{{Stage: 3, Threshold: 20}}},
		{20, 1, 20, nil},
		{0, 25, 20, []questlog.Crossing{{Stage: 1, Threshold: 5}, {Stage: 2, Threshold: 10}, {Stage: 3, Threshold: 20}}},
	} {
		got, crossed, err := questlog.Evaluate(targets, questlog.Cursor{Value: tc.prev}, tc.delta)
		if err != nil || got.Value != tc.want || !slices.Equal(crossed, tc.crossed) {
			t.Errorf("Evaluate(%d, +%d) = (%v, %v, %v)", tc.prev, tc.delta, got, crossed, err)
		}
	}
	got, crossed, err := questlog.Evaluate([]int64{math.MaxInt64}, questlog.Cursor{Value: 1}, math.MaxInt64)
	if err != nil || got.Value != math.MaxInt64 || !slices.Equal(crossed, []questlog.Crossing{{Stage: 1, Threshold: math.MaxInt64}}) {
		t.Fatalf("overflow: %v, %v, %v", got, crossed, err)
	}
}

func TestEvaluateRestore(t *testing.T) {
	targets := []int64{5, 10, 20}
	after, _, err := questlog.Evaluate(targets, questlog.Cursor{Value: 4}, 8)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(after)
	if err != nil {
		t.Fatal(err)
	}
	var restored questlog.Cursor
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	want, stages, err := questlog.Evaluate(targets, after, 8)
	if err != nil {
		t.Fatal(err)
	}
	got, crossed, err := questlog.Evaluate(targets, restored, 8)
	if err != nil || got != want || !slices.Equal(crossed, stages) {
		t.Fatalf("restored = (%v, %v, %v), continuous = (%v, %v)", got, crossed, err, want, stages)
	}
}

func TestEvaluateSplit(t *testing.T) {
	targets := []int64{5, 10, 20}
	advance := func(start questlog.Cursor, delta int64) (questlog.Cursor, []questlog.Crossing) {
		next, crossed, err := questlog.Evaluate(targets, start, delta)
		if err != nil {
			t.Fatal(err)
		}
		return next, crossed
	}
	for value := range int64(21) {
		before := questlog.Cursor{Value: value}
		for a := range int64(22) {
			mid, first := advance(before, a)
			for b := range int64(22) {
				end, second := advance(mid, b)
				want, all := advance(before, a+b)
				if end != want || !slices.Equal(slices.Concat(first, second), all) {
					t.Fatalf("start %d, deltas %d + %d: %v %v %v vs %v %v", value, a, b, end, first, second, want, all)
				}
			}
		}
	}
}

func TestEvaluateSharedThresholds(t *testing.T) {
	targets := []int64{5, 10, 20}
	original := slices.Clone(targets)
	before := questlog.Cursor{Value: 4}
	want := []questlog.Crossing{{Stage: 1, Threshold: 5}, {Stage: 2, Threshold: 10}}
	var wg sync.WaitGroup
	for range 64 {
		wg.Go(func() {
			next, crossed, err := questlog.Evaluate(targets, before, 8)
			if err != nil || next.Value != 12 || !slices.Equal(crossed, want) {
				t.Errorf("Evaluate = (%v, %v, %v)", next, crossed, err)
			}
		})
	}
	wg.Wait()
	if !slices.Equal(original, targets) {
		t.Fatalf("thresholds changed: %v", targets)
	}
}

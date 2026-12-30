package questlog_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/rushteam/beauty/pkg/game/questlog"
)

func TestSnapshotRoundTrip(t *testing.T) {
	src := questlog.New(quests())
	src.Advance("a", "kill10", 10)
	src.Claim("a", "kill10")
	src.Advance("a", "login3", 3)
	src.Advance("b", "kill10", 4)
	snap := src.Snapshot()
	data, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var saved questlog.Snapshot[string]
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	calls := 0
	dst := questlog.New(quests(), questlog.WithOnClaim(func(string, questlog.Quest[string]) { calls++ }))
	dst.Advance("obsolete", "kill10", 5)
	if err := dst.Restore(saved); err != nil {
		t.Fatal(err)
	}
	saved.Owners["a"][0].Progress = 0
	delete(saved.Owners, "b")
	src.Reset("b")
	if !reflect.DeepEqual(snap, dst.Snapshot()) {
		t.Fatal("snapshot aliased or state lost")
	}
	if calls != 0 || dst.Claim("a", "kill10") || !dst.Claim("a", "login3") || calls != 1 {
		t.Fatalf("unexpected claim after restore, callbacks=%d", calls)
	}
	if st, ok := dst.Advance("a", "vip", 1); !ok || st.Status != questlog.StatusAchieved {
		t.Fatal(st)
	}
	if err := dst.Restore(questlog.New(quests()).Snapshot()); err != nil || len(dst.Snapshot().Owners) != 0 {
		t.Fatal("empty restore", err)
	}
}

func TestRestoreOwnerAfterPrerequisiteReset(t *testing.T) {
	src := questlog.New(quests())
	dst := questlog.New(quests())
	dst.Advance("other", "login3", 1)
	for _, owner := range []string{"claimed", "locked"} {
		src.Set(owner, "kill10", 10)
		src.Set(owner, "login3", 3)
		src.ClaimAll(owner)
		src.Set(owner, "vip", 1)
		if owner == "claimed" {
			src.Claim(owner, "vip")
		}
		src.Reset(owner, "login3")
		states := src.List(owner)
		slices.Reverse(states)
		if err := dst.RestoreOwner(owner, states); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(src.List(owner), dst.List(owner)) {
			t.Fatal(dst.List(owner))
		}
	}
	if st, _ := dst.StateOf("other", "login3"); st.Progress != 1 {
		t.Fatal(st)
	}
}

func TestRestoreAtomicValidation(t *testing.T) {
	log := questlog.New(quests())
	log.Set("existing", "login3", 2)
	before := log.Snapshot()
	fresh := questlog.New(quests())
	for name, mutate := range map[string]func([]questlog.State[string]){
		"unknown":   func(s []questlog.State[string]) { s[0].ID = "missing" },
		"duplicate": func(s []questlog.State[string]) { s[1] = s[0] },
		"target":    func(s []questlog.State[string]) { s[0].Target++ },
		"negative":  func(s []questlog.State[string]) { s[0].Progress = -1 },
		"over":      func(s []questlog.State[string]) { s[0].Progress = 11 },
		"claim":     func(s []questlog.State[string]) { s[0].Status = questlog.StatusClaimed },
		"unlocked":  func(s []questlog.State[string]) { s[2].Status = questlog.StatusInProgress },
		"invalid":   func(s []questlog.State[string]) { s[0].Status = 99 },
	} {
		t.Run(name, func(t *testing.T) {
			states := fresh.List("bad")
			mutate(states)
			snap := questlog.Snapshot[string]{Owners: map[string][]questlog.State[string]{"existing": fresh.List("ok"), "bad": states}}
			if err := log.Restore(snap); !errors.Is(err, questlog.ErrSnapshot) {
				t.Fatalf("got %v", err)
			}
			if !reflect.DeepEqual(before, log.Snapshot()) {
				t.Fatal("partial restore")
			}
		})
	}
	if err := log.RestoreOwner("existing", fresh.List("ok")[:1]); !errors.Is(err, questlog.ErrSnapshot) {
		t.Fatal(err)
	}
	if err := log.Restore(questlog.Snapshot[string]{}); !errors.Is(err, questlog.ErrSnapshot) || !reflect.DeepEqual(before, log.Snapshot()) {
		t.Fatal(err)
	}
}

func TestConcurrentSnapshotRestore(t *testing.T) {
	log := questlog.New(quests())
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 50 {
				log.Advance("a", "kill10", 1)
				log.Claim("a", "kill10")
				if err := log.Restore(log.Snapshot()); err != nil {
					t.Error(err)
				}
				if err := log.RestoreOwner("a", log.List("a")); err != nil {
					t.Error(err)
				}
				log.Reset("a")
			}
		})
	}
	wg.Wait()
}

package scylla

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/gocql/gocql"

	"github.com/ssenerg/gochat/internal/core/ids"
	"github.com/ssenerg/gochat/internal/core/models"
)

func TestNotifyLevelsLive(t *testing.T) {
	r := liveRepository(t)
	ctx := context.Background()
	me, muted, ch, other := ids.New(), ids.New(), ids.New(), ids.New()
	// A mute from before levels, as 0030 finds it.
	if err := r.query(ctx, "INSERT INTO channel_prefs (user_id, channel_id, muted) VALUES (?, ?, true)", me, muted).ExecRelease(); err != nil {
		t.Fatal(err)
	}
	level := func(id gocql.UUID) models.NotifyLevel {
		t.Helper()
		l, err := r.NotifyLevel(ctx, me, id)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	set := func(id gocql.UUID, l models.NotifyLevel) {
		t.Helper()
		if err := r.SetNotifyLevel(ctx, me, id, l); err != nil {
			t.Fatal(err)
		}
	}
	all := func(id gocql.UUID) []gocql.UUID {
		t.Helper()
		out, err := r.ListNotifyAll(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if l := level(muted); l != models.NotifyNothing {
		t.Fatalf("an old mute reads %q", l)
	}
	if l := level(ch); l != "" {
		t.Fatalf("an unset level reads %q", l)
	}

	set(ch, models.NotifyAll)
	set(other, models.NotifyMentions)
	got, err := r.ListNotifyLevels(ctx, me)
	want := map[gocql.UUID]models.NotifyLevel{muted: models.NotifyNothing, ch: models.NotifyAll, other: models.NotifyMentions}
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("levels %v, %v", got, err)
	}
	if got := all(ch); !slices.Equal(got, []gocql.UUID{me}) {
		t.Fatalf("who hears all of ch: %v", got)
	}

	// Back to the default, a cleared conversation stays cleared.
	cleared := ids.NewTime()
	if err := r.SetCleared(ctx, me, ch, cleared); err != nil {
		t.Fatal(err)
	}
	set(ch, "")
	if l, got := level(ch), all(ch); l != "" || len(got) != 0 {
		t.Fatalf("after the reset: %q, all %v", l, got)
	}
	if id, err := r.GetCleared(ctx, me, ch); err != nil || id != cleared {
		t.Fatalf("cleared %v, %v", id, err)
	}

	// An old mute moves to a level, and back to the default.
	set(muted, models.NotifyAll)
	if l := level(muted); l != models.NotifyAll {
		t.Fatalf("the old mute set to all reads %q", l)
	}
	set(muted, models.NotifyNothing)
	if l, got := level(muted), all(muted); l != models.NotifyNothing || len(got) != 0 {
		t.Fatalf("set to nothing: %q, all %v", l, got)
	}
	set(muted, "")
	if l := level(muted); l != "" {
		t.Fatalf("reset reads %q", l)
	}
}

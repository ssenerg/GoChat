package channels

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/gocql/gocql"
	"go.uber.org/zap"

	"github.com/ssenerg/gochat/internal/core/ids"
	"github.com/ssenerg/gochat/internal/core/models"
)

func TestAThreadReachesItsFollowers(t *testing.T) {
	author, replier, follower, quitter := ids.New(), ids.New(), ids.New(), ids.New()
	root := &models.Message{
		UserID: author, Participants: []gocql.UUID{replier, quitter, author},
		Followers: []gocql.UUID{follower}, Unfollowed: []gocql.UUID{quitter},
	}
	got := followers(root)
	want := []gocql.UUID{author, replier, follower}
	if len(got) != len(want) {
		t.Fatalf("followers %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("followers %v, want %v", got, want)
		}
	}
}

// threadRepo fails to list the broken thread, and records the threads it
// deletes.
type threadRepo struct {
	Repo
	broken  gocql.UUID
	mu      sync.Mutex
	deleted []gocql.UUID
}

func (r *threadRepo) ThreadContents(_ context.Context, _, rootID gocql.UUID) ([]*models.Message, error) {
	if rootID == r.broken {
		return nil, errors.New("down")
	}
	return []*models.Message{{ID: ids.NewTime(), RootID: rootID}}, nil
}

func (r *threadRepo) DeleteThread(_ context.Context, _, rootID gocql.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deleted = append(r.deleted, rootID)
	return nil
}

func (r *threadRepo) DeleteReactions(context.Context, gocql.UUID, gocql.UUID) error { return nil }

func TestAThreadThatCannotBeListedIsKept(t *testing.T) {
	broken, fine := ids.NewTime(), ids.NewTime()
	repo := &threadRepo{broken: broken}
	a := &channel{Deps: &Deps{Logger: zap.NewNop(), Repo: repo}, id: ids.New(), ch: &models.Channel{Kind: models.ChannelPublic}}
	a.dropThread(context.Background(), broken)
	a.dropThread(context.Background(), fine)
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		repo.mu.Lock()
		got := slices.Clone(repo.deleted)
		repo.mu.Unlock()
		if len(got) > 0 {
			if !slices.Equal(got, []gocql.UUID{fine}) {
				t.Fatalf("deleted %v, want only %v", got, fine)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no thread was deleted")
		}
	}
}

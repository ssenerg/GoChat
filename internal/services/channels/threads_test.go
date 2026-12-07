package channels

import (
	"testing"

	"github.com/gocql/gocql"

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

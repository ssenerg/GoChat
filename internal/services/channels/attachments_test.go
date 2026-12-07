package channels

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/gocql/gocql"
	"go.uber.org/zap"

	"github.com/ssenerg/gochat/internal/core/ids"
	"github.com/ssenerg/gochat/internal/core/models"
	ierrors "github.com/ssenerg/gochat/internal/errors"
)

// attachmentRepo reads at most 100 attachments at once, as Scylla does.
type attachmentRepo struct {
	Repo
	channel gocql.UUID
}

func (r *attachmentRepo) GetAttachments(_ context.Context, list []gocql.UUID) ([]*models.Attachment, error) {
	if len(list) > 100 {
		return nil, ierrors.InvalidArgument("too many attachments")
	}
	out := make([]*models.Attachment, len(list))
	for i, id := range list {
		out[i] = &models.Attachment{ID: id, ChannelID: r.channel, ObjectKey: id.String()}
	}
	return out, nil
}

func (r *attachmentRepo) DeleteAttachment(context.Context, *models.Attachment) error { return nil }

type countingStorage struct {
	mu      sync.Mutex
	deleted int
}

func (s *countingStorage) Delete(context.Context, string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleted++
	return nil
}

func TestDropAttachmentsDeletesMoreThanOneRead(t *testing.T) {
	id := ids.New()
	store := &countingStorage{}
	a := &channel{Deps: &Deps{Logger: zap.NewNop(), Repo: &attachmentRepo{channel: id}, Storage: store}, id: id}
	list := make([]gocql.UUID, 250)
	for i := range list {
		list[i] = ids.New()
	}
	a.dropAttachments(list)
	deadline := time.Now().Add(5 * time.Second)
	for {
		store.mu.Lock()
		n := store.deleted
		store.mu.Unlock()
		if n == len(list) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("deleted %d of %d files", n, len(list))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

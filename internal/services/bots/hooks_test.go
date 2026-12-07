package bots

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthdm/hollywood/actor"
	"github.com/gocql/gocql"
	"go.uber.org/zap"

	pb "github.com/ssenerg/gochat/api/protobuf/gen/gochat/v1"
	"github.com/ssenerg/gochat/internal/actors"
	"github.com/ssenerg/gochat/internal/core/ids"
	"github.com/ssenerg/gochat/internal/core/models"
	"github.com/ssenerg/gochat/internal/core/secure"
	ierrors "github.com/ssenerg/gochat/internal/errors"
	"github.com/ssenerg/gochat/internal/services/channels"
	"github.com/ssenerg/gochat/internal/services/directory"
	"github.com/ssenerg/gochat/internal/services/users"
)

// hookRepo keeps bots, their tokens and the people.
type hookRepo struct {
	Repo
	mu     sync.Mutex
	bots   map[gocql.UUID]*models.Bot
	tokens map[string]gocql.UUID
	people map[gocql.UUID]*models.User
}

func (r *hookRepo) CreateBot(_ context.Context, u *models.User, b *models.Bot) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bots[b.ID], r.people[u.ID], r.tokens[string(b.TokenHash)] = b, u, b.ID
	return nil
}

func (r *hookRepo) ListBotIDs(_ context.Context, owner gocql.UUID) ([]gocql.UUID, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []gocql.UUID
	for id, b := range r.bots {
		if b.OwnerID == owner {
			out = append(out, id)
		}
	}
	return out, nil
}

func (r *hookRepo) GetBot(_ context.Context, id gocql.UUID) (*models.Bot, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if b := r.bots[id]; b != nil {
		c := *b
		return &c, nil
	}
	return nil, ierrors.NotFound("bot not found")
}

func (r *hookRepo) GetBots(ctx context.Context, list []gocql.UUID) ([]*models.Bot, error) {
	var out []*models.Bot
	for _, id := range list {
		if b, err := r.GetBot(ctx, id); err == nil {
			out = append(out, b)
		}
	}
	return out, nil
}

func (r *hookRepo) BotOfToken(_ context.Context, hash []byte) (gocql.UUID, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if id, ok := r.tokens[string(hash)]; ok {
		return id, nil
	}
	return gocql.UUID{}, ierrors.NotFound("token not found")
}

func (r *hookRepo) ReplaceBotToken(_ context.Context, id gocql.UUID, old, hash []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.tokens, string(old))
	r.tokens[string(hash)] = id
	r.bots[id].TokenHash = hash
	return nil
}

func (r *hookRepo) DeleteBot(_ context.Context, b *models.Bot) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.tokens, string(b.TokenHash))
	delete(r.bots, b.ID)
	r.people[b.ID].Deactivated = true
	return nil
}

func (r *hookRepo) GetUser(_ context.Context, id gocql.UUID) (*models.User, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if u := r.people[id]; u != nil {
		c := *u
		return &c, nil
	}
	return nil, ierrors.NotFound("user not found")
}

func (r *hookRepo) GetUsers(ctx context.Context, list []gocql.UUID) ([]*models.User, error) {
	var out []*models.User
	for _, id := range list {
		if u, err := r.GetUser(ctx, id); err == nil {
			out = append(out, u)
		}
	}
	return out, nil
}

// hookWorld is a worker with stand-ins for the channels and the
// directory, which note what they were asked.
type hookWorld struct {
	w       *worker
	repo    *hookRepo
	owner   *models.Principal
	channel gocql.UUID
	mu      sync.Mutex
	kind    pb.ChannelType
	// refuseAdd and postErr are answered to AddMember and Post when set.
	refuseAdd, postErr error
	asked              []any
	members            []gocql.UUID
}

func newHookWorld(t *testing.T) *hookWorld {
	t.Helper()
	engine, err := actor.NewEngine(actor.NewEngineConfig())
	if err != nil {
		t.Fatal(err)
	}
	owner := &models.Principal{UserID: ids.New(), Role: models.SystemRoleUser}
	repo := &hookRepo{bots: map[gocql.UUID]*models.Bot{}, tokens: map[string]gocql.UUID{}, people: map[gocql.UUID]*models.User{
		owner.UserID: {ID: owner.UserID, Username: "alice", DisplayName: "Alice"},
	}}
	hw := &hookWorld{repo: repo, owner: owner, channel: ids.New(), kind: pb.ChannelType_CHANNEL_TYPE_PUBLIC}
	note := func(c *actor.Context) {
		hw.mu.Lock()
		hw.asked = append(hw.asked, c.Message())
		hw.mu.Unlock()
	}
	chans := engine.SpawnFunc(func(c *actor.Context) {
		hw.mu.Lock()
		defer hw.mu.Unlock()
		switch m := c.Message().(type) {
		case channels.View:
			actors.Reply(c, &pb.Channel{Id: m.ChannelID.String(), TeamId: "team", Type: hw.kind})
		case channels.AddMember:
			hw.asked = append(hw.asked, m)
			if hw.refuseAdd != nil {
				actors.Reply(c, hw.refuseAdd)
				return
			}
			id, _ := ids.Parse(m.UserID)
			hw.members = append(hw.members, id)
			actors.Reply(c, channels.Done{})
		case channels.BotMembers:
			actors.Reply(c, append([]gocql.UUID(nil), hw.members...))
		case channels.Post:
			hw.asked = append(hw.asked, m)
			if hw.postErr != nil {
				actors.Reply(c, hw.postErr)
				return
			}
			actors.Reply(c, &pb.Message{Content: m.Content})
		}
	}, "channels")
	dir := engine.SpawnFunc(func(c *actor.Context) {
		switch c.Message().(type) {
		case directory.AddBot, directory.RemoveBot:
			note(c)
			actors.Reply(c, directory.Done{})
		case directory.SetPhoto:
			note(c)
			actors.Reply(c, &pb.User{})
		}
	}, "directory")
	hw.w = &worker{Deps: &Deps{
		Logger: zap.NewNop(), Cfg: &Config{MaxPerOwner: 5}, Repo: repo, Users: users.NewCache(repo, 100, time.Minute),
		Engine: engine, Directory: dir, Channels: chans, Revoke: func(gocql.UUID, [][]byte, bool) {},
	}}
	return hw
}

// posts are the posts the channels were asked for.
func (hw *hookWorld) posts() []channels.Post {
	hw.mu.Lock()
	defer hw.mu.Unlock()
	var out []channels.Post
	for _, m := range hw.asked {
		if p, ok := m.(channels.Post); ok {
			out = append(out, p)
		}
	}
	return out
}

func (hw *hookWorld) create(t *testing.T, photo []byte) *CreatedHook {
	t.Helper()
	res, err := hw.w.createHook(context.Background(), CreateHook{P: hw.owner, ChannelID: hw.channel.String(), Name: "CI", Photo: photo})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestCreatingAHookMakesABotInItsChannel(t *testing.T) {
	hw := newHookWorld(t)
	res := hw.create(t, []byte("photo"))
	if !secure.IsHookToken(res.Token) || secure.IsBotToken(res.Token) {
		t.Fatalf("token %q", res.Token)
	}
	bot := res.Hook.GetBot()
	if !bot.GetBot() || bot.GetDisplayName() != "CI" || !strings.HasSuffix(bot.GetUsername(), "_bot") || res.Hook.GetOwner().GetId() != hw.owner.UserID.String() {
		t.Fatalf("hook %v", res.Hook)
	}
	id, _ := ids.Parse(bot.GetId())
	if b := hw.repo.bots[id]; b == nil || b.HookChannel != hw.channel || b.OwnerID != hw.owner.UserID || string(b.TokenHash) != string(secure.Hash(res.Token)) {
		t.Fatalf("stored %+v", b)
	}
	var added, joined, photo bool
	for _, m := range hw.asked {
		switch m := m.(type) {
		case directory.AddBot:
			added = m.BotID == id && m.TeamID == "team" && m.P == hw.owner
		case channels.AddMember:
			joined = m.UserID == id.String() && m.ChannelID == hw.channel && m.P == hw.owner
		case directory.SetPhoto:
			photo = m.P.UserID == id && m.P.Bot && string(m.Image) == "photo"
		}
	}
	if !added || !joined || !photo {
		t.Fatalf("team %v, channel %v, photo %v: %v", added, joined, photo, hw.asked)
	}

	list, err := hw.w.listHooks(context.Background(), ListHooks{P: hw.owner, ChannelID: hw.channel.String()})
	if err != nil || len(list) != 1 || list[0].GetBot().GetId() != id.String() || list[0].GetOwner().GetUsername() != "alice" {
		t.Fatalf("listed %v, %v", list, err)
	}
	// The settings list it as a webhook.
	bots, err := hw.w.list(context.Background(), hw.owner)
	if err != nil || len(bots) != 1 || bots[0].GetHookChannelId() != hw.channel.String() {
		t.Fatalf("the owner's bots: %v, %v", bots, err)
	}
}

func TestAHookIsNotMadeWhereItMayNotPost(t *testing.T) {
	hw := newHookWorld(t)
	ctx := context.Background()
	hw.refuseAdd = ierrors.New(ierrors.CodePermissionDenied, "only the channel's admins add bots to it")
	if _, err := hw.w.createHook(ctx, CreateHook{P: hw.owner, ChannelID: hw.channel.String(), Name: "CI"}); !ierrors.Is(err, ierrors.CodePermissionDenied) {
		t.Fatalf("a refused hook: %v", err)
	}
	removed := false
	for _, m := range hw.asked {
		_, ok := m.(directory.RemoveBot)
		removed = removed || ok
	}
	if len(hw.repo.bots) != 0 || len(hw.repo.tokens) != 0 || !removed {
		t.Fatalf("the refused hook's bot stayed: %v, removed %v", hw.repo.bots, removed)
	}
	hw.refuseAdd = nil

	hw.kind = pb.ChannelType_CHANNEL_TYPE_DIRECT
	if _, err := hw.w.createHook(ctx, CreateHook{P: hw.owner, ChannelID: hw.channel.String(), Name: "CI"}); !ierrors.Is(err, ierrors.CodeInvalidArgument) {
		t.Fatalf("a hook in a conversation: %v", err)
	}
	hw.kind = pb.ChannelType_CHANNEL_TYPE_PUBLIC
	if _, err := hw.w.createHook(ctx, CreateHook{P: hw.owner, ChannelID: hw.channel.String(), Name: " "}); !ierrors.Is(err, ierrors.CodeInvalidArgument) {
		t.Fatalf("a hook without a name: %v", err)
	}
	bot := &models.Principal{UserID: ids.New(), Bot: true}
	if _, err := hw.w.createHook(ctx, CreateHook{P: bot, ChannelID: hw.channel.String(), Name: "CI"}); !ierrors.Is(err, ierrors.CodePermissionDenied) {
		t.Fatalf("a bot made a hook: %v", err)
	}
	if len(hw.repo.bots) != 0 {
		t.Fatalf("bots were made: %v", hw.repo.bots)
	}
}

func TestAHookPostsAsItsBot(t *testing.T) {
	hw := newHookWorld(t)
	res := hw.create(t, nil)
	ctx := context.Background()
	link := &pb.Markup{Rows: []*pb.ButtonRow{{Buttons: []*pb.Button{{Text: "Logs", Action: &pb.Button_Url{Url: "https://ci.example.com/1"}}}}}}
	if _, err := hw.w.postHook(ctx, PostHook{Token: res.Token, Text: "Build passed", Username: " Deploys ", Markup: link}); err != nil {
		t.Fatal(err)
	}
	posts := hw.posts()
	if len(posts) != 1 {
		t.Fatalf("posts %v", posts)
	}
	p := posts[0]
	if p.P.UserID.String() != res.Hook.GetBot().GetId() || !p.P.Bot || p.ChannelID != hw.channel || p.Content != "Build passed" ||
		p.AuthorName != "Deploys" || p.Markup.GetRows()[0].GetButtons()[0].GetUrl() != "https://ci.example.com/1" {
		t.Fatalf("posted %+v", p)
	}
}

func TestAHookRefuses(t *testing.T) {
	hw := newHookWorld(t)
	res := hw.create(t, nil)
	ctx := context.Background()
	post := func(token string) error {
		_, err := hw.w.postHook(ctx, PostHook{Token: token, Text: "hi"})
		return err
	}
	for name, token := range map[string]string{
		"a bot's token": secure.BotToken(), "an unknown token": secure.HookToken(), "a session's token": secure.Token(), "nothing": "",
	} {
		if err := post(token); !ierrors.Is(err, ierrors.CodeUnauthenticated) {
			t.Errorf("%s: %v", name, err)
		}
	}

	callback := &pb.Markup{Rows: []*pb.ButtonRow{{Buttons: []*pb.Button{{Text: "Retry", Action: &pb.Button_CallbackData{CallbackData: "retry"}}}}}}
	if _, err := hw.w.postHook(ctx, PostHook{Token: res.Token, Text: "hi", Markup: callback}); !ierrors.Is(err, ierrors.CodeInvalidArgument) {
		t.Errorf("a callback button: %v", err)
	}
	if _, err := hw.w.postHook(ctx, PostHook{Token: res.Token, Text: "hi", Username: strings.Repeat("n", 65)}); !ierrors.Is(err, ierrors.CodeInvalidArgument) {
		t.Errorf("a long username: %v", err)
	}

	// The channel refuses a bot no longer in it, and archived channels.
	hw.postErr = ierrors.NotFound("channel not found")
	if err := post(res.Token); !ierrors.Is(err, ierrors.CodeFailedPrecondition) || !strings.Contains(err.Error(), "removed") {
		t.Errorf("a removed bot: %v", err)
	}
	hw.postErr = ierrors.FailedPrecondition("this channel is archived")
	if err := post(res.Token); !ierrors.Is(err, ierrors.CodeFailedPrecondition) || !strings.Contains(err.Error(), "archived") {
		t.Errorf("an archived channel: %v", err)
	}
	hw.postErr = nil

	// A reset ends the old token.
	id, _ := ids.Parse(res.Hook.GetBot().GetId())
	fresh, err := hw.w.resetToken(ctx, ResetToken{P: hw.owner, BotID: id.String()})
	if err != nil || !secure.IsHookToken(fresh) {
		t.Fatalf("reset %q, %v", fresh, err)
	}
	if err := post(res.Token); !ierrors.Is(err, ierrors.CodeUnauthenticated) {
		t.Errorf("the old token: %v", err)
	}
	if err := post(fresh); err != nil {
		t.Errorf("the new token: %v", err)
	}

	// It works while its owner is active.
	hw.repo.people[hw.owner.UserID].Deactivated = true
	hw.w.Users.Invalidate(hw.owner.UserID)
	if err := post(fresh); !ierrors.Is(err, ierrors.CodeUnauthenticated) {
		t.Errorf("a deactivated owner's hook: %v", err)
	}
	hw.repo.people[hw.owner.UserID].Deactivated = false
	hw.w.Users.Invalidate(hw.owner.UserID)

	// Deleting it ends its token.
	if _, err := hw.w.delete(ctx, Delete{P: hw.owner, BotID: id.String()}); err != nil {
		t.Fatal(err)
	}
	if err := post(fresh); !ierrors.Is(err, ierrors.CodeUnauthenticated) {
		t.Errorf("a deleted hook: %v", err)
	}
}

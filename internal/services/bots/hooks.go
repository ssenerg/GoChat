package bots

import (
	"context"
	"crypto/rand"
	"strings"

	"github.com/gocql/gocql"
	"go.uber.org/zap"

	pb "github.com/ssenerg/gochat/api/protobuf/gen/gochat/v1"
	"github.com/ssenerg/gochat/internal/actors"
	"github.com/ssenerg/gochat/internal/core/ids"
	"github.com/ssenerg/gochat/internal/core/models"
	"github.com/ssenerg/gochat/internal/core/secure"
	"github.com/ssenerg/gochat/internal/core/validate"
	ierrors "github.com/ssenerg/gochat/internal/errors"
	"github.com/ssenerg/gochat/internal/services/channels"
	"github.com/ssenerg/gochat/internal/services/convert"
	"github.com/ssenerg/gochat/internal/services/directory"
)

// An incoming webhook is a bot whose token only posts to one channel.

// CreateHook makes an incoming webhook in ChannelID; it replies with
// *CreatedHook.
type CreateHook struct {
	P         *models.Principal
	ChannelID string
	Name      string
	Photo     []byte
}

// CreatedHook is a new incoming webhook and its token, shown once.
type CreatedHook struct {
	Hook  *pb.Hook
	Token string
}

// ListHooks replies with the incoming webhooks of ChannelID.
type ListHooks struct {
	P         *models.Principal
	ChannelID string
}

// PostHook posts as the incoming webhook Token names.
type PostHook struct {
	Token    string
	Text     string
	Username string
	Markup   *pb.Markup
}

var errNoHook = ierrors.New(ierrors.CodeUnauthenticated, "no such webhook")

func (w *worker) createHook(ctx context.Context, msg CreateHook) (*CreatedHook, error) {
	if msg.P.Bot {
		return nil, ierrors.PermissionDenied()
	}
	chID, ok := ids.Parse(msg.ChannelID)
	if !ok {
		return nil, ierrors.InvalidArgument("invalid channel id")
	}
	display, err := validate.Line("name", msg.Name, 1, 64)
	if err != nil {
		return nil, err
	}
	ch, err := actors.Ask[*pb.Channel](ctx, w.Engine, w.Channels, channels.View{Target: channels.Target{P: msg.P, ChannelID: chID}})
	if err != nil {
		return nil, err
	}
	if t := ch.GetType(); t != pb.ChannelType_CHANNEL_TYPE_PUBLIC && t != pb.ChannelType_CHANNEL_TYPE_PRIVATE {
		return nil, ierrors.InvalidArgument("webhooks post to public and private channels")
	}
	if ch.GetArchivedAt() != nil {
		return nil, ierrors.FailedPrecondition("this channel is archived")
	}
	name := "hook_" + strings.ToLower(rand.Text()[:10]) + "_bot"
	b, u, token, err := w.newBot(ctx, msg.P.UserID, name, display, "", chID)
	if err != nil {
		return nil, err
	}
	if err := w.placeHook(ctx, msg.P, b, ch.GetTeamId(), msg.Photo); err != nil {
		if rerr := w.remove(ctx, msg.P, b); rerr != nil {
			w.Logger.Error("failed to delete a webhook that was not made", zap.String("bot", b.ID.String()), zap.Error(rerr))
		}
		return nil, err
	}
	if len(msg.Photo) > 0 {
		w.Users.Invalidate(b.ID)
		if u, err = w.Users.Get(ctx, b.ID); err != nil {
			return nil, err
		}
	}
	owner, err := w.Users.Get(ctx, msg.P.UserID)
	if err != nil {
		return nil, err
	}
	return &CreatedHook{Hook: hookView(b, u, owner), Token: token}, nil
}

// placeHook adds a new hook's bot to its channel and the channel's team,
// as p may, and gives it its photo.
func (w *worker) placeHook(ctx context.Context, p *models.Principal, b *models.Bot, teamID string, photo []byte) error {
	if _, err := actors.Ask[directory.Done](ctx, w.Engine, w.Directory, directory.AddBot{P: p, BotID: b.ID, TeamID: teamID}); err != nil {
		return err
	}
	add := channels.AddMember{Target: channels.Target{P: p, ChannelID: b.HookChannel}, UserID: b.ID.String()}
	if _, err := actors.Ask[channels.Done](ctx, w.Engine, w.Channels, add); err != nil {
		return err
	}
	if len(photo) == 0 {
		return nil
	}
	bot := &models.Principal{UserID: b.ID, Role: models.SystemRoleUser, Bot: true}
	_, err := actors.Ask[*pb.User](ctx, w.Engine, w.Directory, directory.SetPhoto{P: bot, Image: photo})
	return err
}

func hookView(b *models.Bot, u, owner *models.User) *pb.Hook {
	return &pb.Hook{
		Bot: convert.PublicUser(u), ChannelId: b.HookChannel.String(),
		Owner: convert.PublicUser(owner), CreatedAt: convert.Time(b.CreatedAt),
	}
}

func (w *worker) listHooks(ctx context.Context, msg ListHooks) ([]*pb.Hook, error) {
	chID, ok := ids.Parse(msg.ChannelID)
	if !ok {
		return nil, ierrors.InvalidArgument("invalid channel id")
	}
	botIDs, err := actors.Ask[[]gocql.UUID](ctx, w.Engine, w.Channels, channels.BotMembers{Target: channels.Target{P: msg.P, ChannelID: chID}})
	if err != nil || len(botIDs) == 0 {
		return nil, err
	}
	found, err := w.Repo.GetBots(ctx, botIDs)
	if err != nil {
		return nil, err
	}
	var (
		hooks  []*models.Bot
		people []gocql.UUID
	)
	for _, b := range found {
		if b.HookChannel == chID {
			hooks = append(hooks, b)
			people = append(people, b.ID, b.OwnerID)
		}
	}
	if len(hooks) == 0 {
		return nil, nil
	}
	users, err := w.Users.GetMany(ctx, people)
	if err != nil {
		return nil, err
	}
	var out []*pb.Hook
	for _, b := range hooks {
		if u, owner := users[b.ID], users[b.OwnerID]; u != nil && !u.Deactivated && owner != nil {
			out = append(out, hookView(b, u, owner))
		}
	}
	return out, nil
}

// postHook posts as a hook's bot. It works while the bot and its owner are
// active, as a bot's token does.
func (w *worker) postHook(ctx context.Context, msg PostHook) (Done, error) {
	if !secure.IsHookToken(msg.Token) {
		return Done{}, errNoHook
	}
	id, err := w.Repo.BotOfToken(ctx, secure.Hash(msg.Token))
	if ierrors.Is(err, ierrors.CodeNotFound) {
		return Done{}, errNoHook
	}
	if err != nil {
		return Done{}, err
	}
	b, err := w.Repo.GetBot(ctx, id)
	if ierrors.Is(err, ierrors.CodeNotFound) || (err == nil && ids.IsZero(b.HookChannel)) {
		return Done{}, errNoHook
	}
	if err != nil {
		return Done{}, err
	}
	people, err := w.Users.GetMany(ctx, []gocql.UUID{b.ID, b.OwnerID})
	if err != nil {
		return Done{}, err
	}
	if u, owner := people[b.ID], people[b.OwnerID]; u == nil || u.Deactivated || owner == nil || owner.Deactivated {
		return Done{}, errNoHook
	}
	name, err := validate.Line("username", msg.Username, 0, 64)
	if err != nil {
		return Done{}, err
	}
	for _, row := range msg.Markup.GetRows() {
		for _, btn := range row.GetButtons() {
			if btn.GetUrl() == "" {
				return Done{}, ierrors.InvalidArgument("a webhook's buttons are links: give each a url")
			}
		}
	}
	bot := &models.Principal{UserID: b.ID, Role: models.SystemRoleUser, Bot: true}
	post := channels.Post{Target: channels.Target{P: bot, ChannelID: b.HookChannel}, Content: msg.Text, Markup: msg.Markup, AuthorName: name}
	_, err = actors.Ask[*pb.Message](ctx, w.Engine, w.Channels, post)
	// Its bot is no longer a member: removed, or the channel is gone.
	if ierrors.Is(err, ierrors.CodeNotFound) || ierrors.Is(err, ierrors.CodePermissionDenied) {
		return Done{}, ierrors.FailedPrecondition("the webhook's bot was removed from its channel")
	}
	return Done{}, err
}

package web

import (
	"cmp"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"

	pb "github.com/ssenerg/gochat/api/protobuf/gen/gochat/v1"
	"github.com/ssenerg/gochat/internal/client/drpc"
	"github.com/ssenerg/gochat/internal/core/secure"
	ierrors "github.com/ssenerg/gochat/internal/errors"
)

// Incoming webhooks: POST /hooks/<token> posts to the hook's channel. The
// token is the only credential, so the path is never logged.

// hookRate and hookBurst bound how fast one hook posts, per gateway.
const (
	hookRate  = 1
	hookBurst = 20
	hooksPath = "/hooks/"
)

func isHook(r *http.Request) bool { return strings.HasPrefix(r.URL.Path, hooksPath) }

// logPath is r's path as logs may show it.
func logPath(r *http.Request) string {
	if isHook(r) {
		return hooksPath + "…"
	}
	return r.URL.Path
}

func (h *Handler) postHook(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	if !secure.IsHookToken(token) {
		h.hookFail(w, ierrors.Unauthenticated())
		return
	}
	if ok, wait := h.hooks.Allow(secure.PublicID(secure.Hash(token))); !ok {
		retryAfter(w, wait)
		h.botWrite(w, http.StatusTooManyRequests, botReply{ErrorCode: http.StatusTooManyRequests, Description: "too many messages, slow down"})
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRPCBody))
	if err != nil {
		h.hookFail(w, ierrors.InvalidArgument("the request is too large"))
		return
	}
	req := &pb.PostHookRequest{}
	if err := jsonIn.Unmarshal(body, req); err != nil {
		h.hookFail(w, ierrors.InvalidArgument("the request is not JSON of text, username and markup"))
		return
	}
	req.Token = token
	call := h.call(r)
	call.Session = ""
	ctx, cancel := h.client.Context(r.Context(), call)
	defer cancel()
	if _, err := h.client.Bots.PostHook(ctx, req); err != nil {
		h.hookFail(w, err)
		return
	}
	h.botWrite(w, http.StatusOK, botReply{OK: true})
}

// hookFail answers as the HTTP Bot API does; an unknown token is a page
// that is not there.
func (h *Handler) hookFail(w http.ResponseWriter, err error) {
	e := drpc.Err(err)
	status := statusOf(e.Code)
	switch {
	case e.Code == ierrors.CodeUnauthenticated:
		status, e.Message = http.StatusNotFound, "no such webhook"
	case e.Code == ierrors.CodeResourceExhausted:
		retryAfter(w, time.Second)
	case status >= 500:
		h.logger.Error("webhook post failed", zap.Error(err))
	}
	h.botWrite(w, status, botReply{ErrorCode: status, Description: e.Message})
}

// hooksData is a channel's incoming webhooks, in its settings.
type hooksData struct {
	Team    *pb.Team
	Channel string
	MeID    string
	List    []*pb.Hook
	// URL is a hook's address, shown once.
	URL           *shownToken
	Status, Error string
}

func (h *Handler) hookURL(token string) string {
	return strings.TrimSuffix(h.cfg.PublicURL, "/") + hooksPath + token
}

// hooksFragment answers with a channel's webhooks, after a change to them
// when err, ok or shown is set.
func (h *Handler) hooksFragment(w http.ResponseWriter, r *http.Request, err error, ok string, shown *shownToken) {
	u, team, ctx, cancel := h.teamFor(w, r)
	if team == nil {
		return
	}
	defer cancel()
	chID, found := h.channelTarget(w, r)
	if !found {
		return
	}
	res, lerr := h.client.Bots.ListHooks(ctx, &pb.ListHooksRequest{ChannelId: chID})
	if lerr != nil {
		h.fail(w, r, lerr)
		return
	}
	slices.SortFunc(res.Hooks, func(a, b *pb.Hook) int { return cmp.Compare(a.GetBot().GetDisplayName(), b.GetBot().GetDisplayName()) })
	d := hooksData{Team: team, Channel: chID, MeID: u.GetId(), List: res.Hooks}
	if err != nil {
		d.Error = drpc.Err(err).Message
	} else {
		d.Status, d.URL = ok, shown
	}
	h.fragment(w, r, http.StatusOK, "hooks", d)
}

func (h *Handler) channelHooks(w http.ResponseWriter, r *http.Request) {
	h.hooksFragment(w, r, nil, "", nil)
}

func (h *Handler) createHook(w http.ResponseWriter, r *http.Request) {
	if h.signedIn(w, r) == nil {
		return
	}
	chID, ok := h.channelTarget(w, r)
	if !ok {
		return
	}
	form := url.Values{}
	photo, err := h.readPhoto(w, r, form)
	if err != nil {
		h.hooksFragment(w, r, err, "", nil)
		return
	}
	ctx, cancel := h.ctx(r)
	defer cancel()
	res, err := h.client.Bots.CreateHook(ctx, &pb.CreateHookRequest{ChannelId: chID, Name: form.Get("name"), Photo: photo})
	if err != nil {
		h.hooksFragment(w, r, err, "", nil)
		return
	}
	h.hooksFragment(w, r, nil, "", &shownToken{Bot: res.Hook.GetBot().GetDisplayName(), Value: h.hookURL(res.Token)})
}

func (h *Handler) resetHook(w http.ResponseWriter, r *http.Request) {
	if h.signedIn(w, r) == nil {
		return
	}
	id := r.PathValue("bot")
	if !uuidRe.MatchString(id) {
		h.notFound(w, r)
		return
	}
	ctx, cancel := h.ctx(r)
	defer cancel()
	res, err := h.client.Bots.ResetBotToken(ctx, &pb.ResetBotTokenRequest{BotId: id})
	if err != nil {
		h.hooksFragment(w, r, err, "", nil)
		return
	}
	h.hooksFragment(w, r, nil, "", &shownToken{Value: h.hookURL(res.Token)})
}

func (h *Handler) deleteHook(w http.ResponseWriter, r *http.Request) {
	if h.signedIn(w, r) == nil {
		return
	}
	id := r.PathValue("bot")
	if !uuidRe.MatchString(id) {
		h.notFound(w, r)
		return
	}
	ctx, cancel := h.ctx(r)
	defer cancel()
	_, err := h.client.Bots.DeleteBot(ctx, &pb.DeleteBotRequest{BotId: id})
	h.hooksFragment(w, r, err, "The webhook was deleted.", nil)
}

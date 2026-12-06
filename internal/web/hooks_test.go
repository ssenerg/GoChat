package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"storj.io/drpc/drpcmetadata"
	"storj.io/drpc/drpcmux"

	pb "github.com/ssenerg/gochat/api/protobuf/gen/gochat/v1"
	"github.com/ssenerg/gochat/internal/core/secure"
	ierrors "github.com/ssenerg/gochat/internal/errors"
)

// hookServer posts for its tokens and answers the error a text names.
type hookServer struct {
	pb.DRPCBotServiceUnimplementedServer
	mu       sync.Mutex
	posted   []*pb.PostHookRequest
	sessions []string
}

func (f *hookServer) PostHook(ctx context.Context, req *pb.PostHookRequest) (*pb.PostHookResponse, error) {
	md, _ := drpcmetadata.Get(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions = append(f.sessions, md["x-session"])
	switch req.Text {
	case "gone":
		return nil, rpcErr(ierrors.CodeUnauthenticated, "no such webhook")
	case "archived":
		return nil, rpcErr(ierrors.CodeFailedPrecondition, "this channel is archived")
	case "fast":
		return nil, rpcErr(ierrors.CodeResourceExhausted, "you are posting too fast")
	}
	f.posted = append(f.posted, req)
	return &pb.PostHookResponse{}, nil
}

func postHookTo(h http.Handler, path, body string, cookie bool) (*httptest.ResponseRecorder, botReply) {
	r := httptest.NewRequest(http.MethodPost, flowOrigin+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if cookie {
		r.AddCookie(&http.Cookie{Name: "gochat_session", Value: secure.Token()})
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var reply botReply
	_ = json.Unmarshal(w.Body.Bytes(), &reply)
	return w, reply
}

func TestAHookPosts(t *testing.T) {
	f := &hookServer{}
	b := newGateway(t, func(mux *drpcmux.Mux) error { return pb.DRPCRegisterBotService(mux, f) })
	token := secure.HookToken()
	// No CSRF token, and a browser's session is not passed on.
	w, reply := postHookTo(b.h, "/hooks/"+token, `{"text": "Build 12 passed", "username": "CI", "markup": {"rows": [{"buttons": [{"text": "Logs", "url": "https://ci.example.com/12"}]}]}}`, true)
	if w.Code != http.StatusOK || !reply.OK || w.Body.String() != "{\"ok\":true}\n" {
		t.Fatalf("post: %d %s", w.Code, w.Body)
	}
	if len(f.posted) != 1 || f.sessions[0] != "" {
		t.Fatalf("posted %v with sessions %q", f.posted, f.sessions)
	}
	p := f.posted[0]
	if p.Token != token || p.Text != "Build 12 passed" || p.Username != "CI" || p.Markup.GetRows()[0].GetButtons()[0].GetUrl() != "https://ci.example.com/12" {
		t.Fatalf("posted %v", p)
	}
	// The body cannot name another token.
	if w, _ := postHookTo(b.h, "/hooks/"+token, `{"text": "x", "token": "`+secure.HookToken()+`"}`, false); w.Code != http.StatusOK || f.posted[1].Token != token {
		t.Fatalf("a token in the body: %d %v", w.Code, f.posted[1])
	}
}

func TestAHookRefusesAsTheBotAPIDoes(t *testing.T) {
	f := &hookServer{}
	b := newGateway(t, func(mux *drpcmux.Mux) error { return pb.DRPCRegisterBotService(mux, f) })
	token := secure.HookToken()
	for _, c := range []struct {
		name, path, body string
		status           int
		says             string
	}{
		{"a bot's token", "/hooks/" + secure.BotToken(), `{"text": "hi"}`, http.StatusNotFound, "no such webhook"},
		{"garbage", "/hooks/nope", `{"text": "hi"}`, http.StatusNotFound, "no such webhook"},
		{"an unknown token", "/hooks/" + token, `{"text": "gone"}`, http.StatusNotFound, "no such webhook"},
		{"an archived channel", "/hooks/" + token, `{"text": "archived"}`, http.StatusConflict, "archived"},
		{"not JSON", "/hooks/" + token, `text=hi`, http.StatusBadRequest, "not JSON"},
		{"a huge body", "/hooks/" + token, `{"text": "` + strings.Repeat("a", maxRPCBody) + `"}`, http.StatusBadRequest, "too large"},
		{"the server's limit", "/hooks/" + token, `{"text": "fast"}`, http.StatusTooManyRequests, "too fast"},
	} {
		w, reply := postHookTo(b.h, c.path, c.body, false)
		if w.Code != c.status || reply.OK || reply.ErrorCode != c.status || !strings.Contains(reply.Description, c.says) {
			t.Errorf("%s: %d %s", c.name, w.Code, w.Body)
		}
		if c.status == http.StatusTooManyRequests && w.Header().Get("Retry-After") != "1" {
			t.Errorf("%s: Retry-After %q", c.name, w.Header().Get("Retry-After"))
		}
	}
	if len(f.posted) != 0 {
		t.Fatalf("posted %v", f.posted)
	}
}

func TestAHookIsRateLimited(t *testing.T) {
	f := &hookServer{}
	b := newGateway(t, func(mux *drpcmux.Mux) error { return pb.DRPCRegisterBotService(mux, f) })
	token, other := secure.HookToken(), secure.HookToken()
	for i := range hookBurst {
		if w, _ := postHookTo(b.h, "/hooks/"+token, `{"text": "hi"}`, false); w.Code != http.StatusOK {
			t.Fatalf("post %d: %d %s", i, w.Code, w.Body)
		}
	}
	w, reply := postHookTo(b.h, "/hooks/"+token, `{"text": "hi"}`, false)
	if w.Code != http.StatusTooManyRequests || reply.ErrorCode != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "1" {
		t.Fatalf("past the burst: %d %q %s", w.Code, w.Header().Get("Retry-After"), w.Body)
	}
	if len(f.posted) != hookBurst {
		t.Fatalf("%d posted", len(f.posted))
	}
	// Each hook has its own budget.
	if w, _ := postHookTo(b.h, "/hooks/"+other, `{"text": "hi"}`, false); w.Code != http.StatusOK {
		t.Fatalf("another hook: %d", w.Code)
	}
}

func TestAHooksTokenIsNotLogged(t *testing.T) {
	token := secure.HookToken()
	r := httptest.NewRequest(http.MethodPost, "/hooks/"+token, nil)
	if p := logPath(r); strings.Contains(p, token) {
		t.Fatalf("logged %q", p)
	}
	if p := logPath(httptest.NewRequest(http.MethodGet, "/settings", nil)); p != "/settings" {
		t.Fatalf("logged %q", p)
	}
}

func TestAHookFormsPhotoIsOptional(t *testing.T) {
	h := &Handler{photoReads: make(chan struct{}, 1), cfg: &Config{HTTP: &HTTPConfig{TransferTimeout: time.Minute, TransferIdleTimeout: time.Minute}}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var form url.Values
		if r.URL.Query().Has("form") {
			form = url.Values{}
		}
		photo, err := h.readPhoto(w, r, form)
		_, _ = fmt.Fprintf(w, "%s|%d|%v", form.Get("name"), len(photo), err)
	}))
	defer srv.Close()
	send := func(query string, emptyFile bool) string {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		_ = mw.WriteField("name", "CI")
		if emptyFile {
			_, _ = mw.CreateFormFile("photo", "")
		}
		_ = mw.Close()
		res, err := http.Post(srv.URL+query, mw.FormDataContentType(), &body)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(res.Body)
		return string(b)
	}
	for _, empty := range []bool{true, false} {
		if got := send("?form", empty); got != "CI|0|<nil>" {
			t.Errorf("no photo chosen (part sent %v): %q", empty, got)
		}
	}
	if got := send("", true); !strings.Contains(got, "choose a picture") {
		t.Errorf("a profile photo still wants one: %q", got)
	}
}

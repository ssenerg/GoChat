package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	pb "github.com/ssenerg/gochat/api/protobuf/gen/gochat/v1"
	"github.com/ssenerg/gochat/pkg/gochat"
)

var (
	botTokenRe = regexp.MustCompile(`<code>(b_[A-Za-z0-9_-]+)</code>`)
	botIDRe    = regexp.MustCompile(`/settings/bots/([0-9a-f-]{36})/team`)
	hookURLRe  = regexp.MustCompile(`<code>https?://[^<]*/hooks/(h_[A-Za-z0-9_-]+)</code>`)
	hookIDRe   = regexp.MustCompile(`/hooks/([0-9a-f-]{36})/token`)
)

// hookExample is the guide's incoming webhook example, as written.
func hookExample(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../docs/bots.md")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(b), "## Incoming webhooks")
	_, rest, ok := strings.Cut(rest, "```sh\n")
	block, _, _ := strings.Cut(rest, "```")
	if !ok || !strings.Contains(block, "curl") {
		t.Fatal("the guide has no incoming webhook example")
	}
	return block
}

// postHook posts body to an incoming webhook, with no cookie.
func postHook(t *testing.T, token, body string) (*http.Response, botReply) {
	t.Helper()
	res, err := http.Post(baseURL+"/hooks/"+token, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	out, _ := io.ReadAll(res.Body)
	var r botReply
	if err := json.Unmarshal(out, &r); err != nil {
		t.Fatalf("hook: %d %q", res.StatusCode, out)
	}
	return res, r
}

// postHookPatiently posts as postHook does, waiting out the hook's rate
// limit, which is checked before the token.
func postHookPatiently(t *testing.T, token, body string) (*http.Response, botReply) {
	t.Helper()
	for range 5 {
		res, r := postHook(t, token, body)
		if res.StatusCode != http.StatusTooManyRequests {
			return res, r
		}
		wait, _ := strconv.Atoi(res.Header.Get("Retry-After"))
		time.Sleep(time.Duration(max(wait, 1)) * time.Second)
	}
	t.Fatal("the hook stayed limited")
	return nil, botReply{}
}

// botNext waits for the bot's next update that matches.
func botNext(t *testing.T, c *gochat.Client, what string, match func(*pb.Event) bool) *pb.Event {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case u, ok := <-c.Updates():
			if !ok {
				t.Fatalf("the bot stopped waiting for %s: %v", what, c.Err())
			}
			if u.Event != nil && match(u.Event) {
				return u.Event
			}
		case <-deadline:
			t.Fatalf("the bot got no %s", what)
		}
	}
}

// postedBy matches a message posted by someone other than the bot.
func postedBy(bot string, content func(string) bool) func(*pb.Event) bool {
	return func(ev *pb.Event) bool {
		m := ev.GetMessagePosted().GetMessage()
		return m != nil && m.GetAuthor().GetId() != bot && content(m.Content)
	}
}

// botReply is the HTTP Bot API's answer.
type botReply struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	ErrorCode   int             `json:"error_code"`
	Description string          `json:"description"`
}

func botHTTP(t *testing.T, token, method string, body any) (int, botReply) {
	t.Helper()
	a := newApp(t)
	a.token = token
	b, _ := json.Marshal(body)
	res, out := a.raw(http.MethodPost, "/api/v2/bot/"+method, b, http.Header{"Content-Type": {"application/json"}})
	var r botReply
	if err := json.Unmarshal(out, &r); err != nil {
		t.Fatalf("%s: %d %q", method, res.StatusCode, out)
	}
	return res.StatusCode, r
}

func testBots(t *testing.T, admin *client, adminWS *socket, teamID, town string, view func(*socket, string)) {
	tag := random(4)
	name := "e2e" + tag + "bot"
	_, page := admin.hx("/settings/bots", url.Values{"username": {name}, "display_name": {"Echo " + tag}})
	tm, im := botTokenRe.FindStringSubmatch(page), botIDRe.FindStringSubmatch(page)
	if tm == nil || im == nil {
		t.Fatalf("creating a bot showed no token: %s", page)
	}
	token, botID := tm[1], im[1]
	if _, page := admin.hx("/settings/bots/"+botID+"/team", url.Values{"team_id": {teamID}}); !strings.Contains(page, "joined the team") {
		t.Fatalf("adding the bot to the team: %s", page)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c, err := gochat.Dial(ctx, gochat.Options{URL: baseURL, Token: token, Client: "e2e"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if me := c.Me(); !me.Bot || me.Username != name {
		t.Fatalf("the bot is %v", me)
	}

	adminAPI := newApp(t)
	adminUser := adminAPI.login(adminName, adminPass)
	adminAPI.must("gochat.v1.ChannelService/AddChannelMember", &pb.AddChannelMemberRequest{ChannelId: town, UserId: botID}, &pb.AddChannelMemberResponse{})
	botNext(t, c, "its joining", func(ev *pb.Event) bool { return ev.GetChannelJoined().GetChannel().GetId() == town })

	if err := c.Call(ctx, "gochat.v1.BotService/SetCommands", &pb.SetCommandsRequest{Commands: []*pb.BotCommand{
		{Name: "echo", Description: "Repeat " + tag},
	}}, &pb.SetCommandsResponse{}); err != nil {
		t.Fatal(err)
	}
	if _, list := admin.do(http.MethodGet, "/m/"+town+"/commands?q=ec", nil, "", true); !strings.Contains(list, "/echo") || !strings.Contains(list, "Repeat "+tag) {
		t.Fatalf("the composer suggests no /echo: %s", list)
	}

	view(adminWS, town)
	// Each step reports on its own test.
	step := func(name string, f func(t *testing.T)) {
		t.Run(name, func(t *testing.T) {
			admin.t, adminWS.t = t, t
			f(t)
		})
	}
	var reply *pb.Message
	step("a command gets an answer with a button", func(t *testing.T) {
		adminWS.send(map[string]string{"op": "post", "channel_id": town, "content": "/echo hi " + tag})
		ev := botNext(t, c, "the command", postedBy(botID, func(s string) bool { return s == "/echo hi "+tag }))
		m := ev.GetMessagePosted().GetMessage()
		if cmd, args, ok := gochat.Command(m.Content, name); !ok || cmd != "echo" || args != "hi "+tag {
			t.Fatalf("command %q %q %v", cmd, args, ok)
		}
		res := &pb.PostMessageResponse{}
		err := c.Call(ctx, "gochat.v1.MessageService/PostMessage", &pb.PostMessageRequest{
			ChannelId: town, Content: "hi " + tag,
			Markup: &pb.Markup{Rows: []*pb.ButtonRow{{Buttons: []*pb.Button{{Text: "Thanks", Action: &pb.Button_CallbackData{CallbackData: "thanks"}}}}}},
		}, res)
		if err != nil {
			t.Fatal(err)
		}
		reply = res.Message
		adminWS.expect(10*time.Second, `id="msg-`+reply.Id, `data-press="thanks"`, `badge bot`)
	})

	step("a press reaches the bot and its answer the presser", func(t *testing.T) {
		if reply == nil {
			t.Skip("no message to press")
		}
		adminWS.send(map[string]string{"op": "press", "channel_id": town, "message_id": reply.Id, "data": "thanks"})
		q := botNext(t, c, "the press", func(ev *pb.Event) bool { return ev.GetCallbackQuery() != nil }).GetCallbackQuery()
		if q.Data != "thanks" || q.GetMessage().GetId() != reply.Id || q.GetFrom().GetId() == "" {
			t.Fatalf("query %v", q)
		}
		if err := c.Call(ctx, "gochat.v1.BotService/AnswerCallback", &pb.AnswerCallbackRequest{QueryId: q.Id, Text: "welcome " + tag}, &pb.AnswerCallbackResponse{}); err != nil {
			t.Fatal(err)
		}
		adminWS.expect(10*time.Second, "toast", "welcome "+tag)
		// A button the message does not have.
		adminWS.send(map[string]string{"op": "press", "channel_id": town, "message_id": reply.Id, "data": "forged"})
		adminWS.expect(10*time.Second, "toast", "no such button")
	})

	step("privacy keeps plain messages from the bot", func(t *testing.T) {
		adminWS.send(map[string]string{"op": "post", "channel_id": town, "content": "just chatting " + tag})
		adminWS.expect(10*time.Second, "just chatting "+tag)
		adminWS.send(map[string]string{"op": "post", "channel_id": town, "content": "/ping " + tag})
		ev := botNext(t, c, "a message", postedBy(botID, func(s string) bool { return strings.HasSuffix(s, tag) }))
		if got := ev.GetMessagePosted().GetMessage().Content; got != "/ping "+tag {
			t.Fatalf("the bot got %q", got)
		}
	})

	step("the bot writes to a person first", func(t *testing.T) {
		dm, err := c.OpenDirect(ctx, teamID, adminUser.Id)
		if err != nil {
			t.Fatal(err)
		}
		if dm.Type != pb.ChannelType_CHANNEL_TYPE_DIRECT {
			t.Fatalf("the bot opened %v", dm)
		}
		if err := c.Call(ctx, "gochat.v1.MessageService/PostMessage", &pb.PostMessageRequest{ChannelId: dm.Id, Content: "reminder " + tag}, &pb.PostMessageResponse{}); err != nil {
			t.Fatal(err)
		}
		// The person gets the conversation in their sidebar and a notice
		// of its first message, in either order.
		var listed, noticed bool
		deadline := time.After(10 * time.Second)
		for !listed || !noticed {
			select {
			case f, ok := <-adminWS.in:
				if !ok {
					t.Fatal("the socket closed")
				}
				listed = listed || (strings.Contains(f, `id="channel-lists"`) && strings.Contains(f, dm.Id))
				noticed = noticed || (strings.Contains(f, `id="notify"`) && strings.Contains(f, "reminder "+tag))
			case <-deadline:
				t.Fatalf("listed %v, noticed %v", listed, noticed)
			}
		}
		if again, err := c.OpenDirect(ctx, teamID, adminUser.Id); err != nil || again.Id != dm.Id {
			t.Fatalf("opening it again: %v %v", again, err)
		}
		// The bot gets every message of it.
		adminWS.send(map[string]string{"op": "post", "channel_id": dm.Id, "content": "thanks " + tag})
		botNext(t, c, "the answer", postedBy(botID, func(s string) bool { return s == "thanks "+tag }))

		var e *gochat.Error
		err = c.Call(ctx, "gochat.v1.ChannelService/OpenGroupChannel", &pb.OpenGroupChannelRequest{TeamId: teamID, UserIds: []string{adminUser.Id}}, &pb.OpenGroupChannelResponse{})
		if !errors.As(err, &e) || e.Code != 12 {
			t.Fatalf("a bot opened a group: %v", err)
		}
		// Blocked, it neither opens the conversation nor writes in it.
		adminAPI.must("gochat.v1.SafetyService/BlockUser", &pb.BlockUserRequest{UserId: botID}, &pb.BlockUserResponse{})
		open := map[string]string{"team_id": teamID, "user_id": adminUser.Id}
		if status, r := botHTTP(t, token, "openDirect", open); status != http.StatusForbidden || r.OK {
			t.Fatalf("openDirect to someone who blocked the bot: %d %+v", status, r)
		}
		err = c.Call(ctx, "gochat.v1.MessageService/PostMessage", &pb.PostMessageRequest{ChannelId: dm.Id, Content: "blocked " + tag}, &pb.PostMessageResponse{})
		if !errors.As(err, &e) || e.Code != 7 {
			t.Fatalf("a blocked bot posted: %v", err)
		}
		adminAPI.must("gochat.v1.SafetyService/UnblockUser", &pb.UnblockUserRequest{UserId: botID}, &pb.UnblockUserResponse{})
		if status, r := botHTTP(t, token, "openDirect", open); status != http.StatusOK || !r.OK || !strings.Contains(string(r.Result), dm.Id) {
			t.Fatalf("openDirect: %d %+v", status, r)
		}
	})

	step("a bot that was away gets what it missed", func(t *testing.T) {
		pts := c.Pts()
		_ = c.Close()
		want := []string{"/echo r1 " + tag, "/echo r2 " + tag, "/echo r3 " + tag}
		for _, s := range want {
			adminWS.send(map[string]string{"op": "post", "channel_id": town, "content": s})
			adminWS.expect(10*time.Second, s)
		}
		c, err = gochat.Dial(ctx, gochat.Options{URL: baseURL, Token: token, Pts: pts})
		if err != nil {
			t.Fatal(err)
		}
		missed := postedBy(botID, func(s string) bool { return strings.HasPrefix(s, "/echo r") && strings.HasSuffix(s, tag) })
		for _, s := range want {
			if got := botNext(t, c, s, missed).GetMessagePosted().GetMessage().Content; got != s {
				t.Fatalf("got %q for %q", got, s)
			}
		}
		select {
		case u := <-c.Updates():
			if u.Event != nil && missed(u.Event) {
				t.Fatalf("a missed message came twice: %v", u.Event)
			}
		case <-time.After(time.Second):
		}
	})

	step("the HTTP Bot API", func(t *testing.T) {
		if status, r := botHTTP(t, token, "getMe", struct{}{}); status != http.StatusOK || !r.OK || !strings.Contains(string(r.Result), name) {
			t.Fatalf("getMe: %d %+v", status, r)
		}
		if status, r := botHTTP(t, token, "sendMessage", map[string]string{"channel_id": town, "content": "over http " + tag}); status != http.StatusOK || !r.OK {
			t.Fatalf("sendMessage: %d %+v", status, r)
		}
		adminWS.expect(10*time.Second, "over http "+tag)
		if status, _ := botHTTP(t, token, "gochat.v1.TeamService/CreateInvite", map[string]string{"team_id": teamID}); status == http.StatusOK {
			t.Fatal("a bot made a call it may not")
		}
		if status, _ := botHTTP(t, "", "getMe", struct{}{}); status != http.StatusUnauthorized {
			t.Fatalf("getMe without a token: %d", status)
		}

		// A poll waits for the update that comes after it.
		offset := c.Pts() + 1
		go func() {
			time.Sleep(time.Second)
			b, _ := json.Marshal(map[string]string{"op": "post", "channel_id": town, "content": "/ping http " + tag})
			_ = adminWS.conn.Write(context.Background(), websocket.MessageText, b)
		}()
		found := false
		for range 5 {
			status, r := botHTTP(t, token, "getUpdates", map[string]int64{"offset": offset, "timeout": 10})
			if status != http.StatusOK || !r.OK {
				t.Fatalf("getUpdates: %d %+v", status, r)
			}
			var res struct {
				Updates []struct {
					Pts int64 `json:"pts,string"`
				} `json:"updates"`
			}
			if err := json.Unmarshal(r.Result, &res); err != nil {
				t.Fatalf("getUpdates: %v %s", err, r.Result)
			}
			for _, u := range res.Updates {
				offset = max(offset, u.Pts+1)
			}
			if strings.Contains(string(r.Result), "/ping http "+tag) {
				found = true
				break
			}
		}
		if !found {
			t.Fatal("getUpdates never had the message")
		}
	})

	step("the Python example bot", func(t *testing.T) {
		python, err := exec.LookPath("python3")
		if err != nil {
			t.Skip("no python3")
		}
		pctx, stop := context.WithCancel(ctx)
		var out bytes.Buffer
		cmd := exec.CommandContext(pctx, python, "-u", "../../examples/dicebot/dicebot.py")
		cmd.Env = append(os.Environ(), "GOCHAT_URL="+baseURL, "GOCHAT_BOT_TOKEN="+token)
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			stop()
			_ = cmd.Wait()
			if t.Failed() {
				t.Logf("the bot's output:\n%s", out.String())
			}
		}()
		adminWS.send(map[string]string{"op": "post", "channel_id": town, "content": "/roll@" + name + " 20"})
		f := adminWS.expect(20*time.Second, "d20: ", `data-press="roll:20"`, `badge bot`)
		m := msgIDRe.FindStringSubmatch(f)
		if m == nil {
			t.Fatalf("no message id in %s", f)
		}
		adminWS.send(map[string]string{"op": "press", "channel_id": town, "message_id": m[1], "data": "roll:20"})
		adminWS.expect(10*time.Second, "toast", "Rolled again.")
	})

	step("resetting the token stops the bot", func(t *testing.T) {
		_, page := admin.hx("/settings/bots/"+botID+"/token", url.Values{})
		m := botTokenRe.FindStringSubmatch(page)
		if m == nil {
			t.Fatalf("the reset showed no token: %s", page)
		}
		deadline := time.After(20 * time.Second)
	drain:
		for {
			select {
			case _, ok := <-c.Updates():
				if !ok {
					break drain
				}
			case <-deadline:
				t.Fatal("the bot's socket survived the reset")
			}
		}
		if err := c.Err(); err == nil || !strings.Contains(err.Error(), "4001") {
			t.Fatalf("the bot stopped with %v", err)
		}
		if status, _ := botHTTP(t, token, "getMe", struct{}{}); status != http.StatusUnauthorized {
			t.Fatalf("the old token: %d", status)
		}
		if status, _ := botHTTP(t, m[1], "getMe", struct{}{}); status != http.StatusOK {
			t.Fatalf("the new token: %d", status)
		}
		token = m[1]
	})

	step("deleting the bot ends its token", func(t *testing.T) {
		if _, page := admin.hx("/settings/bots/"+botID+"/delete", url.Values{}); !strings.Contains(page, "was deleted") {
			t.Fatalf("delete: %s", page)
		}
		if status, _ := botHTTP(t, token, "getMe", struct{}{}); status != http.StatusUnauthorized {
			t.Fatalf("a deleted bot's token: %d", status)
		}
	})

	step("an incoming webhook posts to its channel", func(t *testing.T) {
		hooks := "/t/" + teamName + "/ch/" + town + "/hooks"
		var form bytes.Buffer
		mw := multipart.NewWriter(&form)
		_ = mw.WriteField("name", "CI "+tag)
		_ = mw.Close()
		_, page := admin.do(http.MethodPost, hooks, &form, mw.FormDataContentType(), true)
		um, im := hookURLRe.FindStringSubmatch(page), hookIDRe.FindStringSubmatch(page)
		if um == nil || im == nil {
			t.Fatalf("creating a webhook showed no URL: %s", page)
		}
		hook, hookID := um[1], im[1]
		if _, list := admin.do(http.MethodGet, hooks, nil, "", true); !strings.Contains(list, "CI "+tag) {
			t.Fatalf("the channel lists no webhook: %s", list)
		}

		res, r := postHook(t, hook, `{"text": "build `+tag+` passed", "username": "Deploys `+tag+`", "markup": {"rows": [{"buttons": [{"text": "Logs", "url": "https://ci.example.com/`+tag+`"}]}]}}`)
		if res.StatusCode != http.StatusOK || !r.OK {
			t.Fatalf("post: %d %+v", res.StatusCode, r)
		}
		adminWS.expect(10*time.Second, "build "+tag+" passed", "Deploys "+tag, `badge bot`, "https://ci.example.com/"+tag)

		if _, err := exec.LookPath("curl"); err == nil {
			cmd := exec.CommandContext(ctx, "sh", "-c", hookExample(t))
			cmd.Env = append(os.Environ(), "GOCHAT_HOOK_URL="+baseURL+"/hooks/"+hook)
			out, err := cmd.CombinedOutput()
			if err != nil || strings.TrimSpace(string(out)) != `{"ok":true}` {
				t.Fatalf("the guide's example: %v %s", err, out)
			}
			adminWS.expect(10*time.Second, "Build 1042 of main passed.", ">CI<", "https://ci.example.com/builds/1042")
		}

		if res, r := postHook(t, hook, `{"text": "retry?", "markup": {"rows": [{"buttons": [{"text": "Retry", "callback_data": "retry"}]}]}}`); res.StatusCode != http.StatusBadRequest || r.OK || r.ErrorCode != http.StatusBadRequest {
			t.Fatalf("a callback button: %d %+v", res.StatusCode, r)
		}
		// Empty posts are refused, and spend the hook's budget all the same.
		limited := false
		for range 30 {
			res, r := postHook(t, hook, `{"text": ""}`)
			if res.StatusCode == http.StatusTooManyRequests {
				if res.Header.Get("Retry-After") == "" || r.ErrorCode != http.StatusTooManyRequests {
					t.Fatalf("a refusal without Retry-After: %+v", r)
				}
				limited = true
				break
			}
			if res.StatusCode != http.StatusBadRequest {
				t.Fatalf("an empty post: %d %+v", res.StatusCode, r)
			}
		}
		if !limited {
			t.Fatal("the hook was never limited")
		}

		_, page = admin.hx(hooks+"/"+hookID+"/token", url.Values{})
		um = hookURLRe.FindStringSubmatch(page)
		if um == nil {
			t.Fatalf("the reset showed no URL: %s", page)
		}
		if res, _ := postHookPatiently(t, hook, `{"text": "old"}`); res.StatusCode != http.StatusNotFound {
			t.Fatalf("the old URL: %d", res.StatusCode)
		}
		hook = um[1]
		if res, r := postHook(t, hook, `{"text": "reset `+tag+`"}`); res.StatusCode != http.StatusOK || !r.OK {
			t.Fatalf("the new URL: %d %+v", res.StatusCode, r)
		}
		adminWS.expect(10*time.Second, "reset "+tag, "CI "+tag)

		if _, page := admin.hx(hooks+"/"+hookID+"/delete", url.Values{}); !strings.Contains(page, "was deleted") {
			t.Fatalf("delete: %s", page)
		}
		if res, _ := postHookPatiently(t, hook, `{"text": "deleted"}`); res.StatusCode != http.StatusNotFound {
			t.Fatalf("a deleted webhook: %d", res.StatusCode)
		}
	})
}

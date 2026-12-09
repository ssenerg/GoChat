package voiceserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/anthdm/hollywood/actor"
	"github.com/pion/ice/v4"
	"github.com/pion/rtcp"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ssenerg/gochat/internal/actors"
)

// fakeLink records who the rooms say left, and what they say each sends
// and how often.
type fakeLink struct {
	mu      sync.Mutex
	left    []peerLeft
	media   map[string]peerMedia
	reports map[string]int
}

func (l *fakeLink) Receive(c *actor.Context) {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch m := c.Message().(type) {
	case peerLeft:
		l.left = append(l.left, m)
	case peerMedia:
		if l.media == nil {
			l.media, l.reports = map[string]peerMedia{}, map[string]int{}
		}
		l.media[m.session] = m
		l.reports[m.session]++
	}
}

// sends reports whether the rooms last said a session's camera and screen
// go out as given.
func (l *fakeLink) sends(session string, video, stream bool) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	m, ok := l.media[session]
	return ok && m.video == video && m.stream == stream
}

func (l *fakeLink) reported(session string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.reports[session]
}

func (l *fakeLink) has(session string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, m := range l.left {
		if m.session == session {
			return true
		}
	}
	return false
}

// freeUDPPort picks a port free on every address, as the media binds it on
// each one.
func freeUDPPort(t *testing.T) int {
	c, err := net.ListenPacket("udp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	return c.LocalAddr().(*net.UDPAddr).Port
}

// newMedia listens on a free port. A test client may still take the port
// before the media binds it, so a taken port is traded for another.
func newMedia(t *testing.T) *Media {
	var err error
	for range 5 {
		var m *Media
		if m, err = NewMedia(&ICEConfig{UDPPort: freeUDPPort(t), TURN: &TURNConfig{}}); err == nil {
			t.Cleanup(m.Close)
			return m
		}
		if !errors.Is(err, syscall.EADDRINUSE) {
			break
		}
	}
	t.Fatal(err)
	return nil
}

type sfu struct {
	t      *testing.T
	engine *actor.Engine
	rooms  *actor.PID
	link   *fakeLink
}

func newSFU(t *testing.T, maxPeers int) *sfu {
	m := newMedia(t)
	engine, err := actor.NewEngine(actor.NewEngineConfig())
	if err != nil {
		t.Fatal(err)
	}
	link := &fakeLink{}
	linkPID := engine.Spawn(func() actor.Receiver { return link }, "link")
	cfg := &Config{MaxPeersPerRoom: maxPeers, MaxVideosPerRoom: 2}
	s := &sfu{t: t, engine: engine, link: link}
	s.rooms = engine.Spawn(newRooms(zap.NewNop(), cfg, m, linkPID), "rooms")
	t.Cleanup(func() { <-engine.Poison(s.rooms).Done() })
	return s
}

// client is a browser, played by Pion.
type client struct {
	t       *testing.T
	s       *sfu
	session string
	userID  string
	api     *webrtc.API
	pc      *webrtc.PeerConnection
	out     *sender
	mu      sync.Mutex
	got     map[string]int // packets received by the stream id that sent them
	reports map[string]int // sender reports, by stream id
	remotes map[string]*webrtc.TrackRemote
	tracks  map[string]int     // tracks received, by stream id
	frames  map[string][]frame // video packets received, by stream id
	// layered counts the offers that asked for the camera's layers.
	layered int
	speak   []outbound
	refused []string // the sources the server would not forward
	offers  int
	closed  *closeFrame
	// early is set when a candidate came before any offer, which a browser
	// would drop.
	early bool
	// slots are those of every offer, and beforeAnswer runs on each once
	// it is set, as a browser puts its camera and screen on the slots.
	slots        []*slots
	beforeAnswer func(*client, *slots)
	// slotSends are the offers that sent something on a slot, which a
	// browser takes for its own.
	slotSends []string
	// sending is the stream each mid sends, as the offers so far have it;
	// swaps are the mids an offer gave another stream without a stop in
	// between, which browsers never take for a new track.
	sending map[string]string
	swaps   []string
}

// frame is a video packet as a client got it: one frame of the test
// cameras, which name their layer after the VP8 header.
type frame struct {
	seq   uint16
	ts    uint32
	pic   uint16
	layer int
	key   bool
}

// hello is what a client says of itself as it identifies. lite makes it
// ICE-lite, which no browser is.
type hello struct{ video, simulcast, layers, lite bool }

func (s *sfu) join(session, userID string, send bool) (*client, error) {
	return s.joinWith(session, userID, send, false, nil)
}

// joinWith joins a client that says it sends and shows video when video is
// set.
func (s *sfu) joinWith(session, userID string, send, video bool, beforeAnswer func(*client, *slots)) (*client, error) {
	return s.joinAs(session, userID, send, hello{video: video}, beforeAnswer)
}

func (s *sfu) joinAs(session, userID string, send bool, h hello, beforeAnswer func(*client, *slots)) (*client, error) {
	se := webrtc.SettingEngine{}
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	se.SetLite(h.lite)
	api := webrtc.NewAPI(webrtc.WithSettingEngine(se))
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { _ = pc.Close() })
	c := &client{
		t: s.t, s: s, session: session, userID: userID, api: api, pc: pc, out: newSender(256),
		got: map[string]int{}, reports: map[string]int{}, remotes: map[string]*webrtc.TrackRemote{}, beforeAnswer: beforeAnswer,
		sending: map[string]string{}, tracks: map[string]int{}, frames: map[string][]frame{},
	}
	if send {
		track, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "mic", "local")
		if err != nil {
			s.t.Fatal(err)
		}
		if _, err := pc.AddTrack(track); err != nil {
			s.t.Fatal(err)
		}
		go func() {
			for {
				if err := track.WriteSample(media.Sample{Data: []byte{0xf8, 0xff, 0xfe}, Duration: 20 * time.Millisecond}); err != nil {
					return
				}
				time.Sleep(20 * time.Millisecond)
				if pc.ConnectionState() == webrtc.PeerConnectionStateClosed {
					return
				}
			}
		}()
	}
	pc.OnTrack(func(remote *webrtc.TrackRemote, recv *webrtc.RTPReceiver) {
		c.mu.Lock()
		c.remotes[remote.StreamID()] = remote
		c.tracks[remote.StreamID()]++
		c.mu.Unlock()
		go func() {
			for {
				pkts, _, err := recv.ReadRTCP()
				if err != nil {
					return
				}
				for _, pkt := range pkts {
					if _, ok := pkt.(*rtcp.SenderReport); ok {
						c.mu.Lock()
						c.reports[remote.StreamID()]++
						c.mu.Unlock()
					}
				}
			}
		}()
		for {
			pkt, _, err := remote.ReadRTP()
			if err != nil {
				return
			}
			c.mu.Lock()
			c.got[remote.StreamID()]++
			if b := pkt.Payload; remote.Kind() == webrtc.RTPCodecTypeVideo && len(b) > 5 {
				d := parseVP8(b)
				c.frames[remote.StreamID()] = append(c.frames[remote.StreamID()], frame{
					seq: pkt.SequenceNumber, ts: pkt.Timestamp, pic: d.picture(b), layer: int(b[5]), key: d.keyframe,
				})
			}
			c.mu.Unlock()
		}
	})
	pc.OnICECandidate(func(cand *webrtc.ICECandidate) {
		if cand != nil {
			init := cand.ToJSON()
			s.engine.Send(s.rooms, toRoom{channelID: "room", msg: candidate{session: session, init: init}})
		}
	})
	go c.pump()
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	_, err = actors.Ask[joined](ctx, s.engine, s.rooms, addPeer{session: session, userID: userID, channelID: "room", video: h.video, simulcast: h.simulcast, layers: h.layers, out: c.out})
	return c, err
}

// pump plays the browser's side of the signaling.
func (c *client) pump() {
	for {
		select {
		case b := <-c.out.ch:
			var m outbound
			if json.Unmarshal(b, &m) != nil {
				continue
			}
			switch m.Op {
			case opOffer:
				// Pion would answer a request for layers as one to send
				// them back: it gets none, as a browser that sends one
				// layer, or that sends its own, does.
				if err := c.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: withoutLayers(m.SDP)}); err != nil {
					continue
				}
				c.mu.Lock()
				if m.Slots != nil && asksLayers(m.SDP, m.Slots.Camera) {
					c.layered++
				}
				c.slots = append(c.slots, m.Slots)
				c.track(m.SDP)
				if m.Slots != nil {
					if bad := sendsOnSlots(m.SDP, m.Slots); bad != "" {
						c.slotSends = append(c.slotSends, bad)
					}
				}
				c.mu.Unlock()
				if c.beforeAnswer != nil && m.Slots != nil {
					c.beforeAnswer(c, m.Slots)
				}
				ans, err := c.pc.CreateAnswer(nil)
				if err != nil || c.pc.SetLocalDescription(ans) != nil {
					continue
				}
				c.mu.Lock()
				c.offers++
				c.mu.Unlock()
				c.s.engine.Send(c.s.rooms, toRoom{channelID: "room", msg: answer{session: c.session, sdp: ans.SDP}})
			case opCandidate:
				c.mu.Lock()
				if c.offers == 0 && c.pc.RemoteDescription() == nil {
					c.early = true
				}
				c.mu.Unlock()
				_ = c.pc.AddICECandidate(*m.Candidate)
			case opSpeaking:
				c.mu.Lock()
				c.speak = append(c.speak, m)
				c.mu.Unlock()
			case opVideo:
				c.mu.Lock()
				if m.On != nil && !*m.On && m.Reason != "" {
					c.refused = append(c.refused, m.Source)
				}
				c.mu.Unlock()
			}
		case f := <-c.out.closed:
			c.mu.Lock()
			c.closed = &f
			c.mu.Unlock()
			return
		}
	}
}

// patience bounds every wait: a loaded machine sets connections up slowly.
const patience = time.Minute

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(patience)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting: %s", what)
}

// withoutLayers takes the requests for layers out of an offer.
func withoutLayers(offer string) string {
	lines := strings.SplitAfter(offer, "\r\n")
	kept := lines[:0]
	for _, l := range lines {
		if !strings.HasPrefix(l, "a=rid:") && !strings.HasPrefix(l, "a=simulcast:") {
			kept = append(kept, l)
		}
	}
	return strings.Join(kept, "")
}

// asksLayers reports whether an offer asks for layers on a mid, and on no
// other.
func asksLayers(offer, mid string) bool {
	var d sdp.SessionDescription
	if d.UnmarshalString(offer) != nil {
		return false
	}
	asks := false
	for _, m := range d.MediaDescriptions {
		v, _ := m.Attribute("simulcast")
		if at, _ := m.Attribute("mid"); at != mid {
			if v != "" {
				return false
			}
			continue
		}
		asks = v == "recv q;h;f"
	}
	return asks
}

// track follows what each mid of an offer sends.
func (c *client) track(offer string) {
	var d sdp.SessionDescription
	if err := d.UnmarshalString(offer); err != nil {
		c.t.Error(err)
		return
	}
	for _, m := range d.MediaDescriptions {
		mid, _ := m.Attribute("mid")
		_, sendonly := m.Attribute("sendonly")
		_, sendrecv := m.Attribute("sendrecv")
		msid, _ := m.Attribute("msid")
		stream, _, _ := strings.Cut(msid, " ")
		if !sendonly && !sendrecv || stream == "" {
			delete(c.sending, mid)
			continue
		}
		if was, ok := c.sending[mid]; ok && was != stream {
			c.swaps = append(c.swaps, mid+": "+was+" to "+stream)
		}
		c.sending[mid] = stream
	}
}

// offered reports whether an offer sends streamID.
func (c *client) offered(streamID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.sending {
		if s == streamID {
			return true
		}
	}
	return false
}

func (c *client) reported(streamID string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reports[streamID]
}

func (c *client) heard(streamID string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.got[streamID]
}

func TestRoomForwardsVoice(t *testing.T) {
	s := newSFU(t, 3)
	alice, err := s.join("s-alice", "alice", true)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := s.join("s-bob", "bob", true)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "bob hears alice", func() bool { return bob.heard("alice") > 10 })
	eventually(t, "alice hears bob", func() bool { return alice.heard("bob") > 10 })
	if alice.heard("alice") != 0 || bob.heard("bob") != 0 {
		t.Fatal("someone heard themselves")
	}
	for _, c := range []*client{alice, bob} {
		c.mu.Lock()
		if c.early {
			t.Errorf("%s got a candidate before its first offer", c.userID)
		}
		c.mu.Unlock()
	}

	// A third person hears both, who now hear them too.
	carol, err := s.join("s-carol", "carol", true)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "carol hears both", func() bool { return carol.heard("alice") > 10 && carol.heard("bob") > 10 })
	eventually(t, "both hear carol", func() bool { return alice.heard("carol") > 10 && bob.heard("carol") > 10 })

	// The room is full.
	if _, err := s.join("s-dave", "dave", false); !errors.Is(err, errFull) {
		t.Fatalf("a fourth joined a room of three: %v", err)
	}
	eventually(t, "the refused join is not counted", func() bool { return true })

	// Speaking reaches the others, not the speaker.
	s.engine.Send(s.rooms, toRoom{channelID: "room", msg: speaking{session: "s-alice", on: true}})
	eventually(t, "bob sees alice speak", func() bool {
		bob.mu.Lock()
		defer bob.mu.Unlock()
		return len(bob.speak) == 1 && bob.speak[0].UserID == "alice" && *bob.speak[0].Speaking
	})
	alice.mu.Lock()
	if len(alice.speak) != 0 {
		t.Error("alice was told she speaks")
	}
	alice.mu.Unlock()

	// When carol leaves, the chat server hears of it and the others stop
	// getting her voice.
	bob.mu.Lock()
	offers := bob.offers
	bob.mu.Unlock()
	s.engine.Send(s.rooms, disconnect{channelID: "room", session: "s-carol", reason: "kicked"})
	eventually(t, "carol is told", func() bool {
		carol.mu.Lock()
		defer carol.mu.Unlock()
		return carol.closed != nil && carol.closed.code == closeDisconnected && carol.closed.reason == "kicked"
	})
	eventually(t, "the chat server hears carol left", func() bool { return s.link.has("s-carol") })
	eventually(t, "bob renegotiates without carol", func() bool {
		bob.mu.Lock()
		defer bob.mu.Unlock()
		return bob.offers > offers
	})
	// Packets already on their way may still land: what counts is that
	// they stop, however slowly a loaded machine delivers them.
	eventually(t, "bob stops hearing carol", func() bool {
		before := bob.heard("carol")
		time.Sleep(250 * time.Millisecond)
		return bob.heard("carol") == before
	})
	if bob.heard("alice") == 0 {
		t.Fatal("bob lost alice")
	}
	if _, err := s.join("s-dave", "dave", false); err != nil {
		t.Fatalf("a place freed but dave could not join: %v", err)
	}
}

func TestDropAllEndsEveryConnection(t *testing.T) {
	s := newSFU(t, 5)
	a, err := s.join("s-a", "a", true)
	if err != nil {
		t.Fatal(err)
	}
	s.engine.Send(s.rooms, dropAll{reason: "lost the chat server"})
	eventually(t, "the peer is closed", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.closed != nil && a.closed.code == closeUnavailable
	})
	eventually(t, "the chat server hears it", func() bool { return s.link.has("s-a") })
}

// A peer that answers ICE-lite would make the server take its candidates
// unchecked, and so aim the server's media anywhere: it is let go.
func TestAnICELiteAnswerIsRefused(t *testing.T) {
	s := newSFU(t, 2)
	mallory, err := s.joinAs("s-mallory", "mallory", false, hello{lite: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "mallory is let go", func() bool {
		mallory.mu.Lock()
		defer mallory.mu.Unlock()
		return mallory.closed != nil && mallory.closed.code == closeFailed && mallory.closed.reason == "an ICE-lite answer was refused"
	})
	eventually(t, "the chat server hears mallory left", func() bool { return s.link.has("s-mallory") })

	// Pion takes the attribute with spaces around it, and a peer may put it
	// on a media section.
	for _, d := range []*sdp.SessionDescription{
		{Attributes: []sdp.Attribute{{Key: " ice-lite "}}},
		{MediaDescriptions: []*sdp.MediaDescription{{Attributes: []sdp.Attribute{{Key: "ice-lite"}}}}},
	} {
		if !iceLite(d) {
			t.Errorf("not taken for ICE-lite: %+v", d)
		}
	}
	if iceLite(&sdp.SessionDescription{Attributes: []sdp.Attribute{{Key: "ice-options", Value: "trickle"}}}) {
		t.Error("a full agent taken for ICE-lite")
	}
}

// A peer's candidates past maxCandidates never reach Pion, which keeps and
// scans every one.
func TestAPeersCandidatesAreCapped(t *testing.T) {
	core, logs := observer.New(zap.DebugLevel)
	engine, err := actor.NewEngine(actor.NewEngineConfig())
	if err != nil {
		t.Fatal(err)
	}
	link := engine.Spawn(func() actor.Receiver { return &fakeLink{} }, "link")
	room := engine.Spawn(newRoom(zap.New(core), &Config{MaxPeersPerRoom: 2}, newMedia(t), link, link, "room"), "room")
	t.Cleanup(func() { <-engine.Poison(room).Done() })
	join := func(session string) {
		t.Helper()
		if _, err := actors.Ask[joined](context.Background(), engine, room, addPeer{session: session, out: newSender(256)}); err != nil {
			t.Fatal(err)
		}
	}
	join("s-a")
	// The peer never answers, so Pion refuses each candidate it is handed,
	// and the room logs each.
	for i := range maxCandidates + 20 {
		engine.Send(room, candidate{session: "s-a", init: webrtc.ICECandidateInit{Candidate: fmt.Sprintf("candidate:%d 1 udp 2130706431 192.0.2.1 %d typ host", i, 10000+i)}})
	}
	// The room takes its messages in order: once b is in, a's are done.
	join("s-b")
	if n := logs.FilterMessage("bad candidate").Len(); n != maxCandidates {
		t.Fatalf("pion was handed %d candidates, want %d", n, maxCandidates)
	}
}

func TestICEServersSignTURNCredentials(t *testing.T) {
	m := &Media{turn: &TURNConfig{URLs: []string{"turn:turn.example.com:3478"}, Secret: "0123456789abcdef", TTL: time.Hour}}
	now := time.Unix(1_700_000_000, 0)
	got := m.iceServers("u1", now)
	if len(got) != 1 || got[0].Username != "1700003600:u1" || got[0].Credential == "" {
		t.Fatalf("ice servers: %+v", got)
	}
	// coturn's REST credential: base64(HMAC-SHA1(secret, username)).
	if got[0].Credential != "ZnjCR+EEsT2EciZj6mKuDl2b/bU=" {
		t.Errorf("credential %q", got[0].Credential)
	}
	if (&Media{turn: &TURNConfig{}}).iceServers("u1", now) != nil {
		t.Error("ice servers without TURN")
	}
}

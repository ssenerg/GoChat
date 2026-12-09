package web

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
	"storj.io/drpc/drpcmux"

	pb "github.com/ssenerg/gochat/api/protobuf/gen/gochat/v1"
	"github.com/ssenerg/gochat/internal/core/ids"
	"github.com/ssenerg/gochat/internal/web/render"
)

func TestDownloadsAreBoundedPerAddress(t *testing.T) {
	h := &Handler{logger: zap.NewNop(), downloads: newIPSlots(maxDownloads)}
	for range maxDownloads {
		if !h.downloads.take("10.0.0.1") {
			t.Fatal("refused a download under the bound")
		}
	}
	r := httptest.NewRequest(http.MethodGet, "/api/v2/files/x", nil)
	r.SetPathValue("id", ids.New().String())
	r.Header.Set("Authorization", "Bearer "+strings.Repeat("A", 43))
	r.RemoteAddr = "10.0.0.1:5000"
	w := httptest.NewRecorder()
	h.apiDownload(w, r)
	if w.Code != http.StatusTooManyRequests || h.downloads.m["10.0.0.1"] != maxDownloads {
		t.Fatalf("one download too many: %d, %d held", w.Code, h.downloads.m["10.0.0.1"])
	}
}

// endlessFile streams a file without end, and says when its stream ends.
type endlessFile struct {
	pb.DRPCFileServiceUnimplementedServer
	ended chan struct{}
}

func (f *endlessFile) Download(_ *pb.DownloadRequest, stream pb.DRPCFileService_DownloadStream) error {
	defer close(f.ended)
	if err := stream.Send(&pb.DownloadResponse{Part: &pb.DownloadResponse_Header{Header: &pb.Attachment{Name: "big.bin", Size: 1 << 40}}}); err != nil {
		return err
	}
	chunk := &pb.DownloadResponse{Part: &pb.DownloadResponse_Chunk{Chunk: make([]byte, chunkSize)}}
	for {
		if err := stream.Send(chunk); err != nil {
			return err
		}
	}
}

func TestAStalledDownloadLetsGoOfTheServer(t *testing.T) {
	f := &endlessFile{ended: make(chan struct{})}
	b := newGateway(t, func(mux *drpcmux.Mux) error { return pb.DRPCRegisterFileService(mux, f) })
	srv := httptest.NewServer(b.h)
	defer srv.Close()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	// The client asks for the file and never reads it.
	if _, err := fmt.Fprintf(conn, "GET /api/v2/files/%s HTTP/1.1\r\nHost: chat\r\nAuthorization: Bearer %s\r\n\r\n", ids.New(), strings.Repeat("A", 43)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.ended:
	case <-time.After(5 * time.Second):
		t.Fatal("a download nobody reads still holds its server stream")
	}
}

func TestATrickledUploadIsDropped(t *testing.T) {
	read := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := &idleBody{ReadCloser: r.Body, rc: http.NewResponseController(w), idle: 200 * time.Millisecond, end: time.Now().Add(time.Minute)}
		_, err := io.Copy(io.Discard, body)
		read <- err
	}))
	defer srv.Close()
	send := func(trickle bool) error {
		conn, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		size := 4 * minTransferBytes
		if _, err := fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: chat\r\nContent-Length: %d\r\n\r\n", size); err != nil {
			t.Fatal(err)
		}
		if !trickle {
			_, _ = conn.Write(make([]byte, size))
		}
		// A byte every 50ms never stalls for the idle timeout, but brings
		// far less than minTransferBytes in one.
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		timeout := time.After(5 * time.Second)
		for {
			select {
			case err := <-read:
				return err
			case <-tick.C:
				_, _ = conn.Write([]byte{0})
			case <-timeout:
				t.Fatal("the upload neither ended nor was dropped")
			}
		}
	}
	if err := send(false); err != nil {
		t.Fatalf("a whole upload failed: %v", err)
	}
	if err := send(true); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("a trickle ended with %v", err)
	}
}

func TestParseRange(t *testing.T) {
	cases := map[string]*pb.ByteRange{
		"bytes=0-1":                   {First: 0, Last: 1},
		"bytes=10-":                   {First: 10, Last: -1},
		"bytes=-500":                  {Suffix: 500},
		"bytes= 3-4":                  {First: 3, Last: 4},
		"":                            nil,
		"bytes=-0":                    nil,
		"bytes=5-4":                   nil,
		"bytes=+5-":                   nil,
		"bytes=0-1,4-5":               nil,
		"items=0-1":                   nil,
		"bytes=x-1":                   nil,
		"bytes=99999999999999999999-": nil,
	}
	for h, want := range cases {
		if got := parseRange(h); !proto.Equal(got, want) {
			t.Errorf("parseRange(%q) = %v, want %v", h, got, want)
		}
	}
}

func TestPolicyAllowsWebAssemblyOnly(t *testing.T) {
	r, err := render.New(16)
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(zap.NewNop(), &Config{PublicURL: "https://chat.example.com", RateLimit: &RateLimitConfig{}}, nil, r, nil, nil)
	if !strings.Contains(h.csp, "script-src 'self' 'wasm-unsafe-eval';") || strings.Contains(h.csp, "'unsafe-eval'") || strings.Contains(h.csp, "'unsafe-inline'") {
		t.Fatalf("policy: %s", h.csp)
	}
}

func TestSourcesDropRepeats(t *testing.T) {
	got := sources([]string{"'self'", "wss://chat.example.com", "wss://Chat.example.com/", "wss://voice.example.com"})
	if want := []string{"'self'", "wss://chat.example.com", "wss://voice.example.com"}; !slices.Equal(got, want) {
		t.Fatalf("sources: %v", got)
	}
}

package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"github.com/webr0m/streamwebrom/internal/config"
	"github.com/webr0m/streamwebrom/internal/record"
	"github.com/webr0m/streamwebrom/internal/server"
	"github.com/webr0m/streamwebrom/internal/sfu"
	"github.com/webr0m/streamwebrom/internal/studio"
	"github.com/webr0m/streamwebrom/web"
)

type env struct {
	ts   *httptest.Server
	hub  *studio.Hub
	dir  string
	logs *bytes.Buffer
}

func newEnv(t *testing.T) *env {
	t.Helper()
	return newEnvWith(t, nil)
}

// newEnvWith lets a test adjust the configuration and the hub before the
// server starts: the optional create-token and the probe quota are both
// decisions made before New.
func newEnvWith(t *testing.T, mutate func(*config.Config, *studio.Options)) *env {
	t.Helper()
	logs := &bytes.Buffer{}
	log := slog.New(slog.NewTextHandler(logs, nil))
	eng, err := sfu.NewEngine(sfu.Options{Logger: log, GatherTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	cfg := config.Default()
	cfg.STUN = nil
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	opts := studio.Options{StoreDir: filepath.Join(dir, "rooms"), Engine: eng, Recorder: record.New(dir, "ffmpeg", nil), FFmpeg: "ffmpeg",
		MaxRooms: 10, MaxPeers: 8, MaxMsgBytes: 1 << 20, MsgRate: 100, MsgBurst: 100, RoomTTL: time.Minute,
		CheckOrigin: server.CheckOrigin(cfg), Logger: log}
	if mutate != nil {
		mutate(&cfg, &opts)
	}
	opts.CheckOrigin = server.CheckOrigin(cfg)
	hub := studio.NewHub(ctx, opts)
	ts := httptest.NewServer(server.New(cfg, hub, web.Files, log).Handler())
	t.Cleanup(ts.Close)
	return &env{ts: ts, hub: hub, dir: dir, logs: logs}
}

func (e *env) createRoom(t *testing.T, body string) studio.Keys {
	t.Helper()
	res, err := http.Post(e.ts.URL+"/api/rooms", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 201 {
		b, _ := io.ReadAll(res.Body)
		t.Fatalf("create room: %d %s", res.StatusCode, b)
	}
	var k studio.Keys
	if err := json.NewDecoder(res.Body).Decode(&k); err != nil {
		t.Fatal(err)
	}
	return k
}

type wsClient struct {
	t *testing.T
	c *websocket.Conn
}

func (e *env) dial(t *testing.T) *wsClient {
	t.Helper()
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(e.ts.URL, "http")+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return &wsClient{t: t, c: c}
}

func (w *wsClient) send(m map[string]any) {
	w.t.Helper()
	if err := w.c.WriteJSON(m); err != nil {
		w.t.Fatal(err)
	}
}

// expect reads until a message of type typ arrives.
func (w *wsClient) expect(typ string) studio.Msg {
	w.t.Helper()
	return w.expectAny(w.t, typ)
}

// expectAny reads until a message of one of the given types arrives.
func (w *wsClient) expectAny(t *testing.T, types ...string) studio.Msg {
	t.Helper()
	_ = w.c.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		var m studio.Msg
		if err := w.c.ReadJSON(&m); err != nil {
			t.Fatalf("waiting for %q: %v", types, err)
		}
		for _, typ := range types {
			if m.Type == typ {
				return m
			}
		}
	}
}

func TestPagesAndHeaders(t *testing.T) {
	e := newEnv(t)
	for _, p := range []string{"/", "/studio", "/guest", "/view", "/js/rtc.js", "/css/app.css", "/api/health", "/api/config"} {
		res, err := http.Get(e.ts.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 200 {
			t.Errorf("%s: status %d", p, res.StatusCode)
		}
		if res.Header.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(res.Header.Get("Content-Security-Policy"), "frame-ancestors") {
			t.Errorf("%s: missing security headers", p)
		}
	}
	// Background effects: vendored MediaPipe must be served with the right
	// types, and the CSP must allow WebAssembly (but still no eval/inline).
	for p, ct := range map[string]string{"/js/effects.js": "javascript", "/js/ticker.js": "javascript", "/vendor/mediapipe/vision_bundle.mjs": "javascript", "/vendor/mediapipe/vision_wasm_internal.wasm": "application/wasm", "/vendor/mediapipe/selfie_segmenter.tflite": ""} {
		res, err := http.Get(e.ts.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 200 || !strings.Contains(res.Header.Get("Content-Type"), ct) {
			t.Errorf("%s: status %d type %q", p, res.StatusCode, res.Header.Get("Content-Type"))
		}
		csp := res.Header.Get("Content-Security-Policy")
		if !strings.Contains(csp, "'wasm-unsafe-eval'") || strings.Contains(csp, "'unsafe-eval'") || strings.Contains(csp, "script-src 'self' 'unsafe-inline'") {
			t.Errorf("%s: unexpected CSP %q", p, csp)
		}
	}
	res, _ := http.Get(e.ts.URL + "/api/admin/stats")
	if res.StatusCode != 401 {
		t.Errorf("admin without token should be 401, got %d", res.StatusCode)
	}
}

func TestProviderChangeReconnectsAuthenticatedPeers(t *testing.T) {
	e := newEnv(t)
	k := e.createRoom(t, `{"room":"relay-refresh","lobby":false}`)
	host := e.dial(t)
	host.send(map[string]any{"type": "join", "room": k.Room, "role": "host", "key": k.HostKey})
	host.expect("welcome")
	guest := e.dial(t)
	guest.send(map[string]any{"type": "join", "room": k.Room, "role": "guest", "name": "mobile"})
	welcome := guest.expect("welcome")
	e.hub.RefreshRoutes()
	for _, peer := range []*wsClient{host, guest} {
		_ = peer.c.SetReadDeadline(time.Now().Add(time.Second))
		for {
			if _, _, err := peer.c.ReadMessage(); err != nil {
				break
			}
		}
	}
	resumed := e.dial(t)
	resumed.send(map[string]any{"type": "join", "room": k.Room, "role": "guest", "name": "mobile", "rejoin": welcome.Rejoin})
	if resumed.expect("welcome").Role != studio.RoleGuest {
		t.Fatal("route change lost admission")
	}
}

func TestRoomValidation(t *testing.T) {
	e := newEnv(t)
	for _, bad := range []string{`{"room":"A B"}`, `{"room":"../etc"}`, `{"room":"x"}`} {
		res, _ := http.Post(e.ts.URL+"/api/rooms", "application/json", strings.NewReader(bad))
		if res.StatusCode == 201 {
			t.Errorf("room %s should be rejected", bad)
		}
	}
	k := e.createRoom(t, `{"room":"show-1","password":"secret"}`)
	if k.HostKey == "" || k.ViewKey == "" || k.PushKey == "" {
		t.Fatal("missing keys")
	}
	res, _ := http.Post(e.ts.URL+"/api/rooms", "application/json", strings.NewReader(`{"room":"show-1"}`))
	if res.StatusCode != 409 {
		t.Errorf("duplicate room should be 409, got %d", res.StatusCode)
	}
}

func TestSignallingRolesChatAndState(t *testing.T) {
	e := newEnv(t)
	k := e.createRoom(t, `{"room":"talk","password":"pw"}`)

	host := e.dial(t)
	host.send(map[string]any{"type": "join", "room": "talk", "role": "host", "key": "wrong"})
	if m := host.expect("error"); !strings.Contains(m.Error, "host key") {
		t.Fatalf("bad host key accepted: %+v", m)
	}
	host.send(map[string]any{"type": "join", "room": "talk", "role": "host", "key": k.HostKey, "name": "Rodrigo"})
	w := host.expect("welcome")
	if w.Role != studio.RoleHost || w.Keys == nil || w.Keys.ViewKey != k.ViewKey {
		t.Fatalf("unexpected welcome %+v", w)
	}

	guest := e.dial(t)
	guest.send(map[string]any{"type": "join", "room": "talk", "name": "<b>Ana</b>", "password": "nope"})
	guest.expect("error")
	guest.send(map[string]any{"type": "join", "room": "talk", "name": "<b>Ana</b>", "password": "pw"})
	gw := guest.expect("welcome")
	if gw.Keys != nil {
		t.Fatal("guest must not receive room keys")
	}
	pj := host.expect("peer-joined")
	if strings.ContainsAny(pj.Peer.Name, "<>") {
		t.Fatalf("name not sanitised: %q", pj.Peer.Name)
	}

	// guests cannot control the show
	guest.send(map[string]any{"type": "state", "value": map[string]any{"layout": "solo"}})
	if m := guest.expect("error"); !strings.Contains(m.Error, "host") {
		t.Fatalf("expected host-only error, got %+v", m)
	}
	guest.send(map[string]any{"type": "kick", "target": w.PeerID})
	guest.expect("error")

	// chat reaches everyone
	guest.send(map[string]any{"type": "chat", "text": "hola!"})
	if c := host.expect("chat"); c.Comment.Text != "hola!" || c.Comment.From == "" {
		t.Fatalf("chat %+v", c)
	}

	// host state changes are validated and broadcast
	host.send(map[string]any{"type": "state", "value": map[string]any{"layout": "nope"}})
	host.expect("error")
	host.send(map[string]any{"type": "state", "value": map[string]any{"brand": map[string]any{"color": "red; background:url(x)"}}})
	host.expect("error")
	host.send(map[string]any{"type": "state", "value": map[string]any{"layout": "pip", "banner": map[string]any{"id": "b1", "text": "En vivo", "ticker": true}}})
	st := guest.expect("state")
	if st.State.Layout != "pip" || st.State.Banner == nil || st.State.Banner.Text != "En vivo" {
		t.Fatalf("state not broadcast: %+v", st.State)
	}

	// viewer with view key, invisible to others
	view := e.dial(t)
	view.send(map[string]any{"type": "join", "room": "talk", "role": "viewer", "key": k.ViewKey})
	view.expect("welcome")

	// kick
	host.send(map[string]any{"type": "kick", "target": gw.PeerID})
	guest.expect("kicked")
}

func TestLobby(t *testing.T) {
	e := newEnv(t)
	k := e.createRoom(t, `{"room":"lobby-room","lobby":true}`)
	host := e.dial(t)
	host.send(map[string]any{"type": "join", "room": "lobby-room", "role": "host", "key": k.HostKey})
	host.expect("welcome")
	g := e.dial(t)
	g.send(map[string]any{"type": "join", "room": "lobby-room", "name": "Pepe"})
	g.expect("waiting")
	knock := host.expect("knock")
	g.send(map[string]any{"type": "chat", "text": "let me in"})
	g.expect("error")
	host.send(map[string]any{"type": "admit", "target": knock.PeerID})
	g.expect("welcome")
}

// pionClient publishes a fake VP8 track via WHIP and returns the track.
func whipPublish(t *testing.T, url, token string) (*webrtc.PeerConnection, *webrtc.TrackLocalStaticRTP) {
	t.Helper()
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	track, _ := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "video", "obs")
	if _, err := pc.AddTransceiverFromTrack(track, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly}); err != nil {
		t.Fatal(err)
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	<-webrtc.GatheringCompletePromise(pc)
	req, err := http.NewRequest("POST", url, strings.NewReader(pc.LocalDescription().SDP))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/sdp")
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != 201 {
		t.Fatalf("whip: %d %s", res.StatusCode, body)
	}
	if res.Header.Get("Location") == "" {
		t.Fatal("whip: missing Location header")
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: string(body)}); err != nil {
		t.Fatal(err)
	}
	return pc, track
}

func pump(ctx context.Context, track *webrtc.TrackLocalStaticRTP) {
	seq := uint16(0)
	ts := uint32(0)
	// Minimal VP8 keyframe-looking payload; the SFU never decodes it.
	payload := append([]byte{0x10, 0x00, 0x00, 0x9d, 0x01, 0x2a}, bytes.Repeat([]byte{0xAB}, 400)...)
	t := time.NewTicker(10 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			seq++
			ts += 3000
			_ = track.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, Marker: true, SequenceNumber: seq, Timestamp: ts, PayloadType: 96}, Payload: payload})
		}
	}
}

func TestWHIPtoWHEPandRecording(t *testing.T) {
	e := newEnv(t)
	k := e.createRoom(t, `{"room":"obs-room"}`)

	// wrong token rejected
	req, _ := http.NewRequest("POST", e.ts.URL+"/whip/obs-room/cam", strings.NewReader("v=0"))
	req.Header.Set("Content-Type", "application/sdp")
	req.Header.Set("Authorization", "Bearer "+k.ViewKey)
	if res, _ := http.DefaultClient.Do(req); res.StatusCode != 401 {
		t.Fatalf("view key must not allow WHIP publish, got %d", res.StatusCode)
	}

	_, track := whipPublish(t, e.ts.URL+"/whip/obs-room/cam", k.PushKey)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go pump(ctx, track)

	// WHEP viewer
	sub, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	got := make(chan int, 1)
	sub.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		n := 0
		buf := make([]byte, 1500)
		for {
			if _, _, err := tr.Read(buf); err != nil {
				return
			}
			n++
			if n == 20 {
				got <- n
			}
		}
	})
	_, _ = sub.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
	offer, _ := sub.CreateOffer(nil)
	_ = sub.SetLocalDescription(offer)
	<-webrtc.GatheringCompletePromise(sub)
	r2, _ := http.NewRequest("POST", e.ts.URL+"/whep/obs-room/cam", strings.NewReader(sub.LocalDescription().SDP))
	r2.Header.Set("Content-Type", "application/sdp")
	r2.Header.Set("Authorization", "Bearer "+k.ViewKey)
	res, err := http.DefaultClient.Do(r2)
	if err != nil {
		t.Fatal(err)
	}
	ans, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 201 {
		t.Fatalf("whep: %d %s", res.StatusCode, ans)
	}
	if err := sub.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: string(ans)}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-got:
	case <-time.After(10 * time.Second):
		t.Fatal("WHEP viewer received no media")
	}

	// host records the WHIP stream through the signalling channel
	host := e.dial(t)
	host.send(map[string]any{"type": "join", "room": "obs-room", "role": "host", "key": k.HostKey})
	host.expect("welcome")
	host.send(map[string]any{"type": "record", "action": "start", "stream": "cam"})
	if st := host.expect("state"); len(st.State.Recording) != 1 {
		t.Fatalf("recording not active: %+v", st.State.Recording)
	}
	time.Sleep(500 * time.Millisecond)
	host.send(map[string]any{"type": "record", "action": "stop", "stream": "cam"})
	host.expect("state")
	files, _ := filepath.Glob(filepath.Join(e.dir, "recordings", "obs-room", "cam-*-video.ivf"))
	if len(files) != 1 {
		t.Fatalf("expected one ivf file, got %v", files)
	}
	if fi, _ := os.Stat(files[0]); fi.Size() < 1000 {
		t.Fatalf("recording too small: %d bytes", fi.Size())
	}

	// DELETE ends the WHEP session
	loc := res.Header.Get("Location")
	dr, _ := http.NewRequest("DELETE", e.ts.URL+loc, nil)
	dr.Header.Set("Authorization", "Bearer "+k.ViewKey)
	if res, _ := http.DefaultClient.Do(dr); res.StatusCode != 200 {
		t.Fatalf("delete session: %d", res.StatusCode)
	}
}

// whipPublishTracks publishes via WHIP with one m-line per track; the caller
// keeps the connection to switch a track on later.
func whipPublishTracks(t *testing.T, url, token string, tracks ...webrtc.TrackLocal) *webrtc.PeerConnection {
	t.Helper()
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	for _, tr := range tracks {
		if _, err := pc.AddTransceiverFromTrack(tr, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly}); err != nil {
			t.Fatal(err)
		}
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	<-webrtc.GatheringCompletePromise(pc)
	req, err := http.NewRequest("POST", url, strings.NewReader(pc.LocalDescription().SDP))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/sdp")
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != 201 {
		t.Fatalf("whip: %d %s", res.StatusCode, body)
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: string(body)}); err != nil {
		t.Fatal(err)
	}
	return pc
}

// A camera switched on in the middle of a recording is captured too: the
// track comes up long after the recorder took its snapshot of the stream.
func TestLateTrackIsRecorded(t *testing.T) {
	ff, err := exec.LookPath("ffmpeg")
	if err != nil || testing.Short() {
		t.Skip("ffmpeg not available")
	}
	e := newEnv(t)
	k := e.createRoom(t, `{"room":"late-room"}`)

	first, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "screen", "late")
	if err != nil {
		t.Fatal(err)
	}
	second, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "camera", "late")
	if err != nil {
		t.Fatal(err)
	}
	// Both m-lines are offered; the camera stays empty until the show is
	// being recorded.
	pc := whipPublishTracks(t, e.ts.URL+"/whip/late-room/cam", k.PushKey, first, second)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go pumpTrack(ctx, first)

	host := e.dial(t)
	host.send(map[string]any{"type": "join", "room": "late-room", "role": "host", "key": k.HostKey})
	host.expect("welcome")
	// The first track registers asynchronously (OnTrack), so the recorder may
	// refuse the first attempts with "no tracks yet": retry until it starts
	// instead of sleeping a fixed time.
	recDir := filepath.Join(e.dir, "recordings", "late-room")
	startDeadline := time.Now().Add(15 * time.Second)
	for {
		host.send(map[string]any{"type": "record", "action": "start", "stream": "cam"})
		m := host.expectAny(t, "state", "error")
		if m.Type == "state" {
			if len(m.State.Recording) != 1 {
				t.Fatalf("recording not active: %+v", m.State.Recording)
			}
			break
		}
		if time.Now().After(startDeadline) {
			t.Fatalf("record start refused: %s", m.Error)
		}
		time.Sleep(100 * time.Millisecond)
	}
	// The first track must be flowing into its own file before the camera
	// comes up, so the late track cannot be mistaken for it.
	if err := waitFileSize(recDir, "cam-*-video.ivf", 1000, time.Now().Add(15*time.Second)); err != nil {
		t.Fatalf("first track not recorded: %v", err)
	}

	camera, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "camera", "late")
	if err != nil {
		t.Fatal(err)
	}
	var send *webrtc.RTPSender
	for _, s := range pc.GetSenders() {
		if s.Track() == second {
			send = s
		}
	}
	if send == nil {
		t.Fatal("no sender for the idle camera m-line")
	}
	if err := send.ReplaceTrack(camera); err != nil {
		t.Fatal(err)
	}
	go pumpTrack(ctx, camera)

	if err := waitFileSize(recDir, "cam-*-video2.ivf", 1000, time.Now().Add(15*time.Second)); err != nil {
		t.Fatalf("late track not recorded: %v", err)
	}
	host.send(map[string]any{"type": "record", "action": "stop", "stream": "cam"})
	host.expect("state")

	videos, _ := filepath.Glob(filepath.Join(recDir, "cam-*-video*.ivf"))
	if len(videos) != 2 {
		t.Fatalf("expected two video files, got %v", videos)
	}
	// The first track keeps the plain <stream>-<ts>-video name every
	// existing path and glob expects.
	if plain, _ := filepath.Glob(filepath.Join(recDir, "cam-*-video.ivf")); len(plain) != 1 {
		t.Fatalf("first track lost its plain name: %v", plain)
	}
	for _, f := range videos {
		if fi, err := os.Stat(f); err != nil || fi.Size() < 1000 {
			t.Fatalf("recording %s too small: %v %v", f, fi, err)
		}
	}
	// The muxed file keeps the old name and holds both pictures.
	mkv, _ := filepath.Glob(filepath.Join(recDir, "cam-*.mkv"))
	if len(mkv) != 1 {
		t.Fatalf("expected one muxed file, got %v", mkv)
	}
	// ffprobe may need a moment on a freshly written file; poll instead of
	// failing on the first try. A missing ffprobe binary skips the test, but
	// a persistent probe error means a broken mux and must fail it.
	ffprobe := ffprobeBinary(ff)
	if _, err := exec.LookPath(ffprobe); err != nil {
		t.Skipf("ffprobe unavailable: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		probe, err := exec.Command(ffprobe, "-v", "error", "-select_streams", "v", "-show_entries", "stream=index", "-of", "csv=p=0", mkv[0]).Output()
		if err == nil {
			if n := len(strings.Fields(strings.ReplaceAll(string(probe), ",", "\n"))); n >= 2 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected two video streams in %s, got: %q (err: %v)", mkv[0], probe, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// ffprobeBinary finds ffprobe next to ffmpeg. LookPath keeps the extension the
// installed ffmpeg has, often upper case on Windows, so ffprobe must share it.
func ffprobeBinary(ffmpeg string) string {
	dir, base := filepath.Split(ffmpeg)
	return filepath.Join(dir, "ffprobe"+filepath.Ext(base))
}

// waitFileSize polls until a file matching pattern exceeds size bytes: a
// track is only recorded once its OnTrack fires and its media arrives.
func waitFileSize(dir, pattern string, size int64, deadline time.Time) error {
	for {
		files, _ := filepath.Glob(filepath.Join(dir, pattern))
		for _, f := range files {
			if fi, err := os.Stat(f); err == nil && fi.Size() > size {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s: no file over %d bytes (have %v)", pattern, size, files)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// pumpTrack writes VP8-looking RTP on track until ctx is cancelled.
func pumpTrack(ctx context.Context, track *webrtc.TrackLocalStaticRTP) {
	seq := uint16(0)
	ts := uint32(0)
	payload := append([]byte{0x10, 0x00, 0x00, 0x9d, 0x01, 0x2a}, bytes.Repeat([]byte{0xAB}, 400)...)
	t := time.NewTicker(10 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			seq++
			ts += 3000
			_ = track.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, Marker: true, SequenceNumber: seq, Timestamp: ts, PayloadType: 96}, Payload: payload})
		}
	}
}

func TestOriginPolicy(t *testing.T) {
	cfg := config.Default()
	check := server.CheckOrigin(cfg)
	r := httptest.NewRequest("GET", "http://studio.local/ws", nil)
	r.Header.Set("Origin", "http://evil.example")
	if check(r) {
		t.Fatal("cross-origin websocket must be rejected by default")
	}
	r.Header.Set("Origin", "http://studio.local")
	if !check(r) {
		t.Fatal("same-origin websocket must be allowed")
	}
	cfg.AllowedOrigins = []string{"*"}
	r.Header.Set("Origin", "http://evil.example")
	if !server.CheckOrigin(cfg)(r) {
		t.Fatal("* must allow any origin")
	}
}

func TestClientIPTrustsProxyOnlyFromLoopback(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "127.0.0.1:5555"
	r.Header.Set("CF-Connecting-IP", "203.0.113.9")
	if got := server.ClientIP(r); got != "203.0.113.9" {
		t.Fatalf("behind tunnel got %q", got)
	}
	r.RemoteAddr = "198.51.100.7:5555"
	if got := server.ClientIP(r); got != "198.51.100.7" {
		t.Fatalf("spoofed header must be ignored from public peers, got %q", got)
	}
}

func TestModeration(t *testing.T) {
	e := newEnv(t)
	k := e.createRoom(t, `{"room":"mod"}`)
	host := e.dial(t)
	host.send(map[string]any{"type": "join", "room": "mod", "role": "host", "key": k.HostKey})
	host.expect("welcome")
	join := func(name string) (*wsClient, studio.Msg) {
		g := e.dial(t)
		g.send(map[string]any{"type": "join", "room": "mod", "name": name})
		w := g.expect("welcome")
		host.expect("peer-joined")
		return g, w
	}
	a, aw := join("Ana")
	b, _ := join("Beto")

	// unknown actions are rejected (no arbitrary payloads to guests)
	host.send(map[string]any{"type": "request", "target": aw.PeerID, "action": "eval"})
	if m := host.expect("error"); !strings.Contains(m.Error, "unknown request") {
		t.Fatalf("expected unknown request error, got %+v", m)
	}
	// one guest
	host.send(map[string]any{"type": "request", "target": aw.PeerID, "action": "camoff"})
	if m := a.expect("request"); m.Action != "camoff" {
		t.Fatalf("got %+v", m)
	}
	// everybody
	host.send(map[string]any{"type": "request", "target": "*", "action": "mute"})
	if m := a.expect("request"); m.Action != "mute" {
		t.Fatalf("a got %+v", m)
	}
	if m := b.expect("request"); m.Action != "mute" {
		t.Fatalf("b got %+v", m)
	}
	// guests cannot moderate
	a.send(map[string]any{"type": "request", "target": "*", "action": "mute"})
	a.expect("error")
	// stage target with nobody on stage
	host.send(map[string]any{"type": "request", "target": "stage", "action": "mute"})
	host.expect("error")

	// program moderation state is validated
	host.send(map[string]any{"type": "state", "value": map[string]any{"volumes": map[string]any{"x": 5}}})
	host.expect("error")
	host.send(map[string]any{"type": "state", "value": map[string]any{"stageMuted": true, "muted": map[string]any{"s1": true}, "hidden": map[string]any{"s2": true}, "volumes": map[string]any{"s3": 1.5}}})
	st := a.expect("state")
	if !st.State.StageMuted || !st.State.Muted["s1"] || !st.State.Hidden["s2"] || st.State.Volumes["s3"] != 1.5 {
		t.Fatalf("moderation state not broadcast: %+v", st.State)
	}

	// remote encoder control (director -> guest) carries its value
	host.send(map[string]any{"type": "request", "target": aw.PeerID, "action": "quality", "value": map[string]any{"height": 720, "fps": 30, "kbps": 2500}})
	if m := a.expect("request"); m.Action != "quality" || !strings.Contains(string(m.Value), `"height":720`) {
		t.Fatalf("quality request: %+v", m)
	}
	// oversized values are refused
	host.send(map[string]any{"type": "request", "target": aw.PeerID, "action": "message", "value": strings.Repeat("x", 5000)})
	host.expect("error")
	// transfer only to an existing room
	host.send(map[string]any{"type": "request", "target": aw.PeerID, "action": "transfer", "value": "nope"})
	if m := host.expect("error"); !strings.Contains(m.Error, "transfer") {
		t.Fatalf("transfer: %+v", m)
	}
	// guest -> host reports (device list, stats)
	a.send(map[string]any{"type": "report", "action": "stats", "value": map[string]any{"kbps": 2400}})
	if m := host.expect("report"); m.Action != "stats" || m.PeerID != aw.PeerID {
		t.Fatalf("report: %+v", m)
	}
	a.send(map[string]any{"type": "report", "action": "eval"})
	a.expect("error")

	// live scenes (VDO.Ninja scene=N)
	host.send(map[string]any{"type": "state", "value": map[string]any{"outputs": map[string]any{"BAD NAME": map[string]any{}}}})
	host.expect("error")
	host.send(map[string]any{"type": "state", "value": map[string]any{"outputs": map[string]any{"2": map[string]any{"stage": []string{"s1"}, "layout": "split"}}}})
	st = a.expect("state")
	if st.State.Outputs["2"].Layout != "split" || len(st.State.Outputs["2"].Stage) != 1 {
		t.Fatalf("outputs: %+v", st.State.Outputs)
	}
}

// A lobby guest who gives up must disappear from the host's knock list.
func TestLobbyKnockCancel(t *testing.T) {
	e := newEnv(t)
	k := e.createRoom(t, `{"room":"knock-room","lobby":true}`)
	host := e.dial(t)
	host.send(map[string]any{"type": "join", "room": "knock-room", "role": "host", "key": k.HostKey})
	host.expect("welcome")
	g := e.dial(t)
	g.send(map[string]any{"type": "join", "room": "knock-room", "name": "Ana"})
	g.expect("waiting")
	knock := host.expect("knock")
	_ = g.c.Close()
	if m := host.expect("knock-cancel"); m.PeerID != knock.PeerID {
		t.Fatalf("knock-cancel for %q, want %q", m.PeerID, knock.PeerID)
	}
}

// A state patch rejected half-way must not leave a partial change behind.
func TestStatePatchIsAtomic(t *testing.T) {
	e := newEnv(t)
	k := e.createRoom(t, `{"room":"atomic-room","title":"Antes"}`)
	host := e.dial(t)
	host.send(map[string]any{"type": "join", "room": "atomic-room", "role": "host", "key": k.HostKey})
	host.expect("welcome")
	host.send(map[string]any{"type": "state", "value": map[string]any{"title": "Después", "layout": "nope"}})
	host.expect("error")
	if got := e.hub.Room("atomic-room").Snapshot().Title; got != "Antes" {
		t.Fatalf("title changed to %q by a rejected patch", got)
	}
	host.send(map[string]any{"type": "state", "value": map[string]any{"title": "Después", "layout": "solo"}})
	st := host.expect("state").State
	if st.Title != "Después" || st.Layout != "solo" {
		t.Fatalf("valid patch not applied: %+v", st)
	}
}

// "Record everything" with no sources yet is a clear error, not a silent no-op.
func TestRecordAllWithoutSources(t *testing.T) {
	e := newEnv(t)
	k := e.createRoom(t, `{"room":"rec-empty"}`)
	host := e.dial(t)
	host.send(map[string]any{"type": "join", "room": "rec-empty", "role": "host", "key": k.HostKey})
	host.expect("welcome")
	host.send(map[string]any{"type": "record", "action": "start", "stream": "*"})
	if m := host.expect("error"); !strings.Contains(m.Error, "nothing to record") {
		t.Fatalf("unexpected error %q", m.Error)
	}
}

// The host can pass everyone waiting to the backstage at once, turning the
// waiting room off lets everyone in, and an admitted guest who reconnects
// with their rejoin pass skips the waiting room.
func TestLobbyAdmitAllAndRejoin(t *testing.T) {
	e := newEnv(t)
	k := e.createRoom(t, `{"room":"wait-room","lobby":true}`)
	host := e.dial(t)
	host.send(map[string]any{"type": "join", "room": "wait-room", "role": "host", "key": k.HostKey})
	host.expect("welcome")

	a, b := e.dial(t), e.dial(t)
	a.send(map[string]any{"type": "join", "room": "wait-room", "name": "Ana"})
	a.expect("waiting")
	host.expect("knock")
	b.send(map[string]any{"type": "join", "room": "wait-room", "name": "Beto"})
	b.expect("waiting")
	host.expect("knock")
	host.send(map[string]any{"type": "admit-all"})
	wa := a.expect("welcome")
	b.expect("welcome")
	if wa.Rejoin == "" {
		t.Fatal("admitted guest got no rejoin pass")
	}

	// Reconnect with the pass: straight in, no knock.
	_ = a.c.Close()
	a2 := e.dial(t)
	a2.send(map[string]any{"type": "join", "room": "wait-room", "name": "Ana", "rejoin": wa.Rejoin})
	a2.expect("welcome")
	// A made-up pass still waits.
	c := e.dial(t)
	c.send(map[string]any{"type": "join", "room": "wait-room", "name": "Caro", "rejoin": "nope"})
	c.expect("waiting")
	host.expect("knock")
	// Turning the waiting room off lets Caro in.
	host.send(map[string]any{"type": "state", "value": map[string]any{"lobby": false}})
	c.expect("welcome")
}

func TestInviteLinkSkipsLobby(t *testing.T) {
	e := newEnv(t)
	k := e.createRoom(t, `{"room":"invite-room","lobby":true}`)
	if k.InviteKey == "" {
		t.Fatal("no invite key on room creation")
	}
	host := e.dial(t)
	host.send(map[string]any{"type": "join", "room": "invite-room", "role": "host", "key": k.HostKey})
	if w := host.expect("welcome"); w.Keys == nil || w.Keys.InviteKey != k.InviteKey {
		t.Fatal("host welcome lacks the invite key")
	}
	g := e.dial(t)
	g.send(map[string]any{"type": "join", "room": "invite-room", "name": "Ana", "invite": k.InviteKey})
	if w := g.expect("welcome"); w.Rejoin == "" {
		t.Fatal("invited guest got no rejoin pass")
	}
	g.send(map[string]any{"type": "chat", "kind": "sticker", "text": "hola"})
	if m := host.expect("chat"); m.Comment == nil || m.Comment.Sticker != "hola" || m.Comment.PeerID == "" {
		t.Fatalf("sticker chat: %+v", m.Comment)
	}
	bad := e.dial(t)
	bad.send(map[string]any{"type": "join", "room": "invite-room", "name": "Beto", "invite": "wrong"})
	bad.expect("waiting")
}

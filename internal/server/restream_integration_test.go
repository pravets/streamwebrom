package server_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/pion/webrtc/v4/pkg/media/ivfreader"
	"github.com/pion/webrtc/v4/pkg/media/oggreader"
)

// TestMultistreamToRTMP runs the whole pipeline end to end with real media:
// WHIP publish (VP8 + Opus) -> SFU -> ffmpeg transcode -> RTMP server.
// Skipped when ffmpeg is not installed.
func TestMultistreamToRTMP(t *testing.T) {
	ff, err := exec.LookPath("ffmpeg")
	if err != nil || testing.Short() {
		t.Skip("ffmpeg not available")
	}
	dir := t.TempDir()
	ivf, ogg := filepath.Join(dir, "v.ivf"), filepath.Join(dir, "a.ogg")
	gen := exec.Command(ff, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=640x360:rate=30", "-t", "12", "-c:v", "libvpx", "-deadline", "realtime", "-g", "30", "-b:v", "800k", ivf)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Skipf("ffmpeg cannot encode vp8: %v %s", err, out)
	}
	gen = exec.Command(ff, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-t", "12", "-c:a", "libopus", "-page_duration", "20000", ogg)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Skipf("ffmpeg cannot encode opus: %v %s", err, out)
	}

	e := newEnv(t)
	k := e.createRoom(t, `{"room":"live-room"}`)

	// publisher
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	vt, _ := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "video", "program")
	at, _ := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "audio", "program")
	for _, tr := range []webrtc.TrackLocal{vt, at} {
		if _, err := pc.AddTransceiverFromTrack(tr, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly}); err != nil {
			t.Fatal(err)
		}
	}
	offer, _ := pc.CreateOffer(nil)
	_ = pc.SetLocalDescription(offer)
	<-webrtc.GatheringCompletePromise(pc)
	req, _ := http.NewRequest("POST", e.ts.URL+"/whip/live-room/program", strings.NewReader(pc.LocalDescription().SDP))
	req.Header.Set("Content-Type", "application/sdp")
	req.Header.Set("Authorization", "Bearer "+k.HostKey)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	ans, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 201 {
		t.Fatalf("whip %d %s", res.StatusCode, ans)
	}
	_ = pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: string(ans)})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go sendIVF(ctx, ivf, vt)
	go sendOgg(ctx, ogg, at)

	// RTMP sink: ffmpeg in listen mode
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	out := filepath.Join(dir, "out.flv")
	sink := exec.CommandContext(ctx, ff, "-hide_banner", "-loglevel", "error", "-y", "-listen", "1", "-timeout", "15", "-i",
		"rtmp://127.0.0.1:"+itoa(port)+"/live/key", "-c", "copy", out)
	sink.Stderr = os.Stderr
	if err := sink.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(700 * time.Millisecond)

	host := e.dial(t)
	host.send(map[string]any{"type": "join", "room": "live-room", "role": "host", "key": k.HostKey})
	host.expect("welcome")
	time.Sleep(1500 * time.Millisecond) // stream ready
	host.send(map[string]any{"type": "golive", "stream": "program", "dests": []map[string]string{{"name": "local", "url": "rtmp://127.0.0.1:" + itoa(port) + "/live/key"}}})
	st := host.expect("state")
	if !st.State.Live {
		t.Fatalf("not live: %+v", st)
	}
	time.Sleep(7 * time.Second)
	host.send(map[string]any{"type": "endlive"})
	done := make(chan error, 1)
	go func() { done <- sink.Wait() }()
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		_ = sink.Process.Kill()
	}
	fi, err := os.Stat(out)
	if err != nil || fi.Size() < 20_000 {
		t.Fatalf("RTMP output missing or tiny: %v %v", fi, err)
	}
	// The generated source is 640x360 and the pipeline must preserve the
	// raster end to end (issue #16): a downscaled output means the chain
	// silently degraded the picture. The probe is a hard assertion, not a
	// best-effort check — ffprobe ships with the required ffmpeg.
	probeBin, err := exec.LookPath("ffprobe")
	if err != nil {
		probeBin = strings.TrimSuffix(ff, "ffmpeg") + "ffprobe"
	}
	// key=value output: field order in csv mode is ffprobe's own, not the
	// requested one, so parse named fields instead of columns.
	probe, err := exec.Command(probeBin, "-v", "error", "-show_entries", "stream=codec_type,codec_name,width,height", "-of", "default=noprint_wrappers=1", out).Output()
	if err != nil {
		t.Fatalf("ffprobe RTMP output: %v", err)
	}
	var videoOK, audioOK bool
	kv := map[string]string{}
	flush := func() {
		switch kv["codec_type"] {
		case "video":
			videoOK = true
			if kv["codec_name"] != "h264" {
				t.Errorf("expected h264 video in RTMP output, got %q", kv["codec_name"])
			}
			if kv["width"] != "640" || kv["height"] != "360" {
				t.Errorf("expected 640x360 video in RTMP output, got %sx%s", kv["width"], kv["height"])
			}
		case "audio":
			audioOK = audioOK || kv["codec_name"] == "aac"
		}
		kv = map[string]string{}
	}
	for _, ln := range strings.Split(string(probe), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(ln), "=")
		if !ok {
			continue
		}
		if _, dup := kv[k]; dup {
			flush() // a repeated key starts the next stream's block
		}
		kv[k] = v
	}
	flush() // the last stream has no trailing separator
	if !videoOK || !audioOK {
		t.Fatalf("expected h264+aac in RTMP output, got %q", string(probe))
	}
}

func itoa(i int) string { return strconv.Itoa(i) }

func sendIVF(ctx context.Context, path string, t *webrtc.TrackLocalStaticSample) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	r, _, err := ivfreader.NewWith(f)
	if err != nil {
		return
	}
	tick := time.NewTicker(time.Second / 30)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		frame, _, err := r.ParseNextFrame()
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			return
		}
		_ = t.WriteSample(media.Sample{Data: frame, Duration: time.Second / 30})
	}
}

func sendOgg(ctx context.Context, path string, t *webrtc.TrackLocalStaticSample) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	r, _, err := oggreader.NewWith(f)
	if err != nil {
		return
	}
	var last uint64
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		page, h, err := r.ParseNextPage()
		if err != nil {
			return
		}
		d := time.Duration(h.GranulePosition-last) * time.Second / 48000
		last = h.GranulePosition
		_ = t.WriteSample(media.Sample{Data: page, Duration: d})
	}
}

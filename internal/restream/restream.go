// Package restream pushes a stream to many RTMP(S) destinations at once
// (YouTube, Twitch, Facebook, Kick, LinkedIn, custom) - the StreamYard
// "multistream" feature - using a single ffmpeg process and its tee muxer.
//
// RTP is handed to ffmpeg over loopback UDP with an SDP description, so the
// SFU never decodes anything. H.264 input is copied untouched; VP8/VP9/AV1
// are transcoded to H.264 with zero-latency settings because RTMP/FLV
// cannot carry them.
package restream

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"github.com/webr0m/streamwebrom/internal/sfu"
)

// Destination is one RTMP target.
type Destination struct {
	Name string `json:"name"`
	URL  string `json:"url"` // rtmp(s)://host/app/key
}

// Validate rejects anything that is not an rtmp/rtmps/srt URL, which also
// prevents ffmpeg protocol tricks (file:, concat:, pipe:...).
func (d Destination) Validate() error {
	u, err := url.Parse(d.URL)
	if err != nil {
		return err
	}
	switch u.Scheme {
	case "rtmp", "rtmps", "srt":
	default:
		return fmt.Errorf("destination %q: only rtmp://, rtmps:// and srt:// are allowed", d.Name)
	}
	if u.Host == "" {
		return fmt.Errorf("destination %q: missing host", d.Name)
	}
	// Whitespace and quotes would split the URL inside ffmpeg's diagnostics,
	// leaving the tail (often the stream key) unmasked by the scrubber.
	if strings.ContainsAny(d.URL, "|[]\n\r\t\\'\"\x00 ") || len(d.URL) > 4096 || len(d.Name) > 100 {
		return fmt.Errorf("destination %q: invalid characters", d.Name)
	}
	return nil
}

// Settings tune the encoder when transcoding is needed.
type Settings struct {
	VideoKbps int `json:"videoKbps"`
	AudioKbps int `json:"audioKbps"`
	FPS       int `json:"fps"`
}

// Status is reported to the studio.
type Status struct {
	Live      bool          `json:"live"`
	Since     int64         `json:"since,omitempty"`
	Targets   []string      `json:"targets,omitempty"`
	LastError string        `json:"lastError,omitempty"`
	Stats     string        `json:"stats,omitempty"`
	Uptime    time.Duration `json:"-"`
}

// Session is a running restream.
type Session struct {
	cancel     context.CancelFunc
	done       chan struct{}
	mu         sync.Mutex
	status     Status
	conns      []*net.UDPConn
	removes    []func()
	log        *slog.Logger
	stream     string
	secrets    []string // key material of the destinations, masked in stderr logs
	destFailed bool     // a tee destination failed to open and will not recover
}

// Status returns a snapshot.
func (s *Session) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

// Stop ends the restream.
func (s *Session) Stop() {
	s.cancel()
	<-s.done
}

// Done is closed when ffmpeg exits.
func (s *Session) Done() <-chan struct{} { return s.done }

type udpSink struct {
	conn *net.UDPConn
	pt   uint8
	buf  []byte
	mu   sync.Mutex
}

func (u *udpSink) WriteRTP(p *rtp.Packet) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	p.PayloadType = u.pt
	n, err := p.MarshalTo(u.buf)
	if err != nil {
		return err
	}
	_, err = u.conn.Write(u.buf[:n])
	return err
}

// BuildSDP describes the forwarded tracks for ffmpeg. Exported for tests.
func BuildSDP(tracks []TrackDesc) string {
	var b strings.Builder
	b.WriteString("v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\ns=StreamWebRom\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\n")
	for _, t := range tracks {
		kind := "video"
		if t.Audio {
			kind = "audio"
		}
		fmt.Fprintf(&b, "m=%s %d RTP/AVP %d\r\n", kind, t.Port, t.PT)
		enc := strings.TrimPrefix(strings.TrimPrefix(t.Mime, "video/"), "audio/")
		if t.Audio && t.Channels > 0 {
			fmt.Fprintf(&b, "a=rtpmap:%d %s/%d/%d\r\n", t.PT, enc, t.ClockRate, t.Channels)
		} else {
			fmt.Fprintf(&b, "a=rtpmap:%d %s/%d\r\n", t.PT, enc, t.ClockRate)
		}
		if t.Fmtp != "" {
			fmt.Fprintf(&b, "a=fmtp:%d %s\r\n", t.PT, t.Fmtp)
		}
	}
	return b.String()
}

// TrackDesc is the minimum ffmpeg needs to know about a track.
type TrackDesc struct {
	Audio     bool
	Port      int
	PT        uint8
	Mime      string
	ClockRate uint32
	Channels  uint16
	Fmtp      string
}

// BuildArgs returns ffmpeg arguments. Exported for tests.
func BuildArgs(videoMime string, dests []Destination, st Settings) []string {
	if st.VideoKbps <= 0 {
		st.VideoKbps = 4500
	}
	if st.AudioKbps <= 0 {
		st.AudioKbps = 160
	}
	if st.FPS <= 0 {
		st.FPS = 30
	}
	args := []string{"-hide_banner", "-loglevel", "warning", "-stats_period", "2", "-progress", "pipe:2",
		"-protocol_whitelist", "pipe,udp,rtp", "-fflags", "+genpts", "-flags", "low_delay",
		"-reorder_queue_size", "256", "-analyzeduration", "2000000", "-probesize", "2000000",
		"-f", "sdp", "-i", "pipe:0"}
	if strings.EqualFold(videoMime, webrtc.MimeTypeH264) {
		args = append(args, "-c:v", "copy")
	} else {
		args = append(args, "-c:v", "libx264", "-preset", "veryfast", "-tune", "zerolatency",
			"-pix_fmt", "yuv420p", "-r", fmt.Sprint(st.FPS), "-g", fmt.Sprint(st.FPS*2),
			"-b:v", fmt.Sprintf("%dk", st.VideoKbps), "-maxrate", fmt.Sprintf("%dk", st.VideoKbps),
			"-bufsize", fmt.Sprintf("%dk", st.VideoKbps*2))
	}
	args = append(args, "-c:a", "aac", "-ar", "48000", "-b:a", fmt.Sprintf("%dk", st.AudioKbps))
	var outs []string
	for _, d := range dests {
		f := "flv"
		if strings.HasPrefix(d.URL, "srt://") {
			f = "mpegts"
		}
		outs = append(outs, fmt.Sprintf("[f=%s:onfail=ignore]%s", f, d.URL))
	}
	args = append(args, "-map", "0", "-flags", "+global_header", "-f", "tee", strings.Join(outs, "|"))
	return args
}

// Start launches the restream for stream s.
func Start(ffmpeg string, s *sfu.Stream, dests []Destination, st Settings, log *slog.Logger) (*Session, error) {
	if log == nil {
		log = slog.Default()
	}
	if len(dests) == 0 || len(dests) > 16 {
		return nil, errors.New("expected 1-16 destinations")
	}
	if st.VideoKbps < 0 || st.VideoKbps > 100000 || st.AudioKbps < 0 || st.AudioKbps > 512 || st.FPS < 0 || st.FPS > 120 {
		return nil, errors.New("encoder settings out of range")
	}
	for _, d := range dests {
		if err := d.Validate(); err != nil {
			return nil, err
		}
	}
	bin, err := exec.LookPath(ffmpeg)
	if err != nil {
		return nil, fmt.Errorf("ffmpeg not found (%s): install it or pass -ffmpeg", ffmpeg)
	}
	fwd := s.Forwarders()
	if len(fwd) == 0 {
		return nil, errors.New("stream has no tracks")
	}
	ctx, cancel := context.WithCancel(context.Background())
	sess := &Session{cancel: cancel, done: make(chan struct{})}
	started := false
	defer func() {
		if !started {
			cancel()
			for _, c := range sess.conns {
				_ = c.Close()
			}
		}
	}()
	var descs []TrackDesc
	videoMime := ""
	var reservations []*net.UDPConn
	defer func() {
		for _, c := range reservations {
			_ = c.Close()
		}
	}()
	for _, f := range fwd {
		// ffmpeg binds RTP and the adjacent RTCP port. Keep both reserved
		// while allocating all tracks and sender sockets (Windows allocates
		// sequential ephemeral ports, which otherwise collide).
		pair, port, err := reserveRTPPorts()
		if err != nil {
			return nil, err
		}
		reservations = append(reservations, pair...)
		conn, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
		if err != nil {
			cancel()
			return nil, err
		}
		sess.conns = append(sess.conns, conn)
		pt := f.PT
		if pt == 0 {
			pt = 96
		}
		audio := f.Kind == webrtc.RTPCodecTypeAudio
		if !audio {
			videoMime = f.Codec.MimeType
		}
		descs = append(descs, TrackDesc{Audio: audio, Port: port, PT: pt, Mime: f.Codec.MimeType,
			ClockRate: f.Codec.ClockRate, Channels: f.Codec.Channels, Fmtp: f.Codec.SDPFmtpLine})
	}
	cmd := exec.CommandContext(ctx, bin, BuildArgs(videoMime, dests, st)...)
	cmd.Stdin = strings.NewReader(BuildSDP(descs))
	stderr, _ := cmd.StderrPipe()
	for _, c := range reservations {
		_ = c.Close()
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	// Give ffmpeg a moment to bind its sockets before media flows.
	time.Sleep(400 * time.Millisecond)
	for i, f := range fwd {
		sess.removes = append(sess.removes, f.AddSink(&udpSink{conn: sess.conns[i], pt: descs[i].PT, buf: make([]byte, 1600)}))
	}
	var names []string
	for _, d := range dests {
		names = append(names, d.Name)
	}
	sess.status = Status{Live: true, Since: time.Now().Unix(), Targets: names}
	sess.log = log
	sess.stream = s.ID
	sess.secrets = destinationSecrets(dests)
	go sess.readStats(stderr)
	go func() {
		err := cmd.Wait()
		for _, rm := range sess.removes {
			rm()
		}
		for _, c := range sess.conns {
			_ = c.Close()
		}
		sess.mu.Lock()
		sess.status.Live = false
		if err != nil && ctx.Err() == nil {
			sess.status.LastError = err.Error()
		}
		sess.mu.Unlock()
		log.Info("restream ended", "stream", s.ID, "err", err, "targets", names)
		close(sess.done)
	}()
	s.OnClose(func() { cancel() })
	started = true
	return sess, nil
}

// isProgressKey reports whether the part before the first "=" of a stderr
// line looks like a key from ffmpeg's -progress stream rather than from its
// diagnostics. Progress keys are bare identifiers ("frame", "out_time_ms"),
// while diagnostics carry a space, "[" or a quote before the first "=" - the
// tee muxer's "[f=flv:onfail=ignore]", an srt URL with "?streamid=abc". The
// shape check keeps future progress keys (packets, wall_time_us, ...) out of
// the error path instead of enumerating them.
func isProgressKey(k string) bool {
	if k == "" {
		return false
	}
	for _, r := range k {
		if !(r == '_' || r == '.' ||
			'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9') {
			return false
		}
	}
	return true
}

func (s *Session) readStats(r io.Reader) {
	if r == nil {
		return
	}
	log := s.log
	if log == nil {
		log = slog.Default()
	}
	sc := bufio.NewScanner(r)
	stats := map[string]string{}
	for sc.Scan() {
		line := sc.Text()
		k, v, ok := strings.Cut(line, "=")
		if !ok || !isProgressKey(k) {
			// Diagnostics can carry "=" themselves - the tee muxer's
			// "[f=flv:onfail=ignore]" or an srt URL with "?streamid=abc" -
			// and dropping them hid the reason a destination failed. Log them
			// scrubbed and show the studio a generic indicator.
			log.Info("ffmpeg stderr", "stream", s.stream, "line", s.scrubLine(line))
			s.mu.Lock()
			if s.status.Live {
				// A line still in the pipe after cmd.Wait must not overwrite
				// the exit status with a generic message.
				s.status.LastError = "ffmpeg reported an error; check the destination and connection"
				s.destFailed = s.destFailed || destinationFailure(line)
			}
			s.mu.Unlock()
			continue
		}
		switch k {
		case "fps", "bitrate", "out_time", "progress":
			stats[k] = trim(v, 100)
		default:
			continue
		}
		if k == "progress" {
			s.mu.Lock()
			s.status.Stats = fmt.Sprintf("%s fps · %s · %s", stats["fps"], stats["bitrate"], stats["out_time"])
			// Only a live session with every destination still up self-heals:
			// once cmd.Wait recorded a real exit error, or tee excluded a
			// destination, a progress line must not erase the indicator.
			if v == "continue" && s.status.Live && !s.destFailed {
				s.status.LastError = ""
			}
			s.mu.Unlock()
		}
	}
}

// secretURL matches destination URLs (which embed stream keys in the path or
// query) and secretKV matches key/password style parameters inside ffmpeg
// diagnostics. The host is captured separately - without any userinfo, which
// may carry a password - because it names the platform that failed, which is
// exactly what the journal needs, while everything else may carry a secret.
var (
	secretURL = regexp.MustCompile(`(?i)\b(rtmps?|srt|rtsp|https?)://(?:[^\s/"'?|]*@)?([^\s/"'?|@]+)([/?][^\s"'|]*)?`)
	secretKV  = regexp.MustCompile(`(?i)\b(key|streamkey|stream_key|streamid|password|passwd|passphrase|secret|token|auth|signature)=([^\s&"'|]+)`)
)

// scrubSecrets masks the path/query of destination URLs and credential
// parameters so ffmpeg stderr can be logged without leaking stream keys. The
// scheme and host stay visible: without them the journal cannot say which
// platform failed.
func scrubSecrets(line string) string {
	line = secretURL.ReplaceAllStringFunc(line, func(u string) string {
		sub := secretURL.FindStringSubmatch(u)
		if sub == nil {
			return u
		}
		if sub[3] == "" {
			return sub[1] + "://" + sub[2]
		}
		return sub[1] + "://" + sub[2] + "/***"
	})
	return secretKV.ReplaceAllString(line, "$1=***")
}

// destinationSecrets extracts the key material of the configured
// destinations: userinfo passwords, long path segments (stream keys) and
// query values. A server may echo the key back in an error description
// ("Stream secret-key is already publishing"), where neither the URL shape
// nor a key= parameter remains for scrubSecrets to catch.
func destinationSecrets(dests []Destination) []string {
	var out []string
	for _, d := range dests {
		u, err := url.Parse(d.URL)
		if err != nil {
			continue
		}
		if u.User != nil {
			if pw, ok := u.User.Password(); ok && pw != "" {
				out = append(out, pw)
			}
		}
		for _, seg := range strings.Split(strings.Trim(u.Path, "/"), "/") {
			if len(seg) >= 6 {
				out = append(out, seg)
			}
		}
		for _, vs := range u.Query() {
			for _, v := range vs {
				if v != "" {
					out = append(out, v)
				}
			}
		}
	}
	return out
}

// scrubLine masks the session's known destination keys and then applies the
// generic scrubber, so a key echoed back by a server inside a plain sentence
// does not reach the journal either.
func (s *Session) scrubLine(line string) string {
	for _, secret := range s.secrets {
		line = strings.ReplaceAll(line, secret, "***")
	}
	return scrubSecrets(line)
}

// retryingPhrases announce another attempt on the same destination. libsrt
// prints the address it gave up on and then connects to the next one, so the
// diagnostic carries a destination URL while the stream actually recovers.
var retryingPhrases = []string{"trying next address", "next address", "trying again", "retrying", "reconnecting"}

// destinationFailure reports whether a diagnostic line describes a tee
// destination that failed to open. onfail=ignore keeps the rest of the session
// alive and tee does not reconnect the excluded slave, so such a failure never
// recovers on its own: its indicator must stick for the whole session.
//
// The decision is phrase-based: a destination URL alone does not prove a
// failed destination - libsrt warns "Connection to srt://... failed, trying
// next address" and then succeeds, and other transient warnings may quote the
// URL too. So a line that announces another attempt stays transient, and only
// an explicit failure verb pins the indicator. A warning such as a
// non-monotonic DTS matches no phrase and stays transient as well.
func destinationFailure(line string) bool {
	// Phrases are matched on the line with destinations and credentials
	// blanked out: a stream key that happens to contain "retrying" must not
	// turn a real failure into a transient warning.
	text := strings.ToLower(scrubSecrets(line))
	for _, phrase := range retryingPhrases {
		if strings.Contains(text, phrase) {
			return false
		}
	}
	for _, phrase := range []string{
		"unable to open",
		"cannot open connection",
		"error opening",
		"failed to open",
		"slave muxer",
		"all tee outputs failed",
	} {
		if strings.Contains(text, phrase) {
			return true
		}
	}
	return false
}

func trim(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func reserveRTPPorts() ([]*net.UDPConn, int, error) {
	for attempt := 0; attempt < 100; attempt++ {
		rtp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, 0, err
		}
		port := rtp.LocalAddr().(*net.UDPAddr).Port
		if port%2 != 0 || port == 65535 {
			_ = rtp.Close()
			continue
		}
		rtcp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port + 1})
		if err != nil {
			_ = rtp.Close()
			continue
		}
		return []*net.UDPConn{rtp, rtcp}, port, nil
	}
	return nil, 0, errors.New("could not reserve an RTP/RTCP port pair")
}

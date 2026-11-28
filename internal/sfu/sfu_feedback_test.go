package sfu

// Tests for ticket #16 (guest stuck at ~101 kbps, pixelated stream).
//
// TestPublisherReceivesRTCPFeedback: the SFU must send RTCP congestion
// feedback (RR / transport-cc) back to the publisher; Chrome's send-side BWE
// needs it to ramp the bitrate up.
//
// TestSlowSinkMustNotStarveForwarder: regression test for the asynchronous
// fan-out fix — one slow realtime sink must not stall the publisher read loop
// (which distorted TWCC arrival times and collapsed delay-based BWE).
//
// TestReliableSinkGetsEveryPacket: a reliable sink (recording) must receive
// every packet in order even while realtime sinks overflow and drop.
//
// TestRealtimeSinkDropsOldestOnOverflow: a realtime sink past its queue
// capacity drops the oldest packets and keeps the newest — forced
// deterministically with a gated writer, not by racing a stall against the
// queue depth.
//
// TestReliableSinkWritesPacketAdmittedDuringShutdown: a reliable push admitted
// while the queue is full must survive a shutdown that starts before it
// enqueues.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// rtcpSniffer records every RTCP packet the publisher receives from the SFU.
type rtcpSniffer struct {
	interceptor.NoOp
	mu   sync.Mutex
	seen []rtcp.Packet
}

func (s *rtcpSniffer) BindRTCPReader(reader interceptor.RTCPReader) interceptor.RTCPReader {
	return interceptor.RTCPReaderFunc(func(b []byte, a interceptor.Attributes) (int, interceptor.Attributes, error) {
		n, attr, err := reader.Read(b, a)
		if err == nil && n > 0 {
			if pkts, e := rtcp.Unmarshal(b[:n]); e == nil {
				s.mu.Lock()
				s.seen = append(s.seen, pkts...)
				s.mu.Unlock()
			}
		}
		return n, attr, err
	})
}

func (s *rtcpSniffer) snapshot() []rtcp.Packet {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]rtcp.Packet(nil), s.seen...)
}

// snifferFactory adapts the sniffer to interceptor.Factory for Registry.Add.
type snifferFactory struct{ s *rtcpSniffer }

func (f snifferFactory) NewInterceptor(_ string) (interceptor.Interceptor, error) {
	return f.s, nil
}

// pumpCtl controls the test publisher's media pump.
type pumpCtl struct {
	cancel context.CancelFunc
	paused atomic.Bool
	// sent counts the RTP packets the pump actually wrote. The forwarder test
	// compares against it instead of assuming the ticker rate: a loaded CI box
	// (or -race) drops ticks, and a fixed threshold would then fail without a
	// regression in the Forwarder.
	sent atomic.Int64
}

func (p *pumpCtl) stop()        { p.cancel() }
func (p *pumpCtl) pause(v bool) { p.paused.Store(v) }

// pumpFeedback mirrors internal/server's pump: a real pion track carrying a
// minimal VP8 keyframe-looking payload at ~100 pkt/s; the SFU never decodes it.
func pumpFeedback(ctx context.Context, track *webrtc.TrackLocalStaticRTP, paused *atomic.Bool, sent *atomic.Int64) {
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
			if paused.Load() {
				continue
			}
			seq++
			ts += 3000
			if err := track.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, Marker: true, SequenceNumber: seq, Timestamp: ts, PayloadType: 96}, Payload: payload}); err == nil && sent != nil {
				sent.Add(1)
			}
		}
	}
}

// startPublisher publishes a real VP8 track into the engine the way a browser
// does (default codecs + TWCC header extension on outgoing RTP) and returns
// the connected publisher, its track, the stream and an RTCP sniffer.
func startPublisher(t *testing.T, e *Engine, id string) (*webrtc.PeerConnection, *webrtc.TrackLocalStaticRTP, *Stream, *rtcpSniffer, string, *pumpCtl) {
	t.Helper()
	m := &webrtc.MediaEngine{}
	if err := m.RegisterDefaultCodecs(); err != nil {
		t.Fatal(err)
	}
	ir := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(m, ir); err != nil {
		t.Fatal(err)
	}
	if err := webrtc.ConfigureTWCCHeaderExtensionSender(m, ir); err != nil {
		t.Fatal(err)
	}
	sniff := &rtcpSniffer{}
	ir.Add(snifferFactory{sniff})
	api := webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithInterceptorRegistry(ir))
	pub, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pub.Close() })

	track, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "video", id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pub.AddTransceiverFromTrack(track, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly}); err != nil {
		t.Fatal(err)
	}
	offer, err := pub.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := pub.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	<-webrtc.GatheringCompletePromise(pub)

	stream, answer, err := e.Publish(context.Background(), id, "test", "camera", *pub.LocalDescription())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stream.Close)
	if err := pub.SetRemoteDescription(*answer); err != nil {
		t.Fatal(err)
	}

	// pion delivers incoming RTCP through the interceptor chain only when
	// someone reads it (browsers do this internally); drive the sender's
	// ReadRTCP so the sniffer sees what the SFU actually sends back.
	go func() {
		senders := pub.GetSenders()
		if len(senders) == 0 {
			return
		}
		for {
			if _, _, err := senders[0].ReadRTCP(); err != nil {
				return
			}
		}
	}()

	// Start media immediately: pion fires OnTrack (and creates the forwarder)
	// on the first RTP packet, so the pump must run before we wait for it.
	ctx, cancel := context.WithCancel(context.Background())
	ctl := &pumpCtl{cancel: cancel}
	t.Cleanup(cancel)
	go pumpFeedback(ctx, track, &ctl.paused, &ctl.sent)

	deadline := time.After(5 * time.Second)
	for pub.ConnectionState() != webrtc.PeerConnectionStateConnected {
		select {
		case <-deadline:
			t.Fatalf("publisher never connected: %s", pub.ConnectionState())
		case <-time.After(50 * time.Millisecond):
		}
	}
	fwdDeadline := time.After(5 * time.Second)
	for len(stream.Forwarders()) == 0 {
		select {
		case <-fwdDeadline:
			t.Fatal("no forwarders appeared")
		case <-time.After(50 * time.Millisecond):
		}
	}
	return pub, track, stream, sniff, answer.SDP, ctl
}

// TestPublisherReceivesRTCPFeedback asserts that within ~5 seconds the
// publisher receives congestion feedback (RR and transport-cc), and that the
// answer SDP negotiates transport-cc (without it Chrome never marks its RTP
// for TWCC and delay-based BWE is blind).
func TestPublisherReceivesRTCPFeedback(t *testing.T) {
	e, err := NewEngine(Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	_, _, stream, sniff, answerSDP, _ := startPublisher(t, e, "cam")

	// SDP fact: transport-cc must be negotiated in the answer, otherwise the
	// browser sender will not attach the TWCC header extension.
	hasTWCCExt := strings.Contains(answerSDP, "transport-cc")
	t.Logf("answer SDP negotiates transport-cc: %v", hasTWCCExt)
	if !hasTWCCExt {
		t.Errorf("answer SDP does not negotiate transport-cc; Chrome BWE loses delay-based feedback")
	}
	fs := stream.Forwarders()
	if len(fs) == 0 {
		t.Fatal("no forwarders")
	}

	deadline := time.After(5 * time.Second)
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	var rr, twcc, sr, other int
	for {
		select {
		case <-deadline:
			pkts, byts := fs[0].Stats()
			t.Logf("SFU forwarder received: packets=%d bytes=%d", pkts, byts)
			for _, p := range sniff.snapshot() {
				switch p.(type) {
				case *rtcp.ReceiverReport:
					rr++
				case *rtcp.TransportLayerCC:
					twcc++
				case *rtcp.SenderReport:
					sr++
				default:
					other++
				}
			}
			t.Logf("RTCP received by publisher in 5s: RR=%d TWCC=%d SR=%d other=%d", rr, twcc, sr, other)
			if rr == 0 && twcc == 0 {
				t.Fatalf("RED: publisher received no ReceiverReport and no TransportLayerCC in 5s (RR=%d TWCC=%d SR=%d other=%d); send-side BWE is blind", rr, twcc, sr, other)
			}
			if twcc == 0 {
				t.Errorf("no transport-cc feedback in 5s (RR=%d): Chrome delay-based BWE cannot ramp up", rr)
			}
			return
		case <-tick.C:
		}
	}
}

// stallSink simulates a slow consumer: congested subscriber, TURN relay, disk.
type stallSink struct {
	delay time.Duration
	n     atomic.Int64
}

func (s *stallSink) WriteRTP(*rtp.Packet) error {
	time.Sleep(s.delay)
	s.n.Add(1)
	return nil
}

// maxRecvDelta extracts the largest receive-delta (in microseconds; pion
// stores RecvDelta.Delta already scaled by 250) from TWCC feedback packets:
// nominal ~10ms pump => ~10000; a stalled forwarder => tens of ms.
func maxRecvDelta(pkts []rtcp.Packet) int64 {
	var max int64
	for _, p := range pkts {
		twcc, ok := p.(*rtcp.TransportLayerCC)
		if !ok {
			continue
		}
		for _, d := range twcc.RecvDeltas {
			if d.Delta > max {
				max = d.Delta
			}
		}
	}
	return max
}

// TestSlowSinkMustNotStarveForwarder is the regression test for the fan-out
// fix: one slow realtime sink must not throttle the publisher read loop. The
// pump offers 100 pkt/s; even with a 200ms-per-packet stall sink the forwarder
// must keep processing ~100 pkt/s (drop-oldest in the slow sink's queue).
//
// The stall is deliberately longer than one packet interval so a synchronous
// regression writes at most ~10 of the ~50 packets the pump may send in the
// judgement window: with the >=75%-of-sent rule the test then cannot pass on a
// throttled forwarder even when a loaded runner thins out the pump.
func TestSlowSinkMustNotStarveForwarder(t *testing.T) {
	e, err := NewEngine(Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	_, _, stream, sniff, _, ctl := startPublisher(t, e, "cam")
	fs := stream.Forwarders()
	if len(fs) == 0 {
		t.Fatal("no forwarders")
	}

	sink := &stallSink{delay: 200 * time.Millisecond}
	remove := fs[0].AddSink(sink)
	defer remove()

	before, _ := fs[0].Stats()
	sentBefore := ctl.sent.Load()
	time.Sleep(2 * time.Second)
	after, _ := fs[0].Stats()
	sentDelta := ctl.sent.Load() - sentBefore
	processed := int64(after - before)
	delta := maxRecvDelta(sniff.snapshot())
	t.Logf("with one 200ms-stall sink: forwarder processed %d of %d sent packets in 2s; sink writes=%d; max TWCC recv delta=%dus (=%dms, nominal ~10ms)",
		processed, sentDelta, sink.n.Load(), delta, delta/1000)
	// Compare against what the pump really sent: a fixed 150/2s threshold
	// assumed a perfect 100 pkt/s ticker, which a loaded runner does not honour.
	if sentDelta < 50 {
		t.Fatalf("pump only sent %d packets in 2s, too few to judge the forwarder", sentDelta)
	}
	if wantMin := sentDelta * 3 / 4; processed < wantMin {
		t.Fatalf("one slow sink throttled the forwarder to %d of %d sent packets (want >=%d): publisher TWCC arrival times distort and delay-based BWE collapses", processed, sentDelta, wantMin)
	}
}

// seqSink counts packets and verifies they arrive in order without gaps.
type seqSink struct {
	n       atomic.Int64
	mu      sync.Mutex
	lastSeq uint16
	started bool
	gaps    atomic.Int64
}

func (c *seqSink) WriteRTP(p *rtp.Packet) error {
	c.mu.Lock()
	if c.started && p.SequenceNumber != c.lastSeq+1 {
		c.gaps.Add(1)
	}
	c.lastSeq = p.SequenceNumber
	c.started = true
	c.mu.Unlock()
	c.n.Add(1)
	return nil
}

// TestReliableSinkGetsEveryPacket asserts that a reliable sink (recording)
// receives EVERY packet in order, even while a realtime sink is stalled and
// its queue overflows with drops.
func TestReliableSinkGetsEveryPacket(t *testing.T) {
	e, err := NewEngine(Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	_, _, stream, _, _, pump := startPublisher(t, e, "cam")
	fs := stream.Forwarders()
	if len(fs) == 0 {
		t.Fatal("no forwarders")
	}

	// Pause the pump and let in-flight packets drain, so the baseline is
	// exact: every packet counted after it must reach the reliable sink.
	pump.pause(true)
	time.Sleep(200 * time.Millisecond)
	base, _ := fs[0].Stats()

	reliable := &seqSink{}
	removeReliable := fs[0].AddReliableSink(reliable)
	defer removeReliable()
	slow := &stallSink{delay: 100 * time.Millisecond}
	removeSlow := fs[0].AddSink(slow)
	defer removeSlow()

	pump.pause(false)
	// 3s at 100 pkt/s = ~300 packets; the 100ms-stall realtime sink writes
	// ~30, so its 256-slot queue overflows and drops oldest.
	time.Sleep(3 * time.Second)
	pump.stop()
	// Wait until the read loop stops counting: in-flight packets still arrive
	// for a moment after the pump stops, and a packet counted after we sample
	// want would make got > want look like a duplicate.
	want := stableStats(t, fs[0])
	want -= base
	deadline := time.After(5 * time.Second)
	for reliable.n.Load() < int64(want) {
		select {
		case <-deadline:
			t.Fatalf("reliable sink got %d of %d packets", reliable.n.Load(), want)
		case <-time.After(50 * time.Millisecond):
		}
	}
	// Removal flushes the reliable queue; after it the count must be exact.
	removeReliable()
	got := reliable.n.Load()
	t.Logf("reliable sink: %d/%d packets, gaps=%d; stalled realtime sink writes=%d", got, want, reliable.gaps.Load(), slow.n.Load())
	if got != int64(want) {
		t.Fatalf("reliable sink got %d packets, want exactly %d (no losses, no duplicates)", got, want)
	}
	if reliable.gaps.Load() != 0 {
		t.Fatalf("reliable sink saw %d sequence gaps: order/continuity broken", reliable.gaps.Load())
	}
	if slow.n.Load() >= int64(want) {
		t.Logf("note: realtime sink kept up (%d writes); drop-oldest is covered deterministically by TestRealtimeSinkDropsOldestOnOverflow", slow.n.Load())
	}
}

// stableStats waits until the forwarder's packet counter stops moving and
// returns that settled value.
func stableStats(t *testing.T, f *Forwarder) uint64 {
	t.Helper()
	prev, _ := f.Stats()
	for i := 0; i < 50; i++ {
		time.Sleep(100 * time.Millisecond)
		next, _ := f.Stats()
		if next == prev {
			return next
		}
		prev = next
	}
	t.Fatalf("forwarder stats never settled (last packets=%d)", prev)
	return prev
}

// gateSink holds its first write until released, then records every sequence
// number in order. It parks the writer goroutine at an exact point instead of
// racing a sleep against the queue.
type gateSink struct {
	entered chan struct{} // closed when the first write starts
	release chan struct{} // closed to let writes through
	once    sync.Once
	mu      sync.Mutex
	seqs    []uint16
}

func newGateSink() *gateSink {
	return &gateSink{entered: make(chan struct{}), release: make(chan struct{})}
}

func (g *gateSink) WriteRTP(p *rtp.Packet) error {
	g.once.Do(func() { close(g.entered) })
	<-g.release
	g.mu.Lock()
	g.seqs = append(g.seqs, p.SequenceNumber)
	g.mu.Unlock()
	return nil
}

func (g *gateSink) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.seqs)
}

func (g *gateSink) recorded() []uint16 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]uint16(nil), g.seqs...)
}

// waitFor polls cond until it holds or the deadline passes.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for !cond() {
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for %s", what)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// testPacket is a minimal RTP packet carrying just a sequence number.
func testPacket(seq uint16) *rtp.Packet {
	return &rtp.Packet{Header: rtp.Header{Version: 2, SequenceNumber: seq}, Payload: []byte{0xAB}}
}

// TestRealtimeSinkDropsOldestOnOverflow forces a realtime queue past its
// capacity with a gated writer, so the drop-oldest path must run: the sink
// receives the packet it held plus the newest realtimeQueueDepth packets, and
// the dropped ones are exactly the oldest.
func TestRealtimeSinkDropsOldestOnOverflow(t *testing.T) {
	const overflow = 44 // pushes beyond capacity, each dropping the oldest
	sink := newGateSink()
	sq := newSinkQueue(sink, false, nil, "rt-overflow")

	sq.push(testPacket(1))
	<-sink.entered // the writer holds packet 1; the queue is empty
	total := 1 + realtimeQueueDepth + overflow
	for seq := 2; seq <= total; seq++ {
		sq.push(testPacket(uint16(seq))) // realtime pushes never block
	}
	close(sink.release)

	waitFor(t, "gated realtime sink to drain", func() bool { return sink.count() == 1+realtimeQueueDepth })
	sq.shutdown()
	<-sq.done

	seqs := sink.recorded()
	if seqs[0] != 1 {
		t.Fatalf("first write = seq %d, want the held packet 1", seqs[0])
	}
	for i := 1; i < len(seqs); i++ {
		if want := uint16(2 + overflow + i - 1); seqs[i] != want {
			t.Fatalf("write %d = seq %d, want %d: the queue must keep the newest packets and drop the oldest", i, seqs[i], want)
		}
	}
}

// slowCountSink writes slowly and counts what it wrote.
type slowCountSink struct {
	delay time.Duration
	n     atomic.Int64
}

func (s *slowCountSink) WriteRTP(*rtp.Packet) error {
	time.Sleep(s.delay)
	s.n.Add(1)
	return nil
}

// TestReliableSinkKeepsTailUnderConcurrentRemove is the regression test for the
// shutdown race: a push that is between its admission and the enqueue when the
// queue is closed must still reach the sink. The invariant after shutdown is
// exact — everything the queue accepted was written, nothing dropped, nothing
// written twice.
func TestReliableSinkKeepsTailUnderConcurrentRemove(t *testing.T) {
	for i := 0; i < 60; i++ {
		sink := &slowCountSink{delay: 500 * time.Microsecond}
		sq := newSinkQueue(sink, true, nil, "tail-test")

		stop := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			seq := uint16(0)
			for {
				select {
				case <-stop:
					return
				default:
				}
				seq++
				sq.push(&rtp.Packet{Header: rtp.Header{Version: 2, SequenceNumber: seq}, Payload: []byte{0xAB}})
				time.Sleep(100 * time.Microsecond)
			}
		}()

		// Shut down at varying points, with a queue that is usually non-empty
		// so the flush handshake actually runs.
		time.Sleep(time.Duration(1+i%3) * 2 * time.Millisecond)
		sq.shutdown()
		<-sq.done
		close(stop)
		<-done

		if got, want := sink.n.Load(), sq.enqueued.Load(); got != want {
			t.Fatalf("iteration %d: reliable sink wrote %d packets, queue accepted %d: the tail was lost or duplicated", i, got, want)
		}
	}
}

// TestReliableSinkWritesPacketAdmittedDuringShutdown pins the exact window
// TestReliableSinkKeepsTailUnderConcurrentRemove can only hit by chance: a push
// admitted (inflight) while the queue is full, still blocked on the channel
// when shutdown starts, must be written and counted before done closes.
func TestReliableSinkWritesPacketAdmittedDuringShutdown(t *testing.T) {
	var logs bytes.Buffer
	sink := newGateSink()
	sq := newSinkQueue(sink, true, slog.New(slog.NewTextHandler(&logs, nil)), "tail-blocked")

	sq.push(testPacket(1))
	<-sink.entered // the writer holds packet 1; the queue is empty
	for seq := 2; seq <= reliableQueueDepth+1; seq++ {
		sq.push(testPacket(uint16(seq))) // fills the channel to capacity
	}

	// This push is admitted but cannot enqueue until the flush frees room.
	blocked := reliableQueueDepth + 2
	pushed := make(chan struct{})
	go func() {
		sq.push(testPacket(uint16(blocked)))
		close(pushed)
	}()
	waitFor(t, "the last push to be admitted", func() bool {
		sq.mu.Lock()
		defer sq.mu.Unlock()
		return sq.inflight == 1
	})
	if got := sq.enqueued.Load(); got != int64(reliableQueueDepth+1) {
		t.Fatalf("enqueued = %d before shutdown, want %d: the blocked push must not be counted yet", got, reliableQueueDepth+1)
	}

	sq.shutdown()
	close(sink.release)
	<-sq.done
	<-pushed

	seqs := sink.recorded()
	if len(seqs) != blocked {
		t.Fatalf("reliable sink wrote %d packets, want %d: the packet admitted during shutdown was lost", len(seqs), blocked)
	}
	for i, seq := range seqs {
		if seq != uint16(i+1) {
			t.Fatalf("write %d = seq %d, want %d: order broken", i, seq, i+1)
		}
	}
	if got := sq.enqueued.Load(); got != int64(blocked) {
		t.Fatalf("enqueued = %d after shutdown, want %d", got, blocked)
	}
	// The full queue must have been hit for real, or the blocked-push window
	// above was never exercised.
	if !strings.Contains(logs.String(), "queue full") {
		t.Fatalf("full-queue warning missing; the test did not reach the blocked-push path: %q", logs.String())
	}
}

// errSink fails every write, like a full disk.
type errSink struct{ n atomic.Int64 }

func (s *errSink) WriteRTP(*rtp.Packet) error {
	s.n.Add(1)
	return errors.New("disk full")
}

// TestReliableSinkWriteErrorsAreVisible asserts that a broken recording target
// is not silent: the first failure is logged, the rest are only counted, and
// the queue keeps accepting packets instead of dying on the first error.
func TestReliableSinkWriteErrorsAreVisible(t *testing.T) {
	var logs bytes.Buffer
	sq := newSinkQueue(&errSink{}, true, slog.New(slog.NewTextHandler(&logs, nil)), "cam/rec")

	for i := 1; i <= 3; i++ {
		sq.push(&rtp.Packet{Header: rtp.Header{Version: 2, SequenceNumber: uint16(i)}, Payload: []byte{0x01}})
	}
	sq.shutdown()
	<-sq.done

	if got := sq.writeErrs.Load(); got != 3 {
		t.Fatalf("writeErrs = %d, want 3 (every failed write counted)", got)
	}
	if n := strings.Count(logs.String(), "sink write failed"); n != 1 {
		t.Fatalf("failure logged %d times, want exactly once (first error only): %q", n, logs.String())
	}
}

// closedPipeSink fails every write with io.ErrClosedPipe, like a disconnected
// viewer — or a recording target that went away.
type closedPipeSink struct{ n atomic.Int64 }

func (s *closedPipeSink) WriteRTP(*rtp.Packet) error {
	s.n.Add(1)
	return io.ErrClosedPipe
}

// TestClosedPipeIsHiddenOnlyForRealtimeSinks: a disconnected viewer is not a
// failure, but a recording target closing its pipe loses media and must be
// logged and counted like any other write error.
func TestClosedPipeIsHiddenOnlyForRealtimeSinks(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))

	rel := newSinkQueue(&closedPipeSink{}, true, log, "cam/rec")
	rel.push(testPacket(1))
	rel.shutdown()
	<-rel.done
	if got := rel.writeErrs.Load(); got != 1 {
		t.Fatalf("reliable sink: writeErrs = %d, want 1 (a closed pipe loses recorded media)", got)
	}
	if !strings.Contains(logs.String(), "sink write failed") {
		t.Fatalf("reliable closed pipe not logged: %q", logs.String())
	}

	logs.Reset()
	cs := &closedPipeSink{}
	rt := newSinkQueue(cs, false, log, "viewer")
	rt.push(testPacket(1))
	waitFor(t, "realtime write", func() bool { return cs.n.Load() == 1 })
	rt.shutdown()
	<-rt.done
	if got := rt.writeErrs.Load(); got != 0 {
		t.Fatalf("realtime sink: writeErrs = %d, want 0 (a viewer disconnect is not a failure)", got)
	}
	if strings.Contains(logs.String(), "sink write failed") {
		t.Fatalf("realtime closed pipe must stay quiet: %q", logs.String())
	}
}

// TestRemoveWaitsForFlushOnEveryCall: a repeated remove must wait for the
// reliable flush just like the first one — the caller may close the file after
// any of them.
func TestRemoveWaitsForFlushOnEveryCall(t *testing.T) {
	sink := newGateSink()
	f := &Forwarder{ID: "v", StreamID: "s"}
	remove := f.AddReliableSink(sink)
	f.mu.RLock()
	sq := f.sinks[1]
	f.mu.RUnlock()

	sq.push(testPacket(1))
	<-sink.entered // the writer holds packet 1
	sq.push(testPacket(2))

	first := make(chan struct{})
	go func() { remove(); close(first) }()
	second := make(chan struct{})
	go func() { remove(); close(second) }()
	// Both calls must stay parked until the gated writer lets the flush
	// finish. Watch both channels: the goroutines may run in either order, so
	// either one could be the caller that finds the map entry already gone.
	select {
	case <-first:
		t.Fatal("a remove returned while the flush was still blocked")
	case <-second:
		t.Fatal("a repeated remove returned while the flush was still blocked")
	case <-time.After(50 * time.Millisecond):
	}
	close(sink.release)
	<-first
	<-second
	if got := sink.count(); got != 2 {
		t.Fatalf("sink wrote %d packets, want 2", got)
	}
}

// TestAddSinkAfterForwarderEndStopsWriterAtOnce: run() sweeps only the sinks
// present when the track ends; a sink registered afterwards must not leak its
// writer goroutine.
func TestAddSinkAfterForwarderEndStopsWriterAtOnce(t *testing.T) {
	f := &Forwarder{ID: "v", StreamID: "s"}
	f.mu.Lock()
	f.ended = true // what run()'s defer does when the track ends
	f.mu.Unlock()

	sink := &seqSink{}
	remove := f.AddReliableSink(sink)
	f.mu.RLock()
	sq := f.sinks[1]
	f.mu.RUnlock()

	select {
	case <-sq.done:
	case <-time.After(5 * time.Second):
		t.Fatal("writer of a sink added after the forwarder ended was never stopped")
	}
	sq.push(testPacket(1)) // after done a push is a no-op
	remove()               // and remove returns immediately
	if got := sink.n.Load(); got != 0 {
		t.Fatalf("sink received %d packets after the forwarder ended", got)
	}
}

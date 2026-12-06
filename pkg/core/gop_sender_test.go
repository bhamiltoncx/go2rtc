package core

import (
	"sync"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/stretchr/testify/require"
)

// The real H264/H265 handlers live in packages this test does not import.
const testGOPCodec = CodecH265

// replayCache is a minimal GOP cache: it keeps every packet and replays them
// all to a starting sender.
type replayCache struct {
	mu      sync.Mutex
	packets []*Packet
}

func (c *replayCache) ProcessPacket(packet *Packet) {
	c.mu.Lock()
	c.packets = append(c.packets, packet)
	c.mu.Unlock()
}

func (c *replayCache) SendCacheTo(s *Sender, _ int) (uint32, uint16) {
	c.mu.Lock()
	packets := append([]*Packet(nil), c.packets...)
	c.mu.Unlock()
	var last uint16
	for _, p := range packets {
		s.InputCache(p)
		last = p.SequenceNumber
	}
	return 0, last
}

func (c *replayCache) SendQueueTo(s *Sender, _ int, _ uint32, last uint16) {
	for {
		select {
		case p := <-s.liveQueue:
			if p.SequenceNumber > last {
				s.InputCache(p)
			}
		default:
			return
		}
	}
}

func (c *replayCache) ClearCache() {}

func init() {
	RegisterCodecHandler(testGOPCodec, func(*Codec) CodecHandler { return &replayCache{} })
}

func videoMedia() *Media { return &Media{Kind: KindVideo} }

func packetWithSeq(seq uint16) *Packet {
	return &rtp.Packet{Header: rtp.Header{Version: 2, SequenceNumber: seq}, Payload: []byte{byte(seq)}}
}

// collect starts the sender and returns the sequence numbers it delivers
// within a short window.
func collect(t *testing.T, s *Sender) []uint16 {
	t.Helper()
	var mu sync.Mutex
	var got []uint16
	s.Handler = func(p *Packet) {
		mu.Lock()
		got = append(got, p.SequenceNumber)
		mu.Unlock()
	}
	s.Start()
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	return append([]uint16(nil), got...)
}

// A source without a GOP cache: video that reaches a sender before Start()
// is buffered and delivered, as upstream does, so a consumer that attaches as
// the source starts keeps the opening keyframe.
func TestSenderKeepsVideoBeforeStartWithoutGOPCache(t *testing.T) {
	codec := &Codec{Name: CodecH264, ClockRate: 90000}
	receiver := NewReceiver(videoMedia(), codec)
	sender := NewSender(videoMedia(), codec)
	sender.WithParent(receiver)

	receiver.Input(packetWithSeq(1))
	receiver.Input(packetWithSeq(2))
	got := collect(t, sender)
	receiver.Input(packetWithSeq(3))
	time.Sleep(50 * time.Millisecond)

	require.Equal(t, []uint16{1, 2}, got)
	require.Equal(t, 3, sender.Packets)
}

// A source with a GOP cache: video before Start() is left to the cache, which
// replays it, so nothing is delivered twice.
func TestSenderLeavesVideoBeforeStartToTheGOPCache(t *testing.T) {
	codec := &Codec{Name: testGOPCodec, ClockRate: 90000}
	receiver := NewReceiver(videoMedia(), codec)
	receiver.SetupGOP()
	sender := NewSender(videoMedia(), codec)
	sender.WithParent(receiver)

	receiver.Input(packetWithSeq(1))
	receiver.Input(packetWithSeq(2))
	require.Equal(t, 0, sender.Packets)

	require.Equal(t, []uint16{1, 2}, collect(t, sender))
}

// Input and Start race in practice (the producer's reader goroutine against
// the consumer's setup); run with -race.
func TestSenderInputDuringStart(t *testing.T) {
	codec := &Codec{Name: testGOPCodec, ClockRate: 90000}
	receiver := NewReceiver(videoMedia(), codec)
	receiver.SetupGOP()
	sender := NewSender(videoMedia(), codec)
	sender.WithParent(receiver)
	sender.Handler = func(*Packet) {}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 500 {
			receiver.Input(packetWithSeq(uint16(i)))
		}
	}()
	sender.Start()
	wg.Wait()
	sender.Close()
}

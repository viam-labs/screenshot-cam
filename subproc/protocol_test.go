package subproc

import (
	"bytes"
	"encoding/binary"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestRingBufferConcurrent runs one writer against several readers. Under
// -race it checks that Store, Load and Count are safe to call together, and
// that each reader only ever sees frames in order.
func TestRingBufferConcurrent(t *testing.T) {
	rb := NewRingBuffer(4)
	const frames = 20000
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for r := 0; r < 8; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var last uint64
			for {
				select {
				case <-stop:
					return
				default:
				}
				data := rb.Load()
				if data == nil {
					continue
				}
				seq := binary.LittleEndian.Uint64(data)
				if seq < last {
					t.Errorf("frame went backwards: %d after %d", seq, last)
					return
				}
				if c := rb.Count(); seq > c {
					t.Errorf("loaded frame %d but count is only %d", seq, c)
					return
				}
				last = seq
			}
		}()
	}
	for i := uint64(1); i <= frames; i++ {
		data := make([]byte, 8)
		binary.LittleEndian.PutUint64(data, i)
		rb.Store(data)
	}
	close(stop)
	wg.Wait()
	if got := binary.LittleEndian.Uint64(rb.Load()); got != frames {
		t.Fatalf("latest frame = %d, want %d", got, frames)
	}
}

// childHarness runs runContinuousChildLoop over in-memory pipes with a
// capture function that counts its calls.
type childHarness struct {
	t        *testing.T
	stdin    *io.PipeWriter
	captures atomic.Int64
	display  atomic.Uint32
	result   chan error
}

func startChild(t *testing.T, maxFPS float64, idle time.Duration) *childHarness {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	h := &childHarness{t: t, stdin: inW, result: make(chan error, 1)}
	// Drain frames as the parent's readLoop would.
	go func() {
		for {
			if _, err := readFrame(outR); err != nil {
				return
			}
		}
	}()
	go func() {
		h.result <- runContinuousChildLoop(inR, outW, maxFPS, idle, func(d uint32, _ *bytes.Buffer) ([]byte, error) {
			h.captures.Add(1)
			h.display.Store(d)
			return []byte{1, 2, 3}, nil
		})
		_ = outW.Close()
	}()
	h.send(0)
	t.Cleanup(h.stop)
	return h
}

func (h *childHarness) send(msg uint32) {
	h.t.Helper()
	if err := writeConfig(h.stdin, msg); err != nil {
		h.t.Fatalf("writing to child stdin: %v", err)
	}
}

func (h *childHarness) stop() {
	_ = h.stdin.Close()
	select {
	case err := <-h.result:
		if err != nil {
			h.t.Errorf("child loop returned %v", err)
		}
	case <-time.After(2 * time.Second):
		h.t.Errorf("child loop did not exit after stdin closed")
	}
}

func TestChildLoopIdlesAndWakes(t *testing.T) {
	h := startChild(t, 100, 200*time.Millisecond)

	time.Sleep(400 * time.Millisecond)
	idle := h.captures.Load()
	if idle == 0 {
		t.Fatal("no captures while active")
	}
	time.Sleep(300 * time.Millisecond)
	if got := h.captures.Load(); got != idle {
		t.Fatalf("captured %d frames while idle", got-idle)
	}

	h.send(demandMsg)
	deadline := time.Now().Add(time.Second)
	for h.captures.Load() == idle {
		if time.Now().After(deadline) {
			t.Fatal("demand did not wake the capture loop")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A demand that arrives while the loop is active leaves a token in the wake
// channel. When the loop later goes idle, that token must not cause a capture.
func TestChildLoopIgnoresStaleWake(t *testing.T) {
	// One capture at start, then a 500ms tick wait; idle after 100ms.
	h := startChild(t, 2, 100*time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	h.send(demandMsg) // arrives mid-tick, so its wake token is not consumed
	time.Sleep(750 * time.Millisecond)
	if got := h.captures.Load(); got != 1 {
		t.Fatalf("captures = %d, want 1 (stale wake token triggered a capture)", got)
	}
}

func TestChildLoopDisplayUpdatesAndDemandsConcurrently(t *testing.T) {
	h := startChild(t, 1000, time.Second)
	for i := uint32(1); i <= 200; i++ {
		h.send(i)
		h.send(demandMsg)
	}
	deadline := time.Now().Add(time.Second)
	for h.display.Load() != 200 {
		if time.Now().After(deadline) {
			t.Fatalf("display index = %d, want 200", h.display.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestFrameLag(t *testing.T) {
	t0 := time.Unix(1000, 0)
	sec := func(f float64) time.Time { return t0.Add(time.Duration(f * float64(time.Second))) }
	for _, tc := range []struct {
		name            string
		start, done, ld time.Time
		wantLag         time.Duration
		wantSlow        bool
	}{
		// Seen on a boat: idle ~52s, woken by a request, frame 0.1s later.
		{"woken from idle, fast", sec(0), sec(52.1), sec(52), 100 * time.Millisecond, false},
		{"woken from idle, slow", sec(0), sec(54), sec(52), 2 * time.Second, true},
		{"active, normal frame", sec(0), sec(0.1), sec(-3), 100 * time.Millisecond, false},
		{"active, stalled", sec(0), sec(5), sec(-3), 5 * time.Second, true},
		{"idle at start, no new demand", sec(0), sec(60), sec(-20), 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lag, slow := frameLag(tc.start, tc.done, tc.ld)
			if lag != tc.wantLag || slow != tc.wantSlow {
				t.Fatalf("frameLag = %v, %v; want %v, %v", lag, slow, tc.wantLag, tc.wantSlow)
			}
		})
	}
}

package subproc

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"sync/atomic"
	"time"
)

// Wire protocol used by PersistentChild and RunContinuousChildLoop.
//
// Config  (parent -> child on stdin, sent at startup and on reconfigure):
//
//	[4 bytes LE uint32: display index]
//
// Demand  (parent -> child on stdin, sent while frames are being requested):
//
//	[4 bytes LE uint32: 0xFFFFFFFF]
//
// Frames  (child -> parent on stdout, continuous stream):
//
//	[4 bytes LE uint32: payload length] [payload: JPEG bytes]

// demandMsg is sent in place of a display index to tell the child that frames
// are being requested. No display index can be this large.
const demandMsg uint32 = 0xFFFFFFFF

// IdleTimeout is how long the child keeps capturing after the last demand
// message. After that it sleeps until the next one, so a machine nobody is
// requesting screenshots from does no capture or encode work.
const IdleTimeout = 10 * time.Second

// DefaultMaxFPS is the capture rate cap used when none is configured.
const DefaultMaxFPS = 10

// slowFrameThreshold is how long the parent waits for a frame from an
// active child before reporting it as slow.
const slowFrameThreshold = 800 * time.Millisecond

// frameLag reports how long the parent waited for a frame that arrived at
// done, after it started waiting at start, and whether that wait was slow.
// lastDemand is the last demand message sent, read when the frame arrived.
//
// Only time the child was expected to be capturing counts. While it is idle,
// no frames arrive, and the wait ends only when a request wakes it, which
// updates lastDemand. So if lastDemand is after start, the child was woken
// mid-wait and the lag is measured from that wake-up. Otherwise it is measured
// from start, but only if the child was still active then.
func frameLag(start, done, lastDemand time.Time) (time.Duration, bool) {
	from := start
	if lastDemand.After(start) {
		from = lastDemand
	} else if start.Sub(lastDemand) >= IdleTimeout {
		return 0, false
	}
	lag := done.Sub(from)
	return lag, lag > slowFrameThreshold
}

func writeConfig(w io.Writer, displayIndex uint32) error {
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], displayIndex)
	_, err := w.Write(buf[:])
	return err
}

func readConfig(r io.Reader) (uint32, error) {
	var buf [4]byte
	if _, err := io.ReadFull(r, buf[:]); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(buf[:]), nil
}

func writeFrame(w io.Writer, data []byte) error {
	var header [4]byte
	binary.LittleEndian.PutUint32(header[:], uint32(len(data)))
	if _, err := w.Write(header[:]); err != nil {
		return err
	}
	_, err := w.Write(data)
	return err
}

func readFrame(r io.Reader) ([]byte, error) {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, err
	}
	length := binary.LittleEndian.Uint32(header[:])
	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return nil, err
	}
	return payload, nil
}

// RunContinuousChildLoop reads an initial config from stdin, then calls capture
// and writes JPEG frames to stdout, at most maxFPS times a second. It watches
// stdin for config updates (display index changes), demand messages, and EOF
// (shutdown signal from parent). It captures only while demand messages keep
// arriving: after IdleTimeout without one, it sleeps until the next.
func RunContinuousChildLoop(maxFPS float64, capture func(displayIndex uint32, buf *bytes.Buffer) ([]byte, error)) error {
	return runContinuousChildLoop(os.Stdin, os.Stdout, maxFPS, IdleTimeout, capture)
}

func runContinuousChildLoop(in io.Reader, out io.Writer, maxFPS float64, idleTimeout time.Duration, capture func(displayIndex uint32, buf *bytes.Buffer) ([]byte, error)) error {
	if maxFPS <= 0 {
		maxFPS = DefaultMaxFPS
	}
	displayIndex, err := readConfig(in)
	if err != nil {
		return fmt.Errorf("reading initial config: %w", err)
	}
	var currentDisplay atomic.Uint32
	currentDisplay.Store(displayIndex)

	// The parent waits for a first frame at startup, so start out active.
	var lastDemand atomic.Int64
	lastDemand.Store(time.Now().UnixNano())
	wake := make(chan struct{}, 1)

	// Watch stdin for config updates, demand messages and EOF.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			msg, err := readConfig(in)
			if err != nil {
				return // EOF or broken pipe -> parent wants us to exit
			}
			if msg == demandMsg {
				lastDemand.Store(time.Now().UnixNano())
				select {
				case wake <- struct{}{}:
				default:
				}
				continue
			}
			currentDisplay.Store(msg)
		}
	}()

	ticker := time.NewTicker(time.Duration(float64(time.Second) / maxFPS))
	defer ticker.Stop()

	var buf bytes.Buffer
	for {
		select {
		case <-done:
			return nil
		default:
		}
		// Nobody has asked for a frame recently: sleep until someone does.
		// This is a loop because wake can hold a token left over from a demand
		// that arrived while we were active; that alone should not trigger a
		// capture.
		for time.Since(time.Unix(0, lastDemand.Load())) > idleTimeout {
			select {
			case <-done:
				return nil
			case <-wake:
			}
		}
		data, capErr := capture(currentDisplay.Load(), &buf)
		if capErr != nil {
			// Fall through to the ticker wait: retrying at once spins a CPU core
			// for as long as capture keeps failing (e.g. at the lock screen).
			fmt.Fprintf(os.Stderr, "capture error: %v\n", capErr)
		} else if err := writeFrame(out, data); err != nil {
			return fmt.Errorf("writing frame: %w", err)
		}
		select {
		case <-done:
			return nil
		case <-ticker.C:
		}
	}
}

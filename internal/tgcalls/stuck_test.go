package tgcalls

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gotd/log"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// speak writes audio to a track, whether or not it is connected yet, until the test ends.
func speak(t *testing.T, track *webrtc.TrackLocalStaticRTP, ssrc uint32) {
	ctx, cancel := context.WithCancel(context.Background())
	var speaking sync.WaitGroup
	speaking.Go(func() {
		packet := rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 111, SSRC: ssrc}, Payload: []byte{1, 2, 3}}
		for ctx.Err() == nil {
			_ = track.WriteRTP(&packet)
			packet.SequenceNumber++
			time.Sleep(2 * time.Millisecond)
		}
	})
	t.Cleanup(func() { cancel(); speaking.Wait() })
}

// closes fails the test when the connection does not close in time.
func closes(t *testing.T, c *Conn) {
	t.Helper()
	closed := make(chan struct{})
	go func() { defer close(closed); _ = c.Close() }()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("the connection did not close")
	}
}

func TestAudioRightAfterTheAnswerIsHeard(t *testing.T) {
	for name, calling := range map[string]bool{"called": false, "calling": true} {
		t.Run(name, func(t *testing.T) {
			caller, callee, link := virtualCall(t)
			listener, speaker := callee, caller
			if calling {
				listener, speaker = caller, callee
			}

			// A request to Telegram returns only some time after the peer has got its content.
			asSent := func(payload []byte) []byte { return payload }
			link(speaker, listener, asSent)
			link(listener, speaker, asSent)
			send := listener.emit
			listener.emit = func(payload []byte) {
				send(payload)
				time.Sleep(50 * time.Millisecond)
			}

			// The peer speaks from the moment its audio is agreed.
			for _, c := range []*Conn{caller, callee} {
				if err := c.open(nil); err != nil {
					t.Fatal(err)
				}
			}
			defer closes(t, speaker)
			heard := make(chan struct{})
			listener.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
				go func() {
					if _, _, err := track.ReadRTP(); err == nil {
						close(heard)
					}
				}()
			})
			speak(t, speaker.AudioTrack(), speaker.AudioSSRC())
			if err := caller.start(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-heard:
			case <-time.After(10 * time.Second):
				t.Error("no audio arrived")
			}
			closes(t, listener)
		})
	}
}

func TestAnUnannouncedStreamDoesNotKeepTheCallOpen(t *testing.T) {
	caller, callee, link := virtualCall(t)
	asSent := func(payload []byte) []byte { return payload }
	link(caller, callee, asSent)
	link(callee, caller, asSent)
	for _, c := range []*Conn{caller, callee} {
		if err := c.open(nil); err != nil {
			t.Fatal(err)
		}
	}
	agreed := make(chan struct{})
	callee.OnTrack(func(*webrtc.TrackRemote, *webrtc.RTPReceiver) { close(agreed) })
	if err := caller.start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-agreed:
	case <-time.After(10 * time.Second):
		t.Fatal("not connected")
	}

	// The caller sends a second stream it never offered.
	track, err := webrtc.NewTrackLocalStaticRTP(audioCodec(), "other", "other")
	if err != nil {
		t.Fatal(err)
	}
	other := caller.AudioSSRC() + 1
	caller.sendTrack(track, other, 111)
	speak(t, track, other)
	time.Sleep(100 * time.Millisecond)

	callee.closeTimeout = 100 * time.Millisecond
	closes(t, callee)
	closes(t, caller)
}

func TestClosingDoesNotWaitForTelegram(t *testing.T) {
	// The first candidate's request to Telegram gets no answer.
	asked := make(chan struct{}, maxSignalingMessages)
	server := &fakeServer{signal: func(ctx context.Context) error {
		asked <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}}
	c := newTestClient(server)
	conn, err := c.startCall(newCallState(false), bytes.Repeat([]byte{7}, keySize), nil)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-asked:
	case <-time.After(5 * time.Second):
		t.Fatal("no candidate was sent")
	}
	closes(t, conn)
}

// lockWatcher is a logger that notes whether a connection's lock can be had while a
// candidate is handled. Others may hold it for a moment; the handler would keep it.
type lockWatcher struct {
	conn *Conn
	free []bool
}

func (*lockWatcher) Enabled(context.Context, log.Level) bool { return true }

func (w *lockWatcher) Log(_ context.Context, _ log.Level, msg string, _ ...log.Attr) {
	if !strings.HasPrefix(msg, "Skip remote candidate") {
		return
	}
	free := false
	for deadline := time.Now().Add(time.Second); !free && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		free = w.conn.mu.TryLock()
	}
	if free {
		w.conn.mu.Unlock()
	}
	w.free = append(w.free, free)
}

func TestCandidatesAreAddedWithoutTheLock(t *testing.T) {
	// While a transport closes, pion makes a new candidate wait for the state callback, and the
	// callback waits for the connection's lock.
	_, c, _ := virtualCall(t)
	watcher := &lockWatcher{conn: c}
	c.log = log.For(watcher)
	c.emit = func([]byte) {}
	if err := c.open(nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closes(t, c) })

	// One candidate comes before the peer's setup, one after it.
	candidate := mustMarshal(t, candidatesMessage{Type: typeCandidates, Candidates: []candidateDescription{{SdpString: "broken"}}})
	if err := c.onSignal(candidate); err != nil {
		t.Fatal(err)
	}
	if err := c.onSignal(mustMarshal(t, initialSetupMessage{Type: typeInitialSetup, Ufrag: "ufrag", Pwd: "a password of enough length"})); err != nil {
		t.Fatal(err)
	}
	if err := c.onSignal(candidate); err != nil {
		t.Fatal(err)
	}
	if len(watcher.free) != 2 || !watcher.free[0] || !watcher.free[1] {
		t.Fatalf("lock free for each candidate: %v", watcher.free)
	}
}

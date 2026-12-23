package sessionbus

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/zhimoe/mote/internal/protocol"
)

func TestBusPublishReplayClearAndRace(t *testing.T) {
	bus := New(t.Context(), nil)
	sess := bus.For("s1")

	ev1 := sess.Publish(protocol.Event{Type: protocol.EventTextDelta, Payload: map[string]any{"text": "hi"}})
	ev2 := sess.Publish(protocol.Event{Type: protocol.EventDone})
	if ev1.Seq <= 0 || ev2.Seq != ev1.Seq+1 {
		t.Fatalf("unexpected seqs: %d, %d", ev1.Seq, ev2.Seq)
	}

	ch, replay, resync, _, unsub := sess.Subscribe(ev1.Seq)
	defer unsub()
	if resync {
		t.Fatal("unexpected resync for recent cursor")
	}
	if len(replay) != 1 || replay[0].Seq != ev2.Seq {
		t.Fatalf("replay = %+v, want [seq=%d]", replay, ev2.Seq)
	}

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 25 {
				sess.Publish(protocol.Event{Type: protocol.EventNotice, Payload: map[string]any{"message": "ping"}})
			}
		})
	}
	wg.Wait()

	// Bus.Clear must close subscriber channels promptly so streaming goroutines exit.
	closed := make(chan struct{})
	go func() {
		for range ch {
		}
		close(closed)
	}()
	bus.Clear()

	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Bus.Clear did not close active subscriber channel")
	}
}

func TestBusCloseSessionBusy(t *testing.T) {
	bus := New(t.Context(), nil)
	sess := bus.For("s-busy")
	_, cancel := context.WithCancel(t.Context())
	defer cancel()
	sess.Lock()
	sess.SetTurnLocked("t1", cancel)
	sess.Unlock()
	if err := bus.CloseSession("s-busy", nil); !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("CloseSession on busy session = %v, want ErrSessionBusy", err)
	}
	sess.Lock()
	sess.ClearTurnLocked()
	sess.Unlock()
	if err := bus.CloseSession("s-busy", nil); err != nil {
		t.Fatalf("CloseSession after EndTurn = %v", err)
	}
}

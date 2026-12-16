package sensor

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jarrodb/ritesh/server/link"
	"go.uber.org/goleak"
)

// The hub attaches, detaches, types, and resizes as fast as it can while the
// program prints, and the sensor keeps every frame in order and answers the
// last attachment. Run with -race.
func TestChurnAttachDetachInputOutput(t *testing.T) {
	before := goleak.IgnoreCurrent()
	prog := newWireProg()
	g := newRig(t, &tape{}, prog)
	h := g.connect()
	h.next(link.TypeSessions)

	h.send(link.TypeOpen, link.Open{SID: "s1", Att: 1, Program: "p", Owner: "alice", Tenant: "tj", Cols: 80, Rows: 24, Expires: g.soon})

	// One goroutine reads, as a hub's reader does; only it uses rx.
	type frame struct {
		typ string
		att uint64
		d   string
	}
	got := make(chan frame, 4096)
	readErr := make(chan error, 1)
	go func() {
		defer close(got)
		for {
			_, data, err := h.ws.Read(t.Context())
			if err != nil {
				readErr <- err
				return
			}
			f, err := h.rx.Open(data)
			if err != nil {
				readErr <- fmt.Errorf("out of order or forged: %w", err)
				return
			}
			fr := frame{typ: f.Type}
			switch f.Type {
			case link.TypeOutput:
				o, _ := link.Decode[link.Output](f)
				fr.att, fr.d = o.Att, string(o.Data)
			case link.TypeState:
				st, _ := link.Decode[link.State](f)
				fr.att, fr.d = st.Att, st.State
			}
			got <- fr
		}
	}()

	// The program prints while the hub churns: bounded, so the frames this
	// test reads only at the end fit in got and never hold the link back.
	var wg sync.WaitGroup
	stopPrint := make(chan struct{})
	wg.Go(func() {
		for i := range 1000 {
			select {
			case <-stopPrint:
				return
			case prog.out <- fmt.Appendf(nil, "line %d\r\n", i):
			}
		}
	})
	const cycles = 40
	att := uint64(1)
	for c := range cycles {
		for k := range 5 {
			h.send(link.TypeInput, link.Input{SID: "s1", Att: att, Data: fmt.Appendf(nil, "k%d.%d;", c, k)})
		}
		h.send(link.TypeResize, link.Resize{SID: "s1", Att: att, Cols: 60 + c, Rows: 20})
		h.send(link.TypeDetach, link.Detach{SID: "s1", Att: att})
		att++
		h.send(link.TypeAttach, link.Attach{SID: "s1", Att: att, Owner: "alice", Tenant: "tj", Cols: 80, Rows: 24})
	}
	close(stopPrint)
	wg.Wait()
	// The last attachment gets what is typed into it.
	h.send(link.TypeInput, link.Input{SID: "s1", Att: att, Data: []byte("MARKER;")})
	deadline := time.After(20 * time.Second)
	var seen bytes.Buffer
	for !strings.Contains(seen.String(), "MARKER;") {
		select {
		case f, ok := <-got:
			if !ok {
				t.Fatalf("the link ended: %v", <-readErr)
			}
			if f.typ == link.TypeOutput && f.att == att {
				seen.WriteString(f.d)
			}
		case <-deadline:
			t.Fatalf("no echo of the marker; last attachment saw %d bytes", seen.Len())
		}
	}

	// Ending: the hub goes, then the sensor; nothing of the link remains.
	h.send(link.TypeKill, link.Kill{SID: "s1"})
	close(h.end)
	_ = h.ws.Close(websocket.StatusNormalClosure, "done")
	g.cancel()
	<-g.done
	for range got {
	}
	g.srv.Close()
	goleak.VerifyNone(t, before)
}

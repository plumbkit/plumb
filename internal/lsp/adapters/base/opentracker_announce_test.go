package base_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"
	"testing"

	"github.com/plumbkit/plumb/internal/lsp/adapters/base"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
)

// The adapter tells its subscribers about every didOpen and didClose it sends, and
// only about those: the diagnostics cache learns from them which empty publish is a
// server's answer to a close, and a close it was told of that was never sent would
// leave an answer owed that never comes. Callers share one open of a document, so the
// events cannot be the callers' own calls; they are the notifications on the wire.

// eventLog subscribes to an adapter and records each document event with the number
// of notifications already on the wire when it was announced, so the order of the
// announcement and the send is part of what is compared: "opened@0" is an open heard
// of before anything was sent.
type eventLog struct {
	mu     sync.Mutex
	events []string
}

func newEventLog(t *testing.T, ad *base.Adapter, conn *stubCaller) *eventLog {
	t.Helper()
	l := &eventLog{}
	unsubscribe := ad.Subscribe(func(method string, params json.RawMessage) {
		var name string
		switch method {
		case protocol.MethodPlumbDocumentOpened:
			name = "opened"
		case protocol.MethodPlumbDocumentClosed:
			name = "closed"
		default:
			return
		}
		var p protocol.DocumentEventParams
		if err := json.Unmarshal(params, &p); err != nil {
			t.Errorf("document event params %s: %v", params, err)
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		l.events = append(l.events, fmt.Sprintf("%s@%d", name, len(conn.sent())))
	})
	t.Cleanup(unsubscribe)
	return l
}

func (l *eventLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

func TestAdapter_AnnouncesExactlyTheDocumentNotificationsItSends(t *testing.T) {
	ctx := context.Background()
	uri := writeTrackedDoc(t, "main.zig", "pub fn main() void {}\n")

	for _, tc := range []struct {
		name string
		run  func(t *testing.T, ad *base.Adapter, conn *stubCaller)
		want []string
	}{
		{
			// Two calls share one open: one didOpen and one didClose go out, so one of each
			// is announced. An announcement per caller would owe the server an answer to a
			// close it was never sent.
			name: "overlapping holders share one open and one close",
			run: func(t *testing.T, ad *base.Adapter, _ *stubCaller) {
				t.Helper()
				for range 2 {
					if err := ad.DidOpen(ctx, openParams(uri, "x")); err != nil {
						t.Fatal(err)
					}
				}
				for range 2 {
					if err := ad.DidClose(ctx, closeParams(uri)); err != nil {
						t.Fatal(err)
					}
				}
			},
			want: []string{"opened@0", "closed@1"},
		},
		{
			name: "a lazy open is announced once however often it is asked for",
			run: func(t *testing.T, ad *base.Adapter, _ *stubCaller) {
				t.Helper()
				tracker := base.NewOpenTracker(ad, "zig")
				for range 3 {
					if err := tracker.Ensure(ctx, uri); err != nil {
						t.Fatal(err)
					}
				}
			},
			want: []string{"opened@0"},
		},
		{
			name: "a request in flight opens the document and releasing it closes nothing",
			run: func(t *testing.T, ad *base.Adapter, _ *stubCaller) {
				t.Helper()
				release, err := base.NewOpenTracker(ad, "zig").Hold(ctx, uri)
				if err != nil {
					t.Fatal(err)
				}
				release()
			},
			want: []string{"opened@0"},
		},
		{
			name: "a copy left open is closed and opened again",
			run: func(t *testing.T, ad *base.Adapter, _ *stubCaller) {
				t.Helper()
				if err := base.NewOpenTracker(ad, "zig").Ensure(ctx, uri); err != nil {
					t.Fatal(err)
				}
				if err := ad.DidOpen(ctx, openParams(uri, "new")); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"opened@0", "closed@1", "opened@2"},
		},
		{
			name: "a document that changed on disk is closed",
			run: func(t *testing.T, ad *base.Adapter, _ *stubCaller) {
				t.Helper()
				tracker := base.NewOpenTracker(ad, "zig")
				if err := tracker.Ensure(ctx, uri); err != nil {
					t.Fatal(err)
				}
				tracker.Refresh(ctx, []protocol.FileEvent{{URI: uri, Type: protocol.FileChanged}})
			},
			want: []string{"opened@0", "closed@1"},
		},
		{
			// The transport finishes a write its caller gave up on, so the open may have
			// reached the server: it is announced, and so is the close the tracker sends to
			// undo it.
			name: "a refused open is closed again",
			run: func(_ *testing.T, ad *base.Adapter, conn *stubCaller) {
				conn.mu.Lock()
				conn.notifyErr = errTransport
				conn.mu.Unlock()
				_ = ad.DidOpen(ctx, openParams(uri, "x"))
			},
			want: []string{"opened@0", "closed@1"},
		},
		{
			name: "a close for a document nobody tracks still goes out and is announced",
			run: func(t *testing.T, ad *base.Adapter, _ *stubCaller) {
				t.Helper()
				if err := ad.DidClose(ctx, closeParams(uri)); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"closed@0"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &stubCaller{}
			ad := base.New(conn, "stubls")
			log := newEventLog(t, ad, conn)

			tc.run(t, ad, conn)

			if got := log.snapshot(); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("announced %q, want %q", got, tc.want)
			}
		})
	}
}

// The events are the adapter's own: they must not reach the server.
func TestAdapter_DocumentEventsNeverCrossTheWire(t *testing.T) {
	conn := &stubCaller{}
	ad := base.New(conn, "stubls")
	uri := writeTrackedDoc(t, "main.zig", "pub fn main() void {}\n")

	if err := ad.DidOpen(context.Background(), openParams(uri, "x")); err != nil {
		t.Fatal(err)
	}
	if err := ad.DidClose(context.Background(), closeParams(uri)); err != nil {
		t.Fatal(err)
	}

	for _, r := range conn.sent() {
		if r.method != protocol.MethodDidOpen && r.method != protocol.MethodDidClose {
			t.Errorf("sent %q to the server, want only didOpen and didClose", r.method)
		}
	}
}

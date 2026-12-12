package base_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/plumbkit/plumb/internal/lsp"
	"github.com/plumbkit/plumb/internal/lsp/adapters/base"
	"github.com/plumbkit/plumb/internal/lsp/protocol"
	"github.com/plumbkit/plumb/internal/paths"
)

// languageOfExtension is a languageId function of the kind typescript-language-server
// needs: one language per extension.
func languageOfExtension(uri string) string {
	return strings.TrimPrefix(filepath.Ext(uri), ".")
}

// TestLazyAdapter_ExportsExactlyTheLSPClientSurface is the guard that
// TestExportedSurface_IsExactlyLSPClient is for base.Adapter: what a LazyAdapter
// exports is promoted into pyright and typescript, and plumb resolves optional
// capabilities structurally, so a method beyond lsp.Client would switch one on in both.
func TestLazyAdapter_ExportsExactlyTheLSPClientSurface(t *testing.T) {
	adapterType := reflect.TypeOf((*base.LazyAdapter)(nil))
	clientType := reflect.TypeOf((*lsp.Client)(nil)).Elem()

	want := make(map[string]bool, clientType.NumMethod())
	for i := range clientType.NumMethod() {
		want[clientType.Method(i).Name] = true
	}
	for i := range adapterType.NumMethod() {
		if name := adapterType.Method(i).Name; !want[name] {
			t.Errorf("*base.LazyAdapter exports %s, which is not an lsp.Client method — "+
				"it would be promoted into every adapter that embeds it", name)
		}
	}
	if got, wantN := adapterType.NumMethod(), clientType.NumMethod(); got != wantN {
		t.Fatalf("*base.LazyAdapter exports %d methods, want exactly the %d of lsp.Client", got, wantN)
	}
}

// TestLazyAdapter_OpensItsDocumentAndDropsItWhenTheFileChanges pins the lifetime of
// the copy a request opens: it is opened once however many requests follow, it stays
// open (the server answers from it), and a change on disk closes it so the next request
// reopens it with the new text.
func TestLazyAdapter_OpensItsDocumentAndDropsItWhenTheFileChanges(t *testing.T) {
	conn := &stubCaller{}
	ad := base.NewLazyAdapter(conn, "stubls", languageOfExtension)
	uri := writeTrackedDoc(t, "doc.zz", "one\n")
	ctx := context.Background()
	query := func() {
		t.Helper()
		if _, err := ad.DocumentSymbols(ctx, protocol.DocumentSymbolParams{TextDocument: protocol.TextDocumentIdentifier{URI: uri}}); err != nil {
			t.Fatalf("DocumentSymbols = %v", err)
		}
	}

	query()
	query()
	if opened := openedDocs(t, conn); len(opened) != 1 {
		t.Fatalf("sent %d didOpen for two requests, want 1: the copy a request opens is kept", len(opened))
	}

	if err := os.WriteFile(paths.URIToPath(uri), []byte("two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ad.DidChangeWatchedFiles(ctx, protocol.DidChangeWatchedFilesParams{
		Changes: []protocol.FileEvent{{URI: uri, Type: protocol.FileChanged}},
	}); err != nil {
		t.Fatalf("DidChangeWatchedFiles = %v", err)
	}
	if closed := closedURIs(t, conn); len(closed) != 1 || closed[0] != uri {
		t.Fatalf("closed %v after the file changed, want the document closed once", closed)
	}

	query()
	opened := openedDocs(t, conn)
	if len(opened) != 2 || opened[1].Text != "two\n" {
		t.Fatalf("didOpen after the change = %#v, want a second open carrying the new text", opened)
	}
}

// TestLazyAdapter_NamesEachDocumentsLanguageFromItsURI is what typescript needs and a
// single constant cannot give it: .ts, .tsx and .js are different languages to the
// server, and the one adapter serves all of them.
func TestLazyAdapter_NamesEachDocumentsLanguageFromItsURI(t *testing.T) {
	conn := &stubCaller{}
	ad := base.NewLazyAdapter(conn, "stubls", languageOfExtension)
	for _, name := range []string{"a.aa", "b.bb"} {
		uri := writeTrackedDoc(t, name, "x\n")
		if _, err := ad.DocumentSymbols(context.Background(), protocol.DocumentSymbolParams{TextDocument: protocol.TextDocumentIdentifier{URI: uri}}); err != nil {
			t.Fatalf("DocumentSymbols(%s) = %v", name, err)
		}
	}

	opened := openedDocs(t, conn)
	if len(opened) != 2 || opened[0].LanguageID != "aa" || opened[1].LanguageID != "bb" {
		t.Fatalf("didOpen languageIds = %#v, want aa then bb", opened)
	}
}

// TestLazyAdapter_ARequestForAnUnreadableDocumentNeverReachesTheServer pins the failure
// of the open that precedes the request: the labelled error, with its cause, and no
// request sent for a document the server was never given.
func TestLazyAdapter_ARequestForAnUnreadableDocumentNeverReachesTheServer(t *testing.T) {
	conn := &stubCaller{}
	ad := base.NewLazyAdapter(conn, "stubls", languageOfExtension)
	missing := paths.PathToURI(filepath.Join(t.TempDir(), "absent.zz"))

	_, err := ad.References(context.Background(), protocol.ReferenceParams{TextDocument: protocol.TextDocumentIdentifier{URI: missing}})

	if want := "stubls open " + missing + ": "; err == nil || !strings.HasPrefix(err.Error(), want) {
		t.Fatalf("References = %v, want an error beginning %q", err, want)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("error %q does not unwrap to fs.ErrNotExist", err)
	}
	if got := len(conn.sent()); got != 0 {
		t.Errorf("sent %d messages for a document that could not be opened, want none", got)
	}
}

// TestOpenTrackerFor_OverridesTheCallersLanguageIDPerDocument is the same rule for a
// document a caller opens itself (find_references does): the tracker's languageId for
// that document replaces whatever the caller guessed.
func TestOpenTrackerFor_OverridesTheCallersLanguageIDPerDocument(t *testing.T) {
	conn := &stubCaller{}
	ad := base.NewLazyAdapter(conn, "stubls", languageOfExtension)
	uri := writeTrackedDoc(t, "c.cc", "x\n")

	if err := ad.DidOpen(context.Background(), protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri, LanguageID: "plaintext", Version: 1, Text: "x\n"},
	}); err != nil {
		t.Fatalf("DidOpen = %v", err)
	}

	if opened := openedDocs(t, conn); len(opened) != 1 || opened[0].LanguageID != "cc" {
		t.Fatalf("didOpen languageId = %#v, want cc: the tracker names the language, not the caller", opened)
	}
}

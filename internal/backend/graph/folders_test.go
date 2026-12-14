package graphbackend_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/MakersLab-ai/m365cli/internal/backend"
	graphbackend "github.com/MakersLab-ai/m365cli/internal/backend/graph"
	"github.com/MakersLab-ai/m365cli/internal/config"
	"github.com/MakersLab-ai/m365cli/internal/graph"
	"github.com/MakersLab-ai/m365cli/internal/mail"
)

// fakeMailbox is a small Graph mailbox: a three-level folder tree with paging
// on the top level and on one child level, one hidden folder, and an ambiguous
// pair of siblings. It fails the test on ANY delete — DELETE verb or a
// permanentDelete action — because this CLI must never remove mail.
type fakeMailbox struct {
	t     *testing.T
	srv   *httptest.Server
	mu    sync.Mutex
	calls []string // "METHOD path?query"
	moves []string // destinationId of each move
}

func newFakeMailbox(t *testing.T) *fakeMailbox {
	t.Helper()
	f := &fakeMailbox{t: t}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeMailbox) backend(cfg *config.Config) backend.Backend {
	c := graph.New(cfg, fakeToken{})
	c.BaseURL = f.srv.URL
	return graphbackend.New(c)
}

func (f *fakeMailbox) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

const sel = "id,displayName,parentFolderId,childFolderCount,totalItemCount,unreadItemCount,isHidden"

func folderJSON(id, name, parent string, children int, hidden bool) map[string]any {
	return map[string]any{"id": id, "displayName": name, "parentFolderId": parent,
		"childFolderCount": children, "totalItemCount": 3, "unreadItemCount": 1, "isHidden": hidden}
}

func (f *fakeMailbox) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.calls = append(f.calls, r.Method+" "+r.URL.RequestURI())
	f.mu.Unlock()

	if r.Method == http.MethodDelete || strings.Contains(strings.ToLower(r.URL.Path), "permanentdelete") {
		f.t.Errorf("mail must never be deleted, got %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusTeapot)
		return
	}
	prefix := "/users/" + mbx + "/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		f.t.Errorf("request outside the mailbox: %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
		return
	}
	p := strings.TrimPrefix(r.URL.Path, prefix)
	q := r.URL.Query()
	root := "msgroot"
	next := func(path string) string { return f.srv.URL + prefix + path }

	write := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	page := func(items []map[string]any, nextLink string) {
		out := map[string]any{"value": items}
		if nextLink != "" {
			out["@odata.nextLink"] = nextLink
		}
		write(out)
	}

	switch {
	// well-known lookups (Graph v1.0 has no wellKnownName property)
	case p == "mailFolders/inbox" && q.Get("$select") == "id":
		write(map[string]any{"id": "inb"})
	case p == "mailFolders/sentitems" && q.Get("$select") == "id":
		write(map[string]any{"id": "snt"})
	case p == "mailFolders/deleteditems" && q.Get("$select") == "id":
		write(map[string]any{"id": "del"})
	case strings.HasPrefix(p, "mailFolders/") && !strings.Contains(strings.TrimPrefix(p, "mailFolders/"), "/") && q.Get("$select") == "id":
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"ErrorFolderNotFound"}}`))

	// top level, two pages
	case p == "mailFolders" && q.Get("$skiptoken") == "":
		if q.Get("$select") != sel {
			f.t.Errorf("top level $select = %q", q.Get("$select"))
		}
		page([]map[string]any{folderJSON("inb", "Posteingang", root, 2, false), folderJSON("snt", "Gesendete Elemente", root, 0, false)},
			next("mailFolders?$skiptoken=2"))
	case p == "mailFolders" && q.Get("$skiptoken") == "2":
		page([]map[string]any{folderJSON("del", "Gelöschte Elemente", root, 0, false),
			folderJSON("hid", "Versteckt", root, 0, true),
			folderJSON("kun", "Kunden", root, 2, false)}, "")

	// second and third level; one child level pages too
	case p == "mailFolders/inb/childFolders":
		page([]map[string]any{folderJSON("p1", "Projekte", "inb", 2, false), folderJSON("ik", "Kunden", "inb", 0, false)}, "")
	case p == "mailFolders/p1/childFolders" && q.Get("$skiptoken") == "":
		page([]map[string]any{folderJSON("p26", "2026", "p1", 0, false)}, next("mailFolders/p1/childFolders?$skiptoken=1"))
	case p == "mailFolders/p1/childFolders" && q.Get("$skiptoken") == "1":
		page([]map[string]any{folderJSON("p27", "2027", "p1", 0, false)}, "")
	case p == "mailFolders/kun/childFolders":
		page([]map[string]any{folderJSON("abA", "Ablage", "kun", 0, false), folderJSON("abB", "ablage", "kun", 0, false)}, "")

	case strings.HasPrefix(p, "mailFolders/") && strings.HasSuffix(p, "/messages"):
		write(map[string]any{"value": []map[string]any{{"id": "m1", "subject": "hi"}}})
	case p == "messages":
		write(map[string]any{"value": []map[string]any{{"id": "m1", "subject": "hi"}}})

	case p == "messages/m1/move" && r.Method == http.MethodPost:
		body, _ := io.ReadAll(r.Body)
		var in struct {
			DestinationID string `json:"destinationId"`
		}
		_ = json.Unmarshal(body, &in)
		f.mu.Lock()
		f.moves = append(f.moves, in.DestinationID)
		f.mu.Unlock()
		write(map[string]any{"id": "m1-new", "parentFolderId": in.DestinationID, "subject": "hi"})
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL.RequestURI())
		w.WriteHeader(http.StatusNotFound)
	}
}

func allowCfg() *config.Config { return &config.Config{AllowedMailboxes: []string{mbx}} }

func TestFoldersWalksEveryLevelAndPage(t *testing.T) {
	f := newFakeMailbox(t)
	raw, err := f.backend(allowCfg()).Mail().Folders(context.Background(), mbx)
	if err != nil {
		t.Fatal(err)
	}
	var got []mail.Folder
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	paths := map[string]mail.Folder{}
	var order []string
	for _, fo := range got {
		paths[fo.Path] = fo
		order = append(order, fo.Path)
	}
	want := []string{
		"Posteingang", "Posteingang/Projekte", "Posteingang/Projekte/2026", "Posteingang/Projekte/2027",
		"Posteingang/Kunden", "Gesendete Elemente", "Gelöschte Elemente", "Kunden", "Kunden/Ablage", "Kunden/ablage",
	}
	if strings.Join(order, "|") != strings.Join(want, "|") {
		t.Fatalf("tree order\n got %v\nwant %v", order, want)
	}
	if _, ok := paths["Versteckt"]; ok {
		t.Fatal("hidden folder must be left out")
	}
	if paths["Posteingang"].WellKnownName != "inbox" || paths["Gelöschte Elemente"].WellKnownName != "deleteditems" {
		t.Fatalf("well-known names missing: %+v", paths)
	}
	if fo := paths["Posteingang/Projekte/2026"]; fo.ParentFolderID != "p1" || fo.TotalItemCount != 3 || fo.UnreadItemCount != 1 {
		t.Fatalf("folder fields: %+v", fo)
	}
}

func TestListAndSearchWithFolder(t *testing.T) {
	f := newFakeMailbox(t)
	be := f.backend(allowCfg()).Mail()
	ctx := context.Background()

	if _, err := be.List(ctx, mbx, backend.ListOpts{Max: 5, Folder: "inbox"}); err != nil {
		t.Fatal(err)
	}
	if _, err := be.List(ctx, mbx, backend.ListOpts{Max: 5, Folder: "Inbox/Projekte/2026"}); err != nil {
		t.Fatal(err)
	}
	if _, err := be.Search(ctx, mbx, backend.SearchOpts{Query: "rechnung", Max: 5, Folder: "p27"}); err != nil {
		t.Fatal(err)
	}
	if _, err := be.List(ctx, mbx, backend.ListOpts{Max: 5}); err != nil {
		t.Fatal(err)
	}
	var reads []string
	for _, c := range f.requests() {
		if strings.Contains(c, "/messages") {
			reads = append(reads, c)
		}
	}
	want := []string{
		"GET /users/" + mbx + "/mailFolders/inbox/messages?$top=5&$select=id,subject,from,receivedDateTime,isRead",
		"GET /users/" + mbx + "/mailFolders/p26/messages?$top=5&$select=id,subject,from,receivedDateTime,isRead",
		"GET /users/" + mbx + "/mailFolders/p27/messages?$search=%22rechnung%22&$top=5&$select=id,subject,from,receivedDateTime,isRead",
		// no --folder: the mailbox-wide listing, byte-for-byte as before
		"GET /users/" + mbx + "/messages?$top=5&$select=id,subject,from,receivedDateTime,isRead",
	}
	if strings.Join(reads, "\n") != strings.Join(want, "\n") {
		t.Fatalf("message reads\n got %v\nwant %v", reads, want)
	}
}

func TestFolderPathAmbiguousOrMissing(t *testing.T) {
	f := newFakeMailbox(t)
	be := f.backend(allowCfg()).Mail()
	ctx := context.Background()

	_, err := be.List(ctx, mbx, backend.ListOpts{Max: 5, Folder: "Kunden/Ablage"})
	if err == nil || !strings.Contains(err.Error(), "ambiguous") || !strings.Contains(err.Error(), "abA") || !strings.Contains(err.Error(), "abB") {
		t.Fatalf("ambiguous path: err = %v", err)
	}
	_, err = be.Move(ctx, mbx, "m1", "Inbox/Nirgendwo")
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("missing path: err = %v", err)
	}
	if len(f.moves) != 0 {
		t.Fatalf("no move may happen on an unresolved target, got %v", f.moves)
	}
}

func TestMoveByWellKnownPathAndID(t *testing.T) {
	f := newFakeMailbox(t)
	be := f.backend(allowCfg()).Mail()
	ctx := context.Background()
	for _, dest := range []string{"deleteditems", "Posteingang/Projekte/2026", "p27"} {
		res, err := be.Move(ctx, mbx, "m1", dest)
		if err != nil {
			t.Fatalf("move to %q: %v", dest, err)
		}
		if res.ID != "m1-new" {
			t.Fatalf("move must report the NEW id, got %q", res.ID)
		}
	}
	if strings.Join(f.moves, ",") != "deleteditems,p26,p27" {
		t.Fatalf("destinationIds = %v", f.moves)
	}
}

func TestMoveRefusesRecoverableItemsAndSearchFolders(t *testing.T) {
	f := newFakeMailbox(t)
	be := f.backend(allowCfg()).Mail()
	for _, dest := range []string{
		"recoverableitemsdeletions", "RecoverableItemsPurges", "recoverableitemsroot",
		"recoverableitemsversions", "recoverableitemsdiscoveryholds", "searchfolders",
		"recoverableitemsroot/Deletions", "",
	} {
		if _, err := be.Move(context.Background(), mbx, "m1", dest); err == nil {
			t.Fatalf("move to %q must be refused", dest)
		}
	}
	if n := len(f.requests()); n != 0 {
		t.Fatalf("refused targets must fail before any request, got %v", f.requests())
	}
	// An id that points outside the visible tree (e.g. a recoverable items
	// folder id) cannot be resolved either.
	if _, err := be.Move(context.Background(), mbx, "m1", "AAMkRecoverableDeletionsId"); err == nil {
		t.Fatal("unknown folder id must be refused")
	}
	if len(f.moves) != 0 {
		t.Fatalf("no move expected, got %v", f.moves)
	}
}

func TestFoldersAndMoveEnforceAllowlist(t *testing.T) {
	f := newFakeMailbox(t)
	be := f.backend(allowCfg()).Mail()
	ctx := context.Background()
	const other = "boss@example.com"
	if _, err := be.Folders(ctx, other); err == nil {
		t.Fatal("folders on a mailbox outside allowed_mailboxes must fail")
	}
	if _, err := be.Move(ctx, other, "m1", "deleteditems"); err == nil {
		t.Fatal("move on a mailbox outside allowed_mailboxes must fail")
	}
	if _, err := be.List(ctx, other, backend.ListOpts{Max: 1, Folder: "Inbox/Projekte"}); err == nil {
		t.Fatal("list --folder on a mailbox outside allowed_mailboxes must fail")
	}
	if n := len(f.requests()); n != 0 {
		t.Fatalf("out-of-scope calls must not reach Graph, got %v", f.requests())
	}
}

package mail

import (
	"strings"
	"testing"
)

func sampleTree() []Folder {
	return BuildFolderPaths([]Folder{
		{ID: "inb", DisplayName: "Posteingang", WellKnownName: "inbox"},
		{ID: "p1", DisplayName: "Projekte", ParentFolderID: "inb"},
		{ID: "p26", DisplayName: "2026", ParentFolderID: "p1"},
		{ID: "snt", DisplayName: "Gesendete Elemente", WellKnownName: "sentitems"},
		{ID: "x1", DisplayName: "Kunden"},
		{ID: "x2", DisplayName: "Kunden", ParentFolderID: "inb"},
		{ID: "dup1", DisplayName: "Ablage", ParentFolderID: "x1"},
		{ID: "dup2", DisplayName: "ablage", ParentFolderID: "x1"},
	})
}

func TestBuildFolderPaths(t *testing.T) {
	got := map[string]string{}
	for _, f := range sampleTree() {
		got[f.ID] = f.Path
	}
	if got["p26"] != "Posteingang/Projekte/2026" {
		t.Fatalf("p26 path = %q", got["p26"])
	}
	if got["x1"] != "Kunden" || got["x2"] != "Posteingang/Kunden" {
		t.Fatalf("paths = %v", got)
	}
}

func TestResolveFolder(t *testing.T) {
	tree := sampleTree()
	cases := []struct {
		ref, wantID string
	}{
		{"p26", "p26"},                       // folder id
		{"Posteingang/Projekte/2026", "p26"}, // display path
		{"inbox/projekte/2026", "p26"},       // well-known alias for the first segment, case-insensitive
		{"/Inbox/Projekte/", "p1"},           // surrounding slashes ignored
		{"Kunden", "x1"},                     // top-level only, not the nested Kunden
		{"Inbox/Kunden", "x2"},
	}
	for _, c := range cases {
		f, err := ResolveFolder(tree, c.ref)
		if err != nil {
			t.Fatalf("ResolveFolder(%q): %v", c.ref, err)
		}
		if f.ID != c.wantID {
			t.Fatalf("ResolveFolder(%q) = %s, want %s", c.ref, f.ID, c.wantID)
		}
	}
}

func TestResolveFolderAmbiguousListsCandidates(t *testing.T) {
	_, err := ResolveFolder(sampleTree(), "Kunden/Ablage")
	if err == nil {
		t.Fatal("expected ambiguity error")
	}
	for _, want := range []string{"ambiguous", "dup1", "dup2"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q lacks %q", err, want)
		}
	}
}

func TestResolveFolderMissing(t *testing.T) {
	_, err := ResolveFolder(sampleTree(), "Inbox/Gibtsnicht")
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("err = %v", err)
	}
}

func TestClassifyFolderRef(t *testing.T) {
	for _, n := range []string{"inbox", "INBOX", "sentitems", "drafts", "deleteditems", "archive", "junkemail"} {
		if k, _ := ClassifyFolderRef(n); k != FolderWellKnown {
			t.Fatalf("%s should be well-known", n)
		}
	}
	for _, n := range []string{
		"recoverableitemsdeletions", "RecoverableItemsRoot", "recoverableitemspurges",
		"recoverableitemsversions", "recoverableitemsdiscoveryholds", "searchfolders",
		" SearchFolders ",
	} {
		k, err := ClassifyFolderRef(n)
		if k != FolderForbidden || err == nil {
			t.Fatalf("%q must be forbidden, got %v / %v", n, k, err)
		}
	}
	// a path whose first segment is a forbidden root is forbidden too
	if k, _ := ClassifyFolderRef("recoverableitemsroot/Deletions"); k != FolderForbidden {
		t.Fatal("path under recoverableitems must be forbidden")
	}
	if k, _ := ClassifyFolderRef("Inbox/Projekte"); k != FolderLookup {
		t.Fatal("paths need a tree lookup")
	}
	if k, _ := ClassifyFolderRef(""); k != FolderInvalid {
		t.Fatal("empty ref is invalid")
	}
}

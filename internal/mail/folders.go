package mail

import (
	"fmt"
	"sort"
	"strings"
)

// Folder is one mail folder of the visible folder tree (the subtree under the
// mailbox root that Outlook shows; hidden folders are left out). Path is the
// display path from the top, "/"-joined: "Posteingang/Projekte/2026".
type Folder struct {
	ID               string `json:"id"`
	DisplayName      string `json:"displayName"`
	Path             string `json:"path"`
	ParentFolderID   string `json:"parentFolderId,omitempty"`
	WellKnownName    string `json:"wellKnownName,omitempty"`
	TotalItemCount   int    `json:"totalItemCount"`
	UnreadItemCount  int    `json:"unreadItemCount"`
	ChildFolderCount int    `json:"childFolderCount"`
}

// WellKnownFolders are the standard folder names --folder and --to accept
// directly. They are language-independent (Graph resolves them per mailbox).
var WellKnownFolders = []string{"inbox", "sentitems", "drafts", "deleteditems", "archive", "junkemail"}

// FolderRefKind says how a --folder / --to value has to be handled.
type FolderRefKind int

const (
	FolderInvalid   FolderRefKind = iota // empty
	FolderWellKnown                      // a standard name, usable as-is
	FolderForbidden                      // recoverable items / search folders — never a target
	FolderLookup                         // a display path or a folder id: resolve against the tree
)

// ClassifyFolderRef sorts a user-supplied folder reference. Recoverable items
// (every recoverableitems* variant) and search folders are refused outright:
// moving there would be a hidden purge path or meaningless, and nothing in this
// CLI may delete mail. Paths and ids go to ResolveFolder, which only knows the
// visible tree — so an id pointing into those areas cannot be resolved either.
func ClassifyFolderRef(ref string) (FolderRefKind, error) {
	r := strings.Trim(strings.TrimSpace(ref), "/")
	if r == "" {
		return FolderInvalid, fmt.Errorf("folder reference is empty")
	}
	first := strings.ToLower(strings.SplitN(r, "/", 2)[0])
	if strings.HasPrefix(first, "recoverableitems") || first == "searchfolders" {
		return FolderForbidden, fmt.Errorf("folder %q is not allowed (recoverable items and search folders are off limits)", ref)
	}
	if !strings.Contains(r, "/") && isWellKnown(first) {
		return FolderWellKnown, nil
	}
	return FolderLookup, nil
}

func isWellKnown(name string) bool {
	for _, w := range WellKnownFolders {
		if w == name {
			return true
		}
	}
	return false
}

// BuildFolderPaths fills in Path for every folder from its ancestry. Input
// order is kept; a folder whose parent is not in the list is a top-level one.
func BuildFolderPaths(folders []Folder) []Folder {
	byID := make(map[string]*Folder, len(folders))
	for i := range folders {
		byID[folders[i].ID] = &folders[i]
	}
	var path func(f *Folder, depth int) string
	path = func(f *Folder, depth int) string {
		p, ok := byID[f.ParentFolderID]
		if !ok || depth > 64 {
			return f.DisplayName
		}
		return path(p, depth+1) + "/" + f.DisplayName
	}
	for i := range folders {
		folders[i].Path = path(&folders[i], 0)
	}
	return folders
}

// ResolveFolder finds exactly one folder for ref: an exact folder id, or a
// display path compared case-insensitively. The first path segment may also be
// the well-known name of a top-level folder ("inbox/Projekte" matches
// "Posteingang/Projekte"). No match or more than one is an error that names the
// candidates, so the caller never moves mail into a guessed folder.
func ResolveFolder(tree []Folder, ref string) (Folder, error) {
	for _, f := range tree {
		if f.ID == ref {
			return f, nil
		}
	}
	want := splitPath(ref)
	if len(want) == 0 {
		return Folder{}, fmt.Errorf("folder reference is empty")
	}
	byID := make(map[string]Folder, len(tree))
	for _, f := range tree {
		byID[f.ID] = f
	}
	var hits []Folder
	for _, f := range tree {
		if pathMatches(f, byID, want) {
			hits = append(hits, f)
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		return Folder{}, fmt.Errorf("folder %q not found (run `m365 mail folders` for the list)", ref)
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].ID < hits[j].ID })
	cands := make([]string, len(hits))
	for i, h := range hits {
		cands[i] = fmt.Sprintf("%s (id %s)", h.Path, h.ID)
	}
	return Folder{}, fmt.Errorf("folder %q is ambiguous, use the id: %s", ref, strings.Join(cands, "; "))
}

// pathMatches walks from f up to the top, comparing one segment per level.
func pathMatches(f Folder, byID map[string]Folder, want []string) bool {
	cur := f
	for i := len(want) - 1; i >= 0; i-- {
		seg := want[i]
		ok := strings.EqualFold(cur.DisplayName, seg) || (i == 0 && cur.WellKnownName != "" && strings.EqualFold(cur.WellKnownName, seg))
		if !ok {
			return false
		}
		parent, hasParent := byID[cur.ParentFolderID]
		if i == 0 {
			return !hasParent // the first segment must be a top-level folder
		}
		if !hasParent {
			return false
		}
		cur = parent
	}
	return false
}

func splitPath(ref string) []string {
	var out []string
	for _, s := range strings.Split(strings.TrimSpace(ref), "/") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

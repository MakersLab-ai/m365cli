package graphbackend

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/MakersLab-ai/m365cli/internal/backend"
	"github.com/MakersLab-ai/m365cli/internal/mail"
)

const folderSelect = "id,displayName,parentFolderId,childFolderCount,totalItemCount,unreadItemCount,isHidden"

// maxFolderDepth stops a runaway walk; Outlook trees are far shallower.
const maxFolderDepth = 32

type graphFolder struct {
	ID               string `json:"id"`
	DisplayName      string `json:"displayName"`
	ParentFolderID   string `json:"parentFolderId"`
	ChildFolderCount int    `json:"childFolderCount"`
	TotalItemCount   int    `json:"totalItemCount"`
	UnreadItemCount  int    `json:"unreadItemCount"`
	IsHidden         bool   `json:"isHidden"`
}

// Folders returns the whole visible folder tree as a JSON array.
func (m mailSvc) Folders(ctx context.Context, mailbox string) ([]byte, error) {
	tree, err := m.folderTree(ctx, mailbox)
	if err != nil {
		return nil, err
	}
	if tree == nil {
		tree = []mail.Folder{}
	}
	return json.Marshal(tree)
}

// folderTree walks mailFolders and every childFolders level, following
// @odata.nextLink on each. GET mailFolders only returns the top level and
// leaves hidden folders out; isHidden is checked as well in case a server
// returns them anyway. Recoverable items and search folders live outside this
// subtree, so they never appear — and therefore can never be resolved.
func (m mailSvc) folderTree(ctx context.Context, mailbox string) ([]mail.Folder, error) {
	wellKnown := m.wellKnownIDs(ctx, mailbox)
	var out []mail.Folder
	var walk func(suffix string, depth int) error
	walk = func(suffix string, depth int) error {
		if depth > maxFolderDepth {
			return fmt.Errorf("mail folder tree deeper than %d levels", maxFolderDepth)
		}
		for link := suffix; link != ""; {
			raw, err := m.c.GetPageForMailbox(ctx, mailbox, link)
			if err != nil {
				return err
			}
			var page struct {
				Value    []graphFolder `json:"value"`
				NextLink string        `json:"@odata.nextLink"`
			}
			if err := json.Unmarshal(raw, &page); err != nil {
				return fmt.Errorf("parse mail folders: %w", err)
			}
			for _, f := range page.Value {
				if f.IsHidden {
					continue
				}
				out = append(out, mail.Folder{
					ID: f.ID, DisplayName: f.DisplayName, ParentFolderID: f.ParentFolderID,
					WellKnownName: wellKnown[f.ID], TotalItemCount: f.TotalItemCount,
					UnreadItemCount: f.UnreadItemCount, ChildFolderCount: f.ChildFolderCount,
				})
				if f.ChildFolderCount > 0 {
					child := "mailFolders/" + url.PathEscape(f.ID) + "/childFolders?$top=100&$select=" + folderSelect
					if err := walk(child, depth+1); err != nil {
						return err
					}
				}
			}
			link = page.NextLink
		}
		return nil
	}
	if err := walk("mailFolders?$top=100&$select="+folderSelect, 0); err != nil {
		return nil, err
	}
	return mail.BuildFolderPaths(out), nil
}

// wellKnownIDs maps folder id → well-known name. Graph v1.0 has no
// wellKnownName property, so each standard folder is looked up by name. A
// mailbox without e.g. an archive folder answers 404; that name is just absent.
func (m mailSvc) wellKnownIDs(ctx context.Context, mailbox string) map[string]string {
	ids := map[string]string{}
	for _, name := range mail.WellKnownFolders {
		raw, err := m.c.GetForMailbox(ctx, mailbox, "mailFolders/"+name+"?$select=id")
		if err != nil {
			continue
		}
		var f struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &f) == nil && f.ID != "" {
			ids[f.ID] = name
		}
	}
	return ids
}

// resolveFolderID turns a --folder / --to value into something Graph accepts
// as a folder id: a well-known name as-is, anything else via the tree.
func (m mailSvc) resolveFolderID(ctx context.Context, mailbox, ref string) (string, error) {
	kind, err := mail.ClassifyFolderRef(ref)
	switch kind {
	case mail.FolderWellKnown:
		return strings.ToLower(strings.Trim(strings.TrimSpace(ref), "/")), nil
	case mail.FolderLookup:
		tree, err := m.folderTree(ctx, mailbox)
		if err != nil {
			return "", err
		}
		f, err := mail.ResolveFolder(tree, ref)
		if err != nil {
			return "", err
		}
		return f.ID, nil
	}
	return "", err
}

// messagesBase is the collection a list/search reads: the whole mailbox
// ("messages", unchanged behaviour) or one folder's messages.
func (m mailSvc) messagesBase(ctx context.Context, mailbox, folder string) (string, error) {
	if folder == "" {
		return "messages", nil
	}
	id, err := m.resolveFolderID(ctx, mailbox, folder)
	if err != nil {
		return "", err
	}
	return "mailFolders/" + url.PathEscape(id) + "/messages", nil
}

// Move resolves dest, then POSTs messages/{id}/move. Graph answers with the
// message in its new place — under a new id.
func (m mailSvc) Move(ctx context.Context, mailbox, id, dest string) (backend.MoveResult, error) {
	if strings.TrimSpace(id) == "" {
		return backend.MoveResult{}, fmt.Errorf("move needs a message id")
	}
	destID, err := m.resolveFolderID(ctx, mailbox, dest)
	if err != nil {
		return backend.MoveResult{}, err
	}
	payload, err := json.Marshal(map[string]string{"destinationId": destID})
	if err != nil {
		return backend.MoveResult{}, err
	}
	raw, err := m.c.PostForMailbox(ctx, mailbox, "messages/"+url.PathEscape(id)+"/move", payload)
	if err != nil {
		return backend.MoveResult{}, err
	}
	var moved struct {
		ID             string `json:"id"`
		ParentFolderID string `json:"parentFolderId"`
	}
	if err := json.Unmarshal(raw, &moved); err != nil || moved.ID == "" {
		return backend.MoveResult{}, fmt.Errorf("move: unexpected response: %s", string(raw))
	}
	return backend.MoveResult{ID: moved.ID, ParentFolderID: moved.ParentFolderID}, nil
}

package ewsbackend

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/MakersLab-ai/m365cli/internal/ews"
)

// maxSyncChanges is the EWS SyncFolderItems per-page cap (server max is 512).
// The legacy v1 path (full shape with body) still uses it; the v2 path asks
// for the engine's page size (100 for EWS) with ids only.
const maxSyncChanges = 512

// watchMsg is the Graph-delta message projection the watch pipeline parses
// (internal/watch/payload.go graphMsg). The EWS backend produces it from one
// SyncFolderItems page so watch stays transport-neutral.
type watchMsg struct {
	ID               string      `json:"id"`
	ConversationID   string      `json:"conversationId"`
	Subject          string      `json:"subject"`
	BodyPreview      string      `json:"bodyPreview"`
	ReceivedDateTime string      `json:"receivedDateTime"`
	IsRead           bool        `json:"isRead"`
	From             jsonEmail   `json:"from"`
	ToRecipients     []jsonEmail `json:"toRecipients"`
	Body             struct {
		Content string `json:"content"`
	} `json:"body"`
}

// mailboxDelta runs one SyncFolderItems page and renders it as a Graph
// messages/delta document. The first-run cursor is the watch package's
// hardcoded "mailFolders/..." suffix (→ empty SyncState); any other cursor is a
// stored EWS SyncState. The returned @odata.deltaLink/@odata.nextLink carries
// the next SyncState.
func mailboxDelta(ctx context.Context, c *ews.Client, mailbox, urlOrCursor string) ([]byte, error) {
	syncState := urlOrCursor
	if urlOrCursor == "" || strings.HasPrefix(urlOrCursor, "mailFolders/") {
		syncState = "" // first run
	}

	page, err := c.SyncInbox(ctx, mailbox, syncState, maxSyncChanges)
	if err != nil {
		return nil, err
	}
	if page.SyncState == "" {
		// Without a cursor the watcher would re-prime every poll and drop mail.
		return nil, fmt.Errorf("ews watch: SyncFolderItems returned no SyncState")
	}

	value := make([]json.RawMessage, 0, len(page.Changed)+len(page.Removed))
	for _, it := range page.Changed {
		wm := watchMsg{
			ID: it.ID, ConversationID: it.ConversationID, Subject: it.Subject,
			ReceivedDateTime: it.Received, IsRead: it.IsRead, From: email(it.From),
			ToRecipients: emails(it.To),
		}
		if it.Body != nil {
			wm.Body.Content = it.Body.Content
			wm.BodyPreview = preview(it.Body.Content)
		}
		raw, err := json.Marshal(wm)
		if err != nil {
			return nil, err
		}
		value = append(value, raw)
	}
	for _, id := range page.Removed {
		raw, err := json.Marshal(map[string]any{"id": id, "@removed": map[string]string{"reason": "deleted"}})
		if err != nil {
			return nil, err
		}
		value = append(value, raw)
	}

	// More pages → @odata.nextLink; final page → @odata.deltaLink. Both carry the
	// SyncState the watcher will hand back on the next call.
	doc := map[string]any{"value": value}
	if page.More {
		doc["@odata.nextLink"] = page.SyncState
	} else {
		doc["@odata.deltaLink"] = page.SyncState
	}
	return json.Marshal(doc)
}

// preview synthesizes a Graph-like bodyPreview from the plain-text body.
func preview(body string) string {
	const max = 255
	s := strings.TrimSpace(body)
	if len(s) > max {
		return s[:max]
	}
	return s
}

// WatchReader adapts EWS to the v2 watch engine (internal/watch.GraphReader):
// IdOnly SyncFolderItems rendered as an IDs-only Graph delta page, GetItem for
// the per-message fetch, and FindItem for the post-prime catch-up. The engine
// then applies its pending / delivery / poison / drop machinery to EWS exactly
// as to Graph. Every call goes through the ews client, i.e. the allowlist.
type WatchReader struct{ c *ews.Client }

// NewWatchReader wraps c for the v2 watch engine.
func NewWatchReader(c *ews.Client) *WatchReader { return &WatchReader{c: c} }

// MailboxDeltaPage runs one IdOnly SyncFolderItems page. The engine's initial
// request ("mailFolders/...") means an empty SyncState; any other value is a
// stored SyncState. Only created messages are returned (the engine's
// changeType=created); maxPageSize is clamped to the EWS maximum of 512.
func (w *WatchReader) MailboxDeltaPage(ctx context.Context, mailbox, urlOrSuffix string, maxPageSize int) ([]byte, error) {
	syncState := urlOrSuffix
	if strings.HasPrefix(urlOrSuffix, "mailFolders/") {
		syncState = ""
	}
	if maxPageSize <= 0 || maxPageSize > maxSyncChanges {
		maxPageSize = maxSyncChanges
	}
	page, err := w.c.SyncInboxIDs(ctx, mailbox, syncState, maxPageSize)
	if err != nil {
		return nil, err
	}
	if page.SyncState == "" {
		return nil, fmt.Errorf("ews watch: SyncFolderItems returned no SyncState")
	}
	type idOnly struct {
		ID string `json:"id"`
	}
	value := make([]idOnly, 0, len(page.Created))
	for _, id := range page.Created {
		value = append(value, idOnly{ID: id})
	}
	doc := map[string]any{"value": value}
	if page.More {
		doc["@odata.nextLink"] = page.SyncState
	} else {
		doc["@odata.deltaLink"] = page.SyncState
	}
	return json.Marshal(doc)
}

// GetForMailbox serves the two reads the engine makes besides the delta:
//
//   - messages/{id}?$select=...: one GetItem, rendered as the same watchMsg
//     projection v1 delivered, so the hook payload is unchanged. The body is
//     always fetched (EWS 2010 has no preview; bodyPreview is derived from it)
//     but only returned when $select asks for it.
//   - mailFolders/{f}/messages?$filter=receivedDateTime ge T&$top=N...: the
//     catch-up list, served by FindItem (newest first) filtered to >= T.
func (w *WatchReader) GetForMailbox(ctx context.Context, mailbox, suffix string) ([]byte, error) {
	u, err := url.Parse(suffix)
	if err != nil {
		return nil, fmt.Errorf("ews watch: unsupported read: %w", err)
	}
	switch {
	case strings.HasPrefix(u.Path, "messages/"):
		id := strings.TrimPrefix(u.Path, "messages/")
		it, err := w.c.GetMessage(ctx, mailbox, id)
		if err != nil {
			return nil, err
		}
		wm := watchMsg{
			ID: it.ID, ConversationID: it.ConversationID, Subject: it.Subject,
			ReceivedDateTime: it.Received, IsRead: it.IsRead, From: email(it.From),
			ToRecipients: emails(it.To),
		}
		if it.Body != nil {
			wm.BodyPreview = preview(it.Body.Content)
			if selectsBody(u.Query().Get("$select")) {
				wm.Body.Content = it.Body.Content
			}
		}
		return json.Marshal(wm)

	case strings.HasPrefix(u.Path, "mailFolders/") && strings.HasSuffix(u.Path, "/messages"):
		q := u.Query()
		top, err := strconv.Atoi(q.Get("$top"))
		if err != nil || top <= 0 {
			return nil, fmt.Errorf("ews watch: catch-up list needs $top")
		}
		since, err := time.Parse(time.RFC3339, strings.TrimPrefix(q.Get("$filter"), "receivedDateTime ge "))
		if err != nil {
			return nil, fmt.Errorf("ews watch: catch-up list needs $filter=receivedDateTime ge <RFC3339>")
		}
		items, err := w.c.FindInbox(ctx, mailbox, top)
		if err != nil {
			return nil, err
		}
		type entry struct {
			ID       string `json:"id"`
			Received string `json:"receivedDateTime"`
		}
		value := []entry{}
		for _, it := range items {
			if r, err := time.Parse(time.RFC3339, it.Received); err == nil && !r.Before(since) {
				value = append(value, entry{ID: it.ID, Received: it.Received})
			}
		}
		return json.Marshal(map[string]any{"value": value})
	}
	return nil, fmt.Errorf("ews watch: unsupported read %q", u.Path)
}

func selectsBody(sel string) bool {
	for _, f := range strings.Split(sel, ",") {
		if strings.TrimSpace(f) == "body" {
			return true
		}
	}
	return false
}

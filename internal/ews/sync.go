package ews

import (
	"bytes"
	"context"
	"fmt"
)

// SyncPage is one page of an incremental folder sync.
type SyncPage struct {
	Changed   []Item   // created + updated items
	Removed   []string // deleted item ids
	SyncState string   // opaque cursor to pass to the next SyncInbox call
	More      bool     // true if more pages remain (call again with SyncState)
}

type syncResponse struct {
	Messages []syncResponseMessage `xml:"ResponseMessages>SyncFolderItemsResponseMessage"`
}

type syncResponseMessage struct {
	ResponseClass string       `xml:"ResponseClass,attr"`
	ResponseCode  string       `xml:"ResponseCode"`
	MessageText   string       `xml:"MessageText"`
	SyncState     string       `xml:"SyncState"`
	IncludesLast  bool         `xml:"IncludesLastItemInRange"`
	Created       []xmlMessage `xml:"Changes>Create>Message"`
	Updated       []xmlMessage `xml:"Changes>Update>Message"`
	Deleted       []xmlIDAttr  `xml:"Changes>Delete>ItemId"`
}

// SyncInbox runs one SyncFolderItems page against the mailbox Inbox. Pass an
// empty syncState on the first call; persist the returned SyncState and pass it
// back on subsequent calls. The SyncState is opaque — store it verbatim.
func (c *Client) SyncInbox(ctx context.Context, mailbox, syncState string, max int) (SyncPage, error) {
	if err := c.requireAllowed(mailbox); err != nil {
		return SyncPage{}, err
	}
	env, err := c.post(ctx, syncEnvelope(mailbox, syncState, max, false))
	if err != nil {
		return SyncPage{}, err
	}
	if env.Body.SyncResponse == nil || len(env.Body.SyncResponse.Messages) == 0 {
		return SyncPage{}, fmt.Errorf("ews: empty SyncFolderItems response")
	}
	rm := env.Body.SyncResponse.Messages[0]
	if rm.ResponseClass != "Success" {
		return SyncPage{}, respErr("SyncFolderItems", rm.ResponseCode, rm.MessageText, messageXML{})
	}
	page := SyncPage{SyncState: rm.SyncState, More: !rm.IncludesLast}
	for _, x := range append(append([]xmlMessage{}, rm.Created...), rm.Updated...) {
		page.Changed = append(page.Changed, x.toItem())
	}
	for _, d := range rm.Deleted {
		page.Removed = append(page.Removed, d.ID)
	}
	return page, nil
}

// IDPage is one page of an IdOnly folder sync: only the ids of messages
// created in (new to) the folder. Updates, read-flag changes and deletes are
// not returned — the watcher only delivers new mail.
type IDPage struct {
	Created   []string
	SyncState string
	More      bool
}

// SyncInboxIDs runs one IdOnly SyncFolderItems page against the mailbox Inbox:
// no properties, no body, so a page of max ids is a few KB. Microsoft's sync
// guidance: SyncFolderItems with BaseShape=IdOnly, then GetItem for the
// properties of the items you need.
// https://learn.microsoft.com/en-us/exchange/client-developer/exchange-web-services/mailbox-synchronization-and-ews-in-exchange
func (c *Client) SyncInboxIDs(ctx context.Context, mailbox, syncState string, max int) (IDPage, error) {
	if err := c.requireAllowed(mailbox); err != nil {
		return IDPage{}, err
	}
	env, err := c.post(ctx, syncEnvelope(mailbox, syncState, max, true))
	if err != nil {
		return IDPage{}, err
	}
	if env.Body.SyncResponse == nil || len(env.Body.SyncResponse.Messages) == 0 {
		return IDPage{}, fmt.Errorf("ews: empty SyncFolderItems response")
	}
	rm := env.Body.SyncResponse.Messages[0]
	if rm.ResponseClass != "Success" {
		return IDPage{}, respErr("SyncFolderItems", rm.ResponseCode, rm.MessageText, messageXML{})
	}
	page := IDPage{SyncState: rm.SyncState, More: !rm.IncludesLast}
	for _, x := range rm.Created {
		if x.ItemID.ID != "" {
			page.Created = append(page.Created, x.ItemID.ID)
		}
	}
	return page, nil
}

// syncEnvelope builds a SyncFolderItems request for the Inbox. idsOnly asks
// for item ids only (watch v2); otherwise the legacy full shape with body (v1
// watch with --include-changed/--include-deleted).
func syncEnvelope(mailbox, syncState string, max int, idsOnly bool) []byte {
	var b bytes.Buffer
	b.WriteString(envelopeHead(mailbox))
	if idsOnly {
		b.WriteString(`<m:SyncFolderItems><m:ItemShape><t:BaseShape>IdOnly</t:BaseShape></m:ItemShape>` +
			`<m:SyncFolderId><t:DistinguishedFolderId Id="inbox"/></m:SyncFolderId>`)
	} else {
		// ItemShape order: BaseShape, BodyType, AdditionalProperties.
		b.WriteString(`<m:SyncFolderItems><m:ItemShape><t:BaseShape>IdOnly</t:BaseShape>` +
			`<t:BodyType>Text</t:BodyType><t:AdditionalProperties>` +
			`<t:FieldURI FieldURI="item:Subject"/>` +
			`<t:FieldURI FieldURI="message:From"/>` +
			`<t:FieldURI FieldURI="message:ToRecipients"/>` +
			`<t:FieldURI FieldURI="item:DateTimeReceived"/>` +
			`<t:FieldURI FieldURI="message:IsRead"/>` +
			`<t:FieldURI FieldURI="item:ConversationId"/>` +
			`<t:FieldURI FieldURI="item:Body"/>` +
			`</t:AdditionalProperties></m:ItemShape>` +
			`<m:SyncFolderId><t:DistinguishedFolderId Id="inbox"/></m:SyncFolderId>`)
	}
	// SyncState (if any) goes between SyncFolderId and MaxChangesReturned.
	if syncState != "" {
		fmt.Fprintf(&b, `<m:SyncState>%s</m:SyncState>`, esc(syncState))
	}
	fmt.Fprintf(&b, `<m:MaxChangesReturned>%d</m:MaxChangesReturned><m:SyncScope>NormalItems</m:SyncScope>`, max)
	b.WriteString(`</m:SyncFolderItems></soap:Body></soap:Envelope>`)
	return b.Bytes()
}

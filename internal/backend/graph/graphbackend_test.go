package graphbackend_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MakersLab-ai/m365cli/internal/backend"
	graphbackend "github.com/MakersLab-ai/m365cli/internal/backend/graph"
	"github.com/MakersLab-ai/m365cli/internal/calendar"
	"github.com/MakersLab-ai/m365cli/internal/config"
	"github.com/MakersLab-ai/m365cli/internal/graph"
	"github.com/MakersLab-ai/m365cli/internal/mail"
)

type fakeToken struct{}

func (fakeToken) Token(context.Context) (string, error) { return "secret-token", nil }

const mbx = "agent@example.com"

// capture records what the backend asked Graph for, so golden tests can pin the
// exact REST surface the CLI used to build inline (proving no behavior change).
type capture struct {
	method string
	uri    string // path + raw query, as sent on the wire
	body   string
}

// newBackend wires a graphbackend over an httptest server whose handler both
// records the request into cap and writes resp with status code.
func newBackend(t *testing.T, cfg *config.Config, cap *capture, status int, resp string) backend.Backend {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cap.method = r.Method
		cap.uri = r.URL.RequestURI()
		buf := make([]byte, r.ContentLength)
		if r.ContentLength > 0 {
			_, _ = r.Body.Read(buf)
			cap.body = string(buf)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(resp))
	}))
	t.Cleanup(srv.Close)
	c := graph.New(cfg, fakeToken{})
	c.BaseURL = srv.URL
	return graphbackend.New(c)
}

// newBackendRecording is newBackend plus the full call sequence, for flows that
// make more than one request (create then patch).
func newBackendRecording(t *testing.T, cfg *config.Config, cap *capture, status int, resp string, uris *[]string) backend.Backend {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cap.method = r.Method
		cap.uri = r.URL.RequestURI()
		*uris = append(*uris, r.URL.RequestURI())
		buf := make([]byte, r.ContentLength)
		if r.ContentLength > 0 {
			_, _ = r.Body.Read(buf)
			cap.body = string(buf)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(resp))
	}))
	t.Cleanup(srv.Close)
	c := graph.New(cfg, fakeToken{})
	c.BaseURL = srv.URL
	return graphbackend.New(c)
}

func mailboxCfg() *config.Config {
	return &config.Config{AllowedMailboxes: []string{mbx}}
}

// --- Mail ---

func TestMailListSuffixAndValueUnwrap(t *testing.T) {
	var cap capture
	be := newBackend(t, mailboxCfg(), &cap, http.StatusOK, `{"value":[{"id":"1"}]}`)

	got, err := be.Mail().List(context.Background(), mbx, backend.ListOpts{Max: 25})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	wantURI := "/users/agent@example.com/messages?$top=25&$select=id,subject,from,receivedDateTime,isRead"
	if cap.uri != wantURI {
		t.Errorf("request uri = %q, want %q", cap.uri, wantURI)
	}
	if string(got) != `[{"id":"1"}]` {
		t.Errorf("List unwrap = %q, want the inner value array verbatim", got)
	}
}

func TestMailReadSuffixAndRawPassthrough(t *testing.T) {
	var cap capture
	raw := `{"id":"1","subject":"hi","body":{"contentType":"html","content":"x"}}`
	be := newBackend(t, mailboxCfg(), &cap, http.StatusOK, raw)

	got, err := be.Mail().Read(context.Background(), mbx, "AAMk=")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	wantURI := "/users/agent@example.com/messages/AAMk=?$select=id,subject,from,toRecipients,ccRecipients,receivedDateTime,isRead,body"
	if cap.uri != wantURI {
		t.Errorf("request uri = %q, want %q", cap.uri, wantURI)
	}
	if string(got) != raw {
		t.Errorf("Read = %q, want raw passthrough %q", got, raw)
	}
}

func TestMailSearchQuotesAndEscapes(t *testing.T) {
	var cap capture
	be := newBackend(t, mailboxCfg(), &cap, http.StatusOK, `{"value":[]}`)

	if _, err := be.Mail().Search(context.Background(), mbx, backend.SearchOpts{Query: "invoice", Max: 10}); err != nil {
		t.Fatalf("Search: %v", err)
	}
	wantURI := "/users/agent@example.com/messages?$search=%22invoice%22&$top=10&$select=id,subject,from,receivedDateTime,isRead"
	if cap.uri != wantURI {
		t.Errorf("request uri = %q, want %q", cap.uri, wantURI)
	}
}

func TestMailSendPostsSendMail(t *testing.T) {
	var cap capture
	be := newBackend(t, mailboxCfg(), &cap, http.StatusAccepted, ``)

	err := be.Mail().Send(context.Background(), mbx, mail.Message{Subject: "s", Body: mail.Body{Content: "b"}, To: []string{"x@y.com"}})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if cap.method != http.MethodPost || cap.uri != "/users/agent@example.com/sendMail" {
		t.Errorf("Send hit %s %q, want POST /users/agent@example.com/sendMail", cap.method, cap.uri)
	}
}

func TestMailCreateDraftReturnsID(t *testing.T) {
	var cap capture
	be := newBackend(t, mailboxCfg(), &cap, http.StatusCreated, `{"id":"DRAFT-7"}`)

	id, err := be.Mail().CreateDraft(context.Background(), mbx, mail.Message{Subject: "s", Body: mail.Body{Content: "b"}, To: []string{"x@y.com"}})
	if err != nil {
		t.Fatalf("CreateDraft: %v", err)
	}
	if cap.method != http.MethodPost || cap.uri != "/users/agent@example.com/messages" {
		t.Errorf("CreateDraft hit %s %q, want POST /users/agent@example.com/messages", cap.method, cap.uri)
	}
	if id != "DRAFT-7" {
		t.Errorf("draft id = %q, want DRAFT-7", id)
	}
}

func TestMailAttachmentsUnwraps(t *testing.T) {
	var cap capture
	be := newBackend(t, mailboxCfg(), &cap, http.StatusOK, `{"value":[{"id":"a1"}]}`)

	got, err := be.Mail().Attachments(context.Background(), mbx, "MID")
	if err != nil {
		t.Fatalf("Attachments: %v", err)
	}
	wantURI := "/users/agent@example.com/messages/MID/attachments?$select=id,name,contentType,size"
	if cap.uri != wantURI {
		t.Errorf("request uri = %q, want %q", cap.uri, wantURI)
	}
	if string(got) != `[{"id":"a1"}]` {
		t.Errorf("Attachments unwrap = %q", got)
	}
}

func TestMailboxDeltaDelegates(t *testing.T) {
	var cap capture
	be := newBackend(t, mailboxCfg(), &cap, http.StatusOK, `{"value":[]}`)

	if _, err := be.Mail().MailboxDelta(context.Background(), mbx, "mailFolders/inbox/messages/delta"); err != nil {
		t.Fatalf("MailboxDelta: %v", err)
	}
	if cap.uri != "/users/agent@example.com/mailFolders/inbox/messages/delta" {
		t.Errorf("delta uri = %q", cap.uri)
	}
}

// --- Calendar ---

func TestCalendarListEventsBranch(t *testing.T) {
	var cap capture
	be := newBackend(t, mailboxCfg(), &cap, http.StatusOK, `{"value":[{"id":"e1"}]}`)

	got, err := be.Calendar().List(context.Background(), mbx, backend.CalListOpts{Max: 25})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	wantURI := "/users/agent@example.com/events?$top=25&$orderby=start/dateTime&$select=id,subject,start,end,location,organizer,attendees,isAllDay,onlineMeetingUrl,categories"
	if cap.uri != wantURI {
		t.Errorf("request uri = %q, want %q", cap.uri, wantURI)
	}
	if string(got) != `[{"id":"e1"}]` {
		t.Errorf("List unwrap = %q", got)
	}
}

func TestCalendarListCalendarViewBranch(t *testing.T) {
	var cap capture
	be := newBackend(t, mailboxCfg(), &cap, http.StatusOK, `{"value":[]}`)

	_, err := be.Calendar().List(context.Background(), mbx, backend.CalListOpts{
		Start: "2026-06-10T00:00:00", End: "2026-06-11T00:00:00", Max: 25,
	})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	wantURI := "/users/agent@example.com/calendarView?startDateTime=2026-06-10T00%3A00%3A00&endDateTime=2026-06-11T00%3A00%3A00&$top=25&$select=id,subject,start,end,location,organizer,attendees,isAllDay,onlineMeetingUrl,categories&$orderby=start/dateTime"
	if cap.uri != wantURI {
		t.Errorf("request uri = %q, want %q", cap.uri, wantURI)
	}
}

func TestCalendarFreeBusyUnwraps(t *testing.T) {
	var cap capture
	be := newBackend(t, mailboxCfg(), &cap, http.StatusOK, `{"value":[{"scheduleId":"x"}]}`)

	got, err := be.Calendar().FreeBusy(context.Background(), mbx, backend.ScheduleQuery{
		Schedules: []string{"x@y.com"}, Start: "2026-06-10T09:00:00", End: "2026-06-10T17:00:00", Interval: 30,
	})
	if err != nil {
		t.Fatalf("FreeBusy: %v", err)
	}
	if cap.method != http.MethodPost || cap.uri != "/users/agent@example.com/calendar/getSchedule" {
		t.Errorf("FreeBusy hit %s %q", cap.method, cap.uri)
	}
	if string(got) != `[{"scheduleId":"x"}]` {
		t.Errorf("FreeBusy unwrap = %q", got)
	}
}

func TestCalendarCreateAllDayPostsIsAllDay(t *testing.T) {
	var cap capture
	be := newBackend(t, mailboxCfg(), &cap, http.StatusCreated, `{"id":"e1"}`)
	allDay := true
	_, err := be.Calendar().Create(context.Background(), mbx, calendar.Event{
		Subject: "Urlaub", Start: "2026-06-10", End: "2026-06-12", TimeZone: "Europe/Vienna", AllDay: &allDay,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if cap.method != http.MethodPost || cap.uri != "/users/agent@example.com/events" {
		t.Errorf("Create hit %s %q", cap.method, cap.uri)
	}
	for _, want := range []string{`"isAllDay":true`, `"dateTime":"2026-06-10T00:00:00"`, `"dateTime":"2026-06-13T00:00:00"`, `"timeZone":"Europe/Vienna"`} {
		if !strings.Contains(cap.body, want) {
			t.Errorf("body %s missing %s", cap.body, want)
		}
	}
}

func TestCalendarUpdateBackToTimedPatchesIsAllDayFalse(t *testing.T) {
	var cap capture
	be := newBackend(t, mailboxCfg(), &cap, http.StatusOK, `{"id":"e1"}`)
	timed := false
	_, err := be.Calendar().Update(context.Background(), mbx, "e1", calendar.Event{
		Start: "2026-06-10T09:00:00", End: "2026-06-10T10:00:00", AllDay: &timed,
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if cap.method != http.MethodPatch || !strings.Contains(cap.body, `"isAllDay":false`) {
		t.Errorf("Update %s body %s, want PATCH with isAllDay:false", cap.method, cap.body)
	}
}

func TestCalendarGetSelectsCategories(t *testing.T) {
	var cap capture
	be := newBackend(t, mailboxCfg(), &cap, http.StatusOK, `{"id":"E1","categories":["Privat"]}`)

	if _, err := be.Calendar().Get(context.Background(), mbx, "E1"); err != nil {
		t.Fatalf("Get: %v", err)
	}
	wantURI := "/users/agent@example.com/events/E1?$select=id,subject,start,end,location,organizer,attendees,isAllDay,onlineMeetingUrl,categories,body"
	if cap.uri != wantURI {
		t.Errorf("request uri = %q, want %q", cap.uri, wantURI)
	}
}

func TestCalendarUpdatePatchesCategories(t *testing.T) {
	var cap capture
	be := newBackend(t, mailboxCfg(), &cap, http.StatusOK, `{"id":"e1"}`)
	_, err := be.Calendar().Update(context.Background(), mbx, "e1", calendar.Event{Categories: []string{"Privat"}})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if cap.method != http.MethodPatch || cap.body != `{"categories":["Privat"]}` {
		t.Errorf("Update %s body %s, want PATCH {\"categories\":[\"Privat\"]}", cap.method, cap.body)
	}
}

func TestCalendarDeleteUsesDelete(t *testing.T) {
	var cap capture
	be := newBackend(t, mailboxCfg(), &cap, http.StatusNoContent, ``)

	if err := be.Calendar().Delete(context.Background(), mbx, "E1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if cap.method != http.MethodDelete || cap.uri != "/users/agent@example.com/events/E1" {
		t.Errorf("Delete hit %s %q", cap.method, cap.uri)
	}
}

// --- Contacts ---

func TestContactsListSuffix(t *testing.T) {
	var cap capture
	be := newBackend(t, mailboxCfg(), &cap, http.StatusOK, `{"value":[]}`)

	if _, err := be.Contacts().List(context.Background(), mbx, backend.ListOpts{Max: 50}); err != nil {
		t.Fatalf("List: %v", err)
	}
	wantURI := "/users/agent@example.com/contacts?$top=50&$select=id,displayName,givenName,surname,emailAddresses,mobilePhone,businessPhones"
	if cap.uri != wantURI {
		t.Errorf("request uri = %q, want %q", cap.uri, wantURI)
	}
}

// --- Drive ---

func TestDriveListRootAndPath(t *testing.T) {
	var cap capture
	be := newBackend(t, mailboxCfg(), &cap, http.StatusOK, `{"value":[]}`)

	if _, err := be.Drive().List(context.Background(), mbx, ""); err != nil {
		t.Fatalf("List root: %v", err)
	}
	if cap.uri != "/users/agent@example.com/drive/root/children?$select=id,name,size,folder,file,lastModifiedDateTime,webUrl" {
		t.Errorf("root uri = %q", cap.uri)
	}

	if _, err := be.Drive().List(context.Background(), mbx, "Reports/2026"); err != nil {
		t.Fatalf("List path: %v", err)
	}
	if cap.uri != "/users/agent@example.com/drive/root:/Reports/2026:/children?$select=id,name,size,folder,file,lastModifiedDateTime,webUrl" {
		t.Errorf("path uri = %q", cap.uri)
	}
}

func TestDriveDownloadReturnsRawBytes(t *testing.T) {
	var cap capture
	be := newBackend(t, mailboxCfg(), &cap, http.StatusOK, "rawfilebytes")

	got, err := be.Drive().Download(context.Background(), mbx, "ITEM1")
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if cap.uri != "/users/agent@example.com/drive/items/ITEM1/content" {
		t.Errorf("download uri = %q", cap.uri)
	}
	if string(got) != "rawfilebytes" {
		t.Errorf("download bytes = %q", got)
	}
}

// --- Sites ---

func TestSitesListDrivesUnwraps(t *testing.T) {
	cfg := &config.Config{AllowedSites: []string{"contoso.sharepoint.com,*"}}
	var cap capture
	be := newBackend(t, cfg, &cap, http.StatusOK, `{"value":[{"id":"d1"}]}`)

	got, err := be.Sites().ListDrives(context.Background(), "contoso.sharepoint.com,s,w")
	if err != nil {
		t.Fatalf("ListDrives: %v", err)
	}
	wantURI := "/sites/contoso.sharepoint.com,s,w/drives?$select=id,name,webUrl,driveType"
	if cap.uri != wantURI {
		t.Errorf("request uri = %q, want %q", cap.uri, wantURI)
	}
	if string(got) != `[{"id":"d1"}]` {
		t.Errorf("ListDrives unwrap = %q", got)
	}
}

func TestSitesSearchIsUngatedDiscovery(t *testing.T) {
	var cap capture
	// Empty allowed_sites must NOT block discovery search.
	be := newBackend(t, &config.Config{}, &cap, http.StatusOK, `{"value":[]}`)

	if _, err := be.Sites().Search(context.Background(), "contoso"); err != nil {
		t.Fatalf("Search: %v", err)
	}
	if cap.uri != "/sites?search=contoso" {
		t.Errorf("search uri = %q", cap.uri)
	}
}

// --- reply formatting (the fix in migration 0020) ---

func TestMailReplySendsHTMLComment(t *testing.T) {
	// Graph splices `comment` into the HTML body of the reply — plain text
	// handed over verbatim arrives as one run-on paragraph.
	var cap capture
	be := newBackend(t, mailboxCfg(), &cap, http.StatusAccepted, ``)

	err := be.Mail().Reply(context.Background(), mbx, "MSG-1", mail.Body{Content: "Hallo Sandra,\n\ndanke dir."}, false, nil)
	if err != nil {
		t.Fatalf("Reply: %v", err)
	}
	if cap.uri != "/users/agent@example.com/messages/MSG-1/reply" {
		t.Errorf("Reply hit %q", cap.uri)
	}
	var sent struct {
		Comment string `json:"comment"`
	}
	if err := json.Unmarshal([]byte(cap.body), &sent); err != nil {
		t.Fatalf("reply payload not JSON: %v (%s)", err, cap.body)
	}
	if sent.Comment != "<p>Hallo Sandra,</p><p>danke dir.</p>" {
		t.Errorf("comment = %q, want paragraphs", sent.Comment)
	}
}

func TestMailCreateReplyDraftPatchesBodyAsHTML(t *testing.T) {
	// The draft createReply returns is an HTML message; a Text patch collapses it.
	var cap capture
	be := newBackend(t, mailboxCfg(), &cap, http.StatusCreated, `{"id":"DRAFT-9"}`)

	id, err := be.Mail().CreateReplyDraft(context.Background(), mbx, "MSG-1", mail.Body{Content: "eins\nzwei"}, false, nil)
	if err != nil {
		t.Fatalf("CreateReplyDraft: %v", err)
	}
	if id != "DRAFT-9" {
		t.Errorf("draft id = %q, want DRAFT-9", id)
	}
	if cap.method != http.MethodPatch {
		t.Errorf("last request = %s, want PATCH of the draft body", cap.method)
	}
	var patch struct {
		Body struct {
			ContentType string `json:"contentType"`
			Content     string `json:"content"`
		} `json:"body"`
	}
	if err := json.Unmarshal([]byte(cap.body), &patch); err != nil {
		t.Fatalf("patch not JSON: %v (%s)", err, cap.body)
	}
	if patch.Body.ContentType != "HTML" || patch.Body.Content != "<p>eins<br>zwei</p>" {
		t.Errorf("patch body = %+v, want an HTML body with the line break kept", patch.Body)
	}
}

// --- reply-draft keeps the quoted thread (GC 975b01a9) ---

func TestMailCreateReplyDraftKeepsQuotedOriginal(t *testing.T) {
	// createReply answers with the draft INCLUDING the quoted original. Patching
	// the body with the reply alone deletes that quote — thread and inline
	// images gone. The reply belongs on top of it.
	var cap capture
	created := `{"id":"DRAFT-9","body":{"contentType":"html","content":"<html><body><div>Von: Julian</div><img src=\"cid:image001.png\"></body></html>"}}`
	be := newBackend(t, mailboxCfg(), &cap, http.StatusCreated, created)

	if _, err := be.Mail().CreateReplyDraft(context.Background(), mbx, "MSG-1", mail.Body{Content: "Danke!"}, true, nil); err != nil {
		t.Fatalf("CreateReplyDraft: %v", err)
	}
	var patch struct {
		Body struct {
			ContentType string `json:"contentType"`
			Content     string `json:"content"`
		} `json:"body"`
	}
	if err := json.Unmarshal([]byte(cap.body), &patch); err != nil {
		t.Fatalf("patch not JSON: %v (%s)", err, cap.body)
	}
	want := `<html><body><p>Danke!</p><div>Von: Julian</div><img src="cid:image001.png"></body></html>`
	if patch.Body.Content != want {
		t.Errorf("patch content = %q,\nwant %q", patch.Body.Content, want)
	}
}

func TestMailCreateReplyDraftUsesReplyAllEndpoint(t *testing.T) {
	// The customer's requirement is literally Outlook's "Reply All" button.
	var cap capture
	var uris []string
	be := newBackendRecording(t, mailboxCfg(), &cap, http.StatusCreated, `{"id":"DRAFT-9","body":{"content":"<html><body>q</body></html>"}}`, &uris)

	if _, err := be.Mail().CreateReplyDraft(context.Background(), mbx, "MSG-1", mail.Body{Content: "ok"}, true, nil); err != nil {
		t.Fatalf("CreateReplyDraft: %v", err)
	}
	if uris[0] != "/users/agent@example.com/messages/MSG-1/createReplyAll" {
		t.Errorf("first call = %q, want createReplyAll", uris[0])
	}
}

func TestMailAddInlineImagePostsInlineAttachment(t *testing.T) {
	var cap capture
	be := newBackend(t, mailboxCfg(), &cap, http.StatusCreated, `{"id":"ATT-1"}`)

	img := mail.InlineImage{Name: "logo.png", ContentID: "image001.png@01DD", ContentType: "image/png", Data: []byte("PNG")}
	if err := be.Mail().AddInlineImage(context.Background(), mbx, "DRAFT-9", img); err != nil {
		t.Fatalf("AddInlineImage: %v", err)
	}
	if cap.uri != "/users/agent@example.com/messages/DRAFT-9/attachments" {
		t.Errorf("attachment uri = %q", cap.uri)
	}
	var att map[string]any
	if err := json.Unmarshal([]byte(cap.body), &att); err != nil {
		t.Fatalf("attachment payload not JSON: %v (%s)", err, cap.body)
	}
	if att["isInline"] != true || att["contentId"] != "image001.png@01DD" {
		t.Errorf("attachment = %v, want an inline attachment carrying the cid", att)
	}
}

// --- sp upload / sp move ---

const site = "contoso.sharepoint.com,s,w"

func siteCfg() *config.Config {
	return &config.Config{AllowedSites: []string{"contoso.sharepoint.com,*"}}
}

func TestSitesUploadFailsOnConflictByDefault(t *testing.T) {
	var cap capture
	be := newBackend(t, siteCfg(), &cap, http.StatusCreated, `{"id":"new"}`)

	if _, err := be.Sites().Upload(context.Background(), site, "A/Post Ausgang", "Rechnung 1.pdf", []byte("pdf"), false); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	want := "/sites/" + site + "/drive/root:/A/Post%20Ausgang/Rechnung%201.pdf:/content?@microsoft.graph.conflictBehavior=fail"
	if cap.method != http.MethodPut || cap.uri != want {
		t.Errorf("got %s %q, want PUT %q", cap.method, cap.uri, want)
	}
	if cap.body != "pdf" {
		t.Errorf("body = %q", cap.body)
	}
}

func TestSitesUploadReplaceOnlyWhenAsked(t *testing.T) {
	var cap capture
	be := newBackend(t, siteCfg(), &cap, http.StatusOK, `{"id":"x"}`)

	if _, err := be.Sites().Upload(context.Background(), site, "", "f.txt", []byte("x"), true); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if !strings.HasSuffix(cap.uri, "/drive/root:/f.txt:/content?@microsoft.graph.conflictBehavior=replace") {
		t.Errorf("uri = %q", cap.uri)
	}
}

func TestSitesUploadRejectsOutOfScopeSite(t *testing.T) {
	var cap capture
	be := newBackend(t, siteCfg(), &cap, http.StatusOK, `{}`)
	if _, err := be.Sites().Upload(context.Background(), "evil.sharepoint.com,a,b", "", "f.txt", []byte("x"), false); err == nil || cap.method != "" {
		t.Fatal("Upload must reject an out-of-scope site before I/O")
	}
}

// moveServer answers the destination-folder lookup with folderResp and records
// every request, so the move flow (resolve folder, then PATCH) can be pinned.
func moveServer(t *testing.T, folderResp string) (backend.Backend, *[]capture) {
	t.Helper()
	var calls []capture
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, r.ContentLength)
		if r.ContentLength > 0 {
			_, _ = r.Body.Read(b)
		}
		calls = append(calls, capture{method: r.Method, uri: r.URL.RequestURI(), body: string(b)})
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(folderResp))
			return
		}
		_, _ = w.Write([]byte(`{"id":"file1","name":"r.pdf"}`))
	}))
	t.Cleanup(srv.Close)
	c := graph.New(siteCfg(), fakeToken{})
	c.BaseURL = srv.URL
	return graphbackend.New(c), &calls
}

func TestSitesMoveResolvesFolderThenPatchesParent(t *testing.T) {
	be, calls := moveServer(t, `{"id":"dest42","folder":{"childCount":0}}`)

	if _, err := be.Sites().Move(context.Background(), site, "R/postausgang/r 1.pdf", "R/postausgang/gesendet"); err != nil {
		t.Fatalf("Move: %v", err)
	}
	if len(*calls) != 2 {
		t.Fatalf("calls = %d, want 2", len(*calls))
	}
	get, patch := (*calls)[0], (*calls)[1]
	if get.method != http.MethodGet || get.uri != "/sites/"+site+"/drive/root:/R/postausgang/gesendet?$select=id,name,folder" {
		t.Errorf("lookup = %s %q", get.method, get.uri)
	}
	wantPatch := "/sites/" + site + "/drive/root:/R/postausgang/r%201.pdf?@microsoft.graph.conflictBehavior=fail"
	if patch.method != http.MethodPatch || patch.uri != wantPatch {
		t.Errorf("patch = %s %q, want PATCH %q", patch.method, patch.uri, wantPatch)
	}
	var body struct {
		ParentReference struct {
			ID string `json:"id"`
		} `json:"parentReference"`
	}
	if err := json.Unmarshal([]byte(patch.body), &body); err != nil || body.ParentReference.ID != "dest42" {
		t.Errorf("patch body = %q", patch.body)
	}
}

func TestSitesMoveRefusesNonFolderTarget(t *testing.T) {
	be, calls := moveServer(t, `{"id":"f9","file":{}}`)

	if _, err := be.Sites().Move(context.Background(), site, "a.pdf", "b.pdf"); err == nil {
		t.Fatal("Move onto a file must fail")
	}
	if len(*calls) != 1 {
		t.Errorf("must not PATCH after a non-folder target; calls = %d", len(*calls))
	}
}

func TestSitesMoveRejectsOutOfScopeSite(t *testing.T) {
	be, calls := moveServer(t, `{"id":"d","folder":{}}`)
	if _, err := be.Sites().Move(context.Background(), "evil.sharepoint.com,a,b", "a.pdf", "dir"); err == nil || len(*calls) != 0 {
		t.Fatal("Move must reject an out-of-scope site before I/O")
	}
}

func TestSitesMoveRejectsEmptyPaths(t *testing.T) {
	be, calls := moveServer(t, `{"id":"d","folder":{}}`)
	for _, tc := range [][2]string{{"", "dir"}, {"/", "dir"}, {"a.pdf", ""}} {
		if _, err := be.Sites().Move(context.Background(), site, tc[0], tc[1]); err == nil {
			t.Errorf("Move(%q, %q) must fail", tc[0], tc[1])
		}
	}
	if len(*calls) != 0 {
		t.Errorf("empty paths must fail before I/O; calls = %d", len(*calls))
	}
}

// --- BCC (GC ac4ceb28) ---

func TestMailReplyCarriesBcc(t *testing.T) {
	var cap capture
	be := newBackend(t, mailboxCfg(), &cap, http.StatusAccepted, ``)
	if err := be.Mail().Reply(context.Background(), mbx, "MSG-1", mail.Body{Content: "ok"}, false, []string{"boss@p.com"}); err != nil {
		t.Fatalf("Reply: %v", err)
	}
	if !strings.Contains(cap.body, `"bccRecipients":[{"emailAddress":{"address":"boss@p.com"}}]`) {
		t.Errorf("reply payload lacks bcc: %s", cap.body)
	}
}

func TestMailCreateReplyDraftPatchCarriesBcc(t *testing.T) {
	var cap capture
	be := newBackend(t, mailboxCfg(), &cap, http.StatusCreated, `{"id":"DRAFT-9","body":{"content":"<html><body>q</body></html>"}}`)
	if _, err := be.Mail().CreateReplyDraft(context.Background(), mbx, "MSG-1", mail.Body{Content: "ok"}, false, []string{"boss@p.com"}); err != nil {
		t.Fatalf("CreateReplyDraft: %v", err)
	}
	if cap.method != http.MethodPatch || !strings.Contains(cap.body, `"bccRecipients":[{"emailAddress":{"address":"boss@p.com"}}]`) {
		t.Errorf("draft patch lacks bcc: %s %s", cap.method, cap.body)
	}
}

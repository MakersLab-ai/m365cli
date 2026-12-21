package ewsbackend_test

// End-to-end tests of the v2 watch engine on the EWS backend against a fake
// Exchange (httptest) with fault injection: ErrorServerBusy as HTTP 500 fault
// and as HTTP 200 inner response code, HTTP 503, slow responses, and mail
// bodies containing U+0001 (raw and as &#x1;).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	ewsbackend "github.com/MakersLab-ai/m365cli/internal/backend/ews"
	"github.com/MakersLab-ai/m365cli/internal/config"
	"github.com/MakersLab-ai/m365cli/internal/ews"
	"github.com/MakersLab-ai/m365cli/internal/watch"
)

type fakeMail struct {
	id       string
	received time.Time
	body     string // inserted into the XML verbatim
	raw      string // if set: the whole GetItem response body (unparsable mail)
}

type fakeReq struct {
	op   string // SyncFolderItems, GetItem, FindItem
	body string
}

// fakeEWS is a minimal Exchange: an append-only inbox whose SyncState is the
// number of items already synced.
type fakeEWS struct {
	srv *httptest.Server
	mu  sync.Mutex
	// inbox in arrival order
	inbox []*fakeMail
	reqs  []fakeReq
	// faults are applied to the next requests, one each: "busy-fault:<ms>",
	// "busy-inner:<ms>", "503", "slow".
	faults []string
	// always[op] is applied to every request of that operation (after the
	// one-shot faults), e.g. always["GetItem"] = "busy-inner:1000".
	always map[string]string
	// failID[id] is applied to every GetItem of that message (poison mail).
	failID map[string]string
	slow   time.Duration
}

const (
	soapHead = `<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>`
	soapTail = `</s:Body></s:Envelope>`
	nsMT     = `xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types"`
)

var (
	reOp        = regexp.MustCompile(`<m:(SyncFolderItems|GetItem|FindItem)[ >]`)
	reSyncState = regexp.MustCompile(`<m:SyncState>ss-(\d+)</m:SyncState>`)
	reMax       = regexp.MustCompile(`<m:MaxChangesReturned>(\d+)</m:MaxChangesReturned>`)
	reItemID    = regexp.MustCompile(`<t:ItemId Id="([^"]+)"`)
	reFindMax   = regexp.MustCompile(`MaxEntriesReturned="(\d+)"`)
)

func newFakeEWS(t *testing.T) *fakeEWS {
	f := &fakeEWS{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeEWS) add(id string, received time.Time, body string) *fakeMail {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := &fakeMail{id: id, received: received, body: body}
	f.inbox = append(f.inbox, m)
	return m
}

func (f *fakeEWS) inject(faults ...string) {
	f.mu.Lock()
	f.faults = append(f.faults, faults...)
	f.mu.Unlock()
}

func (f *fakeEWS) requests() []fakeReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeReq(nil), f.reqs...)
}

func (f *fakeEWS) count(op string) int {
	n := 0
	for _, r := range f.requests() {
		if op == "" || r.op == op {
			n++
		}
	}
	return n
}

func busyFault(ms int) string {
	return soapHead + `<s:Fault><faultcode xmlns:a="http://schemas.microsoft.com/exchange/services/2006/types">a:ErrorServerBusy</faultcode>` +
		`<faultstring xml:lang="en-US">The server cannot service this request right now. Try again later.</faultstring>` +
		`<detail><e:ResponseCode xmlns:e="http://schemas.microsoft.com/exchange/services/2006/errors">ErrorServerBusy</e:ResponseCode>` +
		`<e:Message xmlns:e="http://schemas.microsoft.com/exchange/services/2006/errors">The server cannot service this request right now. Try again later.</e:Message>` +
		`<t:MessageXml xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types"><t:Value Name="BackOffMilliseconds">` +
		strconv.Itoa(ms) + `</t:Value></t:MessageXml></detail></s:Fault>` + soapTail
}

func busyInner(op string, ms int) string {
	return soapHead + `<m:` + op + `Response ` + nsMT + `><m:ResponseMessages><m:` + op + `ResponseMessage ResponseClass="Error">` +
		`<m:MessageText>The server cannot service this request right now. Try again later.</m:MessageText>` +
		`<m:ResponseCode>ErrorServerBusy</m:ResponseCode><m:DescriptiveLinkKey>0</m:DescriptiveLinkKey>` +
		`<m:MessageXml><t:Value Name="BackOffMilliseconds">` + strconv.Itoa(ms) + `</t:Value></m:MessageXml>` +
		`</m:` + op + `ResponseMessage></m:ResponseMessages></m:` + op + `Response>` + soapTail
}

// iseInnerBusy is the documented HTTP 200 shape: ResponseCode
// ErrorInternalServerError with an inner ErrorServerBusy in MessageXml.
func iseInnerBusy(op string, ms int) string {
	return soapHead + `<m:` + op + `Response ` + nsMT + `><m:ResponseMessages><m:` + op + `ResponseMessage ResponseClass="Error">` +
		`<m:MessageText>An internal server error occurred. The operation failed.</m:MessageText>` +
		`<m:ResponseCode>ErrorInternalServerError</m:ResponseCode><m:DescriptiveLinkKey>0</m:DescriptiveLinkKey>` +
		`<m:MessageXml><t:Value Name="InnerErrorMessageText">The server cannot service this request right now. Try again later.</t:Value>` +
		`<t:Value Name="InnerErrorResponseCode">ErrorServerBusy</t:Value><t:Value Name="InnerErrorDescriptiveLinkKey">0</t:Value>` +
		`<t:Value Name="BackOffMilliseconds">` + strconv.Itoa(ms) + `</t:Value></m:MessageXml>` +
		`</m:` + op + `ResponseMessage></m:ResponseMessages></m:` + op + `Response>` + soapTail
}

// errorCode is an HTTP 200 response message failing with code.
func errorCode(op, code string) string {
	return soapHead + `<m:` + op + `Response ` + nsMT + `><m:ResponseMessages><m:` + op + `ResponseMessage ResponseClass="Error">` +
		`<m:MessageText>fake ` + code + `</m:MessageText><m:ResponseCode>` + code + `</m:ResponseCode><m:DescriptiveLinkKey>0</m:DescriptiveLinkKey>` +
		`</m:` + op + `ResponseMessage></m:ResponseMessages></m:` + op + `Response>` + soapTail
}

func (f *fakeEWS) serve(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	body := string(b)
	op := ""
	if m := reOp.FindStringSubmatch(body); m != nil {
		op = m[1]
	}
	f.mu.Lock()
	f.reqs = append(f.reqs, fakeReq{op: op, body: body})
	var fault string
	if len(f.faults) > 0 {
		fault, f.faults = f.faults[0], f.faults[1:]
	}
	if fault == "" && f.always != nil {
		fault = f.always[op]
	}
	if fault == "" && op == "GetItem" && f.failID != nil {
		if m := reItemID.FindStringSubmatch(body); m != nil {
			fault = f.failID[m[1]]
		}
	}
	slow := f.slow
	f.mu.Unlock()

	switch {
	case strings.HasPrefix(fault, "busy-fault:"):
		ms, _ := strconv.Atoi(strings.TrimPrefix(fault, "busy-fault:"))
		w.WriteHeader(500)
		_, _ = io.WriteString(w, busyFault(ms))
		return
	case strings.HasPrefix(fault, "busy-inner:"):
		ms, _ := strconv.Atoi(strings.TrimPrefix(fault, "busy-inner:"))
		_, _ = io.WriteString(w, busyInner(op, ms))
		return
	case strings.HasPrefix(fault, "ise-inner:"):
		ms, _ := strconv.Atoi(strings.TrimPrefix(fault, "ise-inner:"))
		_, _ = io.WriteString(w, iseInnerBusy(op, ms))
		return
	case strings.HasPrefix(fault, "code:"):
		_, _ = io.WriteString(w, errorCode(op, strings.TrimPrefix(fault, "code:")))
		return
	case fault == "html200":
		_, _ = io.WriteString(w, "<html><body>Please log in to the proxy</body></html>")
		return
	case fault == "503":
		w.WriteHeader(503)
		_, _ = io.WriteString(w, "<html>Service Unavailable</html>")
		return
	case fault == "slow":
		time.Sleep(slow)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	switch op {
	case "SyncFolderItems":
		from := 0
		if m := reSyncState.FindStringSubmatch(body); m != nil {
			from, _ = strconv.Atoi(m[1])
		}
		max, _ := strconv.Atoi(reMax.FindStringSubmatch(body)[1])
		to := min(from+max, len(f.inbox))
		var changes strings.Builder
		for _, m := range f.inbox[from:to] {
			fmt.Fprintf(&changes, `<t:Create><t:Message><t:ItemId Id="%s" ChangeKey="ck"/></t:Message></t:Create>`, m.id)
		}
		// Read-flag changes and updates are not new mail and must be ignored.
		changes.WriteString(`<t:ReadFlagChange><t:ItemId Id="read-flag-only" ChangeKey="ck"/><t:IsRead>true</t:IsRead></t:ReadFlagChange>`)
		fmt.Fprintf(w, soapHead+`<m:SyncFolderItemsResponse `+nsMT+`><m:ResponseMessages><m:SyncFolderItemsResponseMessage ResponseClass="Success">`+
			`<m:ResponseCode>NoError</m:ResponseCode><m:SyncState>ss-%d</m:SyncState><m:IncludesLastItemInRange>%t</m:IncludesLastItemInRange>`+
			`<m:Changes>%s</m:Changes></m:SyncFolderItemsResponseMessage></m:ResponseMessages></m:SyncFolderItemsResponse>`+soapTail,
			to, to == len(f.inbox), changes.String())
	case "GetItem":
		id := reItemID.FindStringSubmatch(body)[1]
		var m *fakeMail
		for _, x := range f.inbox {
			if x.id == id {
				m = x
			}
		}
		if m == nil {
			fmt.Fprint(w, soapHead+`<m:GetItemResponse `+nsMT+`><m:ResponseMessages><m:GetItemResponseMessage ResponseClass="Error">`+
				`<m:MessageText>The specified object was not found in the store.</m:MessageText><m:ResponseCode>ErrorItemNotFound</m:ResponseCode>`+
				`</m:GetItemResponseMessage></m:ResponseMessages></m:GetItemResponse>`+soapTail)
			return
		}
		if m.raw != "" {
			_, _ = io.WriteString(w, m.raw)
			return
		}
		fmt.Fprintf(w, soapHead+`<m:GetItemResponse `+nsMT+`><m:ResponseMessages><m:GetItemResponseMessage ResponseClass="Success">`+
			`<m:ResponseCode>NoError</m:ResponseCode><m:Items><t:Message><t:ItemId Id="%s" ChangeKey="ck"/>`+
			`<t:Subject>Subject %s</t:Subject><t:Body BodyType="Text">%s</t:Body>`+
			`<t:DateTimeReceived>%s</t:DateTimeReceived>`+
			`<t:ToRecipients><t:Mailbox><t:Name>Agent</t:Name><t:EmailAddress>agent@example.com</t:EmailAddress></t:Mailbox></t:ToRecipients>`+
			`<t:From><t:Mailbox><t:Name>Jane</t:Name><t:EmailAddress>jane@contoso.com</t:EmailAddress></t:Mailbox></t:From>`+
			`<t:IsRead>false</t:IsRead><t:ConversationId Id="conv-%s"/></t:Message></m:Items>`+
			`</m:GetItemResponseMessage></m:ResponseMessages></m:GetItemResponse>`+soapTail,
			m.id, m.id, m.body, m.received.UTC().Format(time.RFC3339), m.id)
	case "FindItem":
		max, _ := strconv.Atoi(reFindMax.FindStringSubmatch(body)[1])
		var items strings.Builder
		for i := len(f.inbox) - 1; i >= 0 && len(f.inbox)-i <= max; i-- { // newest first
			m := f.inbox[i]
			fmt.Fprintf(&items, `<t:Message><t:ItemId Id="%s" ChangeKey="ck"/><t:DateTimeReceived>%s</t:DateTimeReceived></t:Message>`,
				m.id, m.received.UTC().Format(time.RFC3339))
		}
		fmt.Fprintf(w, soapHead+`<m:FindItemResponse `+nsMT+`><m:ResponseMessages><m:FindItemResponseMessage ResponseClass="Success">`+
			`<m:ResponseCode>NoError</m:ResponseCode><m:RootFolder IncludesLastItemInRange="true"><t:Items>%s</t:Items></m:RootFolder>`+
			`</m:FindItemResponseMessage></m:ResponseMessages></m:FindItemResponse>`+soapTail, items.String())
	default:
		w.WriteHeader(400)
	}
}

// hookSink is the downstream webhook.
type hookSink struct {
	srv   *httptest.Server
	mu    sync.Mutex
	posts []string
}

func newHookSink(t *testing.T) *hookSink {
	h := &hookSink{}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.posts = append(h.posts, string(b))
		h.mu.Unlock()
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *hookSink) all() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.posts...)
}

// ewsHarness wires the v2 engine to the fake EWS with a controllable clock and
// the production EWS options (see cli.ewsEngineOptions).
type ewsHarness struct {
	t      *testing.T
	ews    *fakeEWS
	hook   *hookSink
	dir    string
	log    *bytes.Buffer
	now    time.Time
	opts   watch.EngineOptions
	client *ews.Client
	eng    *watch.Engine
}

const wmbx = "agent@example.com"

func newEWSHarness(t *testing.T) *ewsHarness {
	h := &ewsHarness{
		t: t, ews: newFakeEWS(t), hook: newHookSink(t), dir: t.TempDir(), log: &bytes.Buffer{},
		now: time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC),
		opts: watch.EngineOptions{
			Folder: "inbox", MaxBytes: 20000,
			PageSize: 100, MaxPagesPoll: 10, // production EWS defaults
			Breaker: true, BackoffBase: 30 * time.Second, YieldWindow: 60 * time.Second,
		},
	}
	cfg := &config.Config{EWSURL: h.ews.srv.URL, EWSUser: "DOM\\svc", AllowedMailboxes: []string{wmbx}}
	h.client = ews.New(cfg, "secret")
	hc := h.ews.srv.Client()
	hc.Timeout = 2 * time.Second
	h.client.SetHTTPClient(hc)
	h.client.URL = h.ews.srv.URL
	h.restart()
	return h
}

// restart builds a fresh Engine on the same state dir (a process restart).
func (h *ewsHarness) restart() {
	if h.eng != nil {
		h.eng.Close()
	}
	logger := watch.NewLogger(h.log)
	logger.Now = func() time.Time { return h.now }
	h.eng = &watch.Engine{
		Graph: ewsbackend.NewWatchReader(h.client), Hook: watch.NewHookClient(h.hook.srv.URL, "hook-token"),
		Store: watch.NewV2Store(h.dir), Opts: h.opts, Log: logger,
		Now: func() time.Time { return h.now }, Rand: func() float64 { return 0 },
	}
}

func (h *ewsHarness) poll() error { return h.eng.Poll(context.Background(), wmbx) }

func (h *ewsHarness) mustPoll() {
	h.t.Helper()
	if err := h.poll(); err != nil {
		h.t.Fatalf("poll: %v\nlog:\n%s", err, h.log)
	}
}

func (h *ewsHarness) advance(d time.Duration) { h.now = h.now.Add(d) }

func (h *ewsHarness) statePath() string {
	return watch.NewV2Store(h.dir).Path(wmbx, "inbox")
}

func (h *ewsHarness) state() watch.StateV2 {
	h.t.Helper()
	st, status, _, err := watch.NewV2Store(h.dir).Load(wmbx, "inbox")
	if err != nil || status != watch.LoadOK {
		h.t.Fatalf("load v2: status=%v err=%v", status, err)
	}
	return st
}

// rawState returns the state file as a generic JSON map (what a monitor sees).
func (h *ewsHarness) rawState() map[string]any {
	h.t.Helper()
	b, err := os.ReadFile(h.statePath())
	if err != nil {
		h.t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		h.t.Fatal(err)
	}
	return m
}

func (h *ewsHarness) seed(n int) {
	for i := 0; i < n; i++ {
		h.ews.add(fmt.Sprintf("old-%05d", i), h.now.Add(-time.Duration(n-i)*time.Minute), "old body")
	}
}

// primed returns a harness whose prime (and first-run catch-up) is complete.
func primed(t *testing.T, n int) *ewsHarness {
	h := newEWSHarness(t)
	h.seed(n)
	h.mustPoll()
	if st := h.state(); st.Priming {
		t.Fatalf("prime of %d not complete after one poll", n)
	}
	h.ews.mu.Lock()
	h.ews.reqs = nil
	h.ews.mu.Unlock()
	return h
}

func TestEWSPrimeIsIDsOnlyWithoutBodyAndDeliversNothing(t *testing.T) {
	h := newEWSHarness(t)
	h.seed(450)
	h.mustPoll()

	syncs := 0
	for _, r := range h.ews.requests() {
		if strings.Contains(r.body, "item:Body") {
			t.Errorf("%s asks for item:Body during the prime", r.op)
		}
		if r.op != "SyncFolderItems" {
			continue
		}
		syncs++
		if !strings.Contains(r.body, "<t:BaseShape>IdOnly</t:BaseShape></m:ItemShape>") || strings.Contains(r.body, "AdditionalProperties") {
			t.Errorf("sync request is not IdOnly without properties: %s", r.body)
		}
		if !strings.Contains(r.body, "<m:MaxChangesReturned>100</m:MaxChangesReturned>") {
			t.Errorf("sync page size is not 100: %s", r.body)
		}
	}
	if syncs != 5 {
		t.Errorf("450 ids at 100/page = 5 sync pages, got %d", syncs)
	}
	if n := h.ews.count("GetItem"); n != 0 {
		t.Errorf("prime must not fetch messages, got %d GetItem", n)
	}
	if n := len(h.hook.all()); n != 0 {
		t.Errorf("prime must not POST, got %d", n)
	}
	st := h.state()
	if st.Priming || st.DeltaLink != "ss-450" || st.LastSuccessAt.IsZero() {
		t.Errorf("after prime: priming=%v delta=%q last_success=%v", st.Priming, st.DeltaLink, st.LastSuccessAt)
	}
}

func TestEWSPrimeIsBoundedPerPoll(t *testing.T) {
	h := newEWSHarness(t)
	h.seed(2500)
	h.mustPoll()
	if n := h.ews.count("SyncFolderItems"); n != 10 {
		t.Fatalf("first poll: %d sync pages, want 10 (MaxPagesPoll)", n)
	}
	st := h.state()
	if !st.Priming || st.NextLink != "ss-1000" || !st.LastSuccessAt.IsZero() {
		t.Fatalf("after one poll: priming=%v next=%q last_success=%v", st.Priming, st.NextLink, st.LastSuccessAt)
	}
	h.advance(30 * time.Second)
	h.mustPoll()
	if n := h.ews.count("SyncFolderItems"); n != 20 {
		t.Fatalf("second poll: %d sync pages in total, want 20", n)
	}
	h.advance(30 * time.Second)
	h.mustPoll()
	st = h.state()
	if st.Priming || st.DeltaLink != "ss-2500" {
		t.Fatalf("third poll should complete the prime: priming=%v delta=%q", st.Priming, st.DeltaLink)
	}
	if n := len(h.hook.all()); n != 0 {
		t.Errorf("prime delivered %d messages", n)
	}
}

func TestEWSNewMailIsFetchedAndPayloadKeepsTheContract(t *testing.T) {
	h := primed(t, 3)
	h.advance(30 * time.Second)
	h.ews.add("new-1", h.now, "Hello from Jane")
	h.mustPoll()

	posts := h.hook.all()
	if len(posts) != 1 {
		t.Fatalf("POSTs = %d, want 1", len(posts))
	}
	want := `{"source":"m365","account":"agent@example.com","messages":[{"id":"new-1","threadId":"conv-new-1",` +
		`"from":"jane@contoso.com","to":"agent@example.com","subject":"Subject new-1","date":"2026-12-21T09:00:30Z",` +
		`"snippet":"Hello from Jane","labels":["INBOX","UNREAD"]}]}`
	if posts[0] != want {
		t.Errorf("payload mismatch\n got: %s\nwant: %s", posts[0], want)
	}
	if n := h.ews.count("GetItem"); n != 1 {
		t.Errorf("GetItem = %d, want 1", n)
	}
	// The read-flag change in every sync page is not new mail.
	for _, p := range posts {
		if strings.Contains(p, "read-flag-only") {
			t.Error("a ReadFlagChange was delivered as new mail")
		}
	}
}

func TestEWSIncludeBodyDeliversTheBody(t *testing.T) {
	h := newEWSHarness(t)
	h.opts.IncludeBody = true
	h.restart()
	h.seed(1)
	h.mustPoll()
	h.advance(30 * time.Second)
	h.ews.add("new-1", h.now, "Full body text")
	h.mustPoll()
	posts := h.hook.all()
	if len(posts) != 1 || !strings.Contains(posts[0], `"body":"Full body text"`) {
		t.Fatalf("posts = %v", posts)
	}
}

func TestEWSBusyFaultIsHonouredAcrossRestartThenOneProbe(t *testing.T) {
	h := primed(t, 3)
	h.advance(30 * time.Second)
	h.ews.inject("busy-fault:120000")
	err := h.poll()
	if err == nil || !strings.Contains(err.Error(), "Exchange is busy (ErrorServerBusy), retry in 120 s") {
		t.Fatalf("poll error = %v", err)
	}
	st := h.state()
	if want := h.now.Add(120 * time.Second); !st.BackoffUntil.Equal(want) {
		t.Errorf("backoff_until = %v, want server's 120 s → %v", st.BackoffUntil, want)
	}
	if st.ConsecutiveFailures != 1 || st.ErrorClass != "throttled" {
		t.Errorf("consecutive_failures=%d error_class=%q", st.ConsecutiveFailures, st.ErrorClass)
	}
	raw := h.rawState()
	if raw["version"] != float64(2) || raw["backoff_until"] != "2026-12-21T09:02:30Z" ||
		raw["consecutive_failures"] != float64(1) || raw["error_class"] != "throttled" {
		t.Errorf("state file keys: version=%v backoff_until=%v consecutive_failures=%v error_class=%v",
			raw["version"], raw["backoff_until"], raw["consecutive_failures"], raw["error_class"])
	}

	before := h.ews.count("")
	h.ews.add("new-1", h.now, "hi")
	for _, d := range []time.Duration{30 * time.Second, 30 * time.Second} {
		h.advance(d)
		h.mustPoll()
	}
	h.restart() // a restarted watcher honours the persisted backoff too
	h.advance(30 * time.Second)
	h.mustPoll()
	if n := h.ews.count(""); n != before {
		t.Fatalf("%d request(s) sent before backoff_until", n-before)
	}

	h.advance(31 * time.Second) // past backoff_until
	h.mustPoll()
	if n := h.ews.count(""); n != before+1 {
		t.Fatalf("after the backoff: %d request(s), want exactly 1 probe", n-before)
	}
	st = h.state()
	if st.ConsecutiveFailures != 1 || !st.BackoffUntil.IsZero() {
		t.Errorf("a good probe clears only backoff_until: failures=%d until=%v", st.ConsecutiveFailures, st.BackoffUntil)
	}
	if strings.Contains(h.log.String(), "backoff left") {
		t.Error("the breaker must not report closed after the probe alone")
	}
	if len(h.hook.all()) != 0 {
		t.Error("the probe poll must not deliver")
	}
	h.advance(30 * time.Second)
	h.mustPoll() // full poll: sync + delivery succeed → breaker closed
	if got := h.hook.all(); len(got) != 1 || !strings.Contains(got[0], `"id":"new-1"`) {
		t.Errorf("after the probe the next poll delivers: %v", got)
	}
	st = h.state()
	if st.ConsecutiveFailures != 0 || !st.BackoffUntil.IsZero() {
		t.Errorf("a full good poll must reset the breaker: %d, %v", st.ConsecutiveFailures, st.BackoffUntil)
	}
	raw = h.rawState()
	if _, ok := raw["backoff_until"]; ok {
		t.Error("backoff_until must be omitted after the reset")
	}
	if _, ok := raw["consecutive_failures"]; ok {
		t.Error("consecutive_failures must be omitted after the reset")
	}

	log := h.log.String()
	if !strings.Contains(log, "watch agent@example.com: backoff entered (throttled, 1 consecutive failure(s)): no request to this mailbox before 2026-12-21T09:02:30Z (in 2m0s)") {
		t.Errorf("missing entering line:\n%s", log)
	}
	if !strings.Contains(log, "m365 mail watch: agent@example.com: backoff left after 1 consecutive failure(s); requests resumed") {
		t.Errorf("missing leaving line:\n%s", log)
	}
	if strings.Contains(log, h.ews.srv.URL) || strings.Contains(log, "ss-") || strings.Contains(log, "hook-token") {
		t.Errorf("log leaks URL/cursor/token:\n%s", log)
	}
}

func TestEWSBusyInnerOnGetItemStopsDeliveryAndBacksOff(t *testing.T) {
	h := primed(t, 1)
	h.advance(30 * time.Second)
	h.ews.add("new-1", h.now, "a")
	h.ews.add("new-2", h.now, "b")
	h.ews.inject("", "busy-inner:45000") // sync ok, first GetItem busy (HTTP 200)
	if err := h.poll(); err == nil {
		t.Fatal("want the busy error")
	}
	if n := h.ews.count("GetItem"); n != 1 {
		t.Errorf("GetItem = %d, want 1 (no burst after busy)", n)
	}
	st := h.state()
	if st.ConsecutiveFailures != 1 || !st.BackoffUntil.Equal(h.now.Add(45*time.Second)) || st.ErrorClass != "throttled" {
		t.Errorf("breaker: failures=%d until=%v class=%q", st.ConsecutiveFailures, st.BackoffUntil, st.ErrorClass)
	}
	if len(st.Pending) != 2 || st.DeltaLink != "ss-3" {
		t.Errorf("cursor must advance with both pending: pending=%d delta=%q", len(st.Pending), st.DeltaLink)
	}
}

func TestEWSBusyInnerOnSync(t *testing.T) {
	h := primed(t, 1)
	h.advance(30 * time.Second)
	h.ews.inject("busy-inner:5000")
	if err := h.poll(); err == nil {
		t.Fatal("want the busy error")
	}
	st := h.state()
	// The server's 5 s is shorter than the breaker's first wait (30 s).
	if !st.BackoffUntil.Equal(h.now.Add(30*time.Second)) || st.ErrorClass != "throttled" {
		t.Errorf("until=%v class=%q", st.BackoffUntil, st.ErrorClass)
	}
}

func TestEWSHTTP503IsThrottledAndBacksOffExponentiallyCappedAt30m(t *testing.T) {
	h := primed(t, 1)
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute,
		16 * time.Minute, 30 * time.Minute, 30 * time.Minute}
	for i, w := range want {
		h.advance(time.Second)
		if st := h.state(); h.now.Before(st.BackoffUntil) {
			h.now = st.BackoffUntil
		}
		before := h.ews.count("")
		h.ews.inject("503")
		if err := h.poll(); err == nil {
			t.Fatalf("failure %d: want an error", i+1)
		}
		if n := h.ews.count("") - before; n != 1 {
			t.Fatalf("failure %d: %d requests, want 1 probe", i+1, n)
		}
		st := h.state()
		if got := st.BackoffUntil.Sub(h.now); got != w || st.ConsecutiveFailures != i+1 || st.ErrorClass != "throttled" {
			t.Errorf("failure %d: wait %s (want %s), failures %d, class %q", i+1, got, w, st.ConsecutiveFailures, st.ErrorClass)
		}
	}
}

func TestEWSSlowResponseIsTransientAndBacksOff(t *testing.T) {
	h := primed(t, 1)
	hc := h.ews.srv.Client()
	hc.Timeout = 50 * time.Millisecond
	h.client.SetHTTPClient(hc)
	h.ews.slow = 300 * time.Millisecond
	h.ews.inject("slow")
	h.advance(30 * time.Second)
	if err := h.poll(); err == nil {
		t.Fatal("want a timeout")
	}
	st := h.state()
	if st.ConsecutiveFailures != 1 || st.ErrorClass != "transient" || !st.BackoffUntil.Equal(h.now.Add(30*time.Second)) {
		t.Errorf("failures=%d class=%q until=%v", st.ConsecutiveFailures, st.ErrorClass, st.BackoffUntil)
	}
}

func TestEWSControlCharactersInABodyDoNotBlockTheMailbox(t *testing.T) {
	h := primed(t, 1)
	h.advance(30 * time.Second)
	h.ews.add("raw-ctl", h.now, "before\x01after")
	h.ews.add("ref-ctl", h.now, "before&#x1;after")
	h.ews.add("clean", h.now, "plain")
	h.mustPoll()
	posts := h.hook.all()
	if len(posts) != 3 {
		t.Fatalf("POSTs = %d, want 3:\n%s", len(posts), h.log)
	}
	for _, p := range posts[:2] {
		if !strings.Contains(p, `"snippet":"before`+"\uFFFD"+`after"`) {
			t.Errorf("control char not replaced by U+FFFD: %s", p)
		}
	}
}

func TestEWSUnreadableMailIsDroppedAndTheCursorAdvances(t *testing.T) {
	h := primed(t, 1)
	h.advance(30 * time.Second)
	bad := h.ews.add("bad", h.now, "")
	bad.raw = soapHead + `<m:GetItemResponse ` + nsMT + `><m:ResponseMessages><broken` // truncated SOAP
	h.ews.add("good", h.now, "fine")
	if err := h.poll(); err == nil { // first attempt fails for "bad"; "good" is delivered
		t.Fatal("want the fetch error for the unreadable mail")
	}
	if got := h.hook.all(); len(got) != 1 || !strings.Contains(got[0], `"id":"good"`) {
		t.Fatalf("the good mail must not wait for the bad one: %v", got)
	}
	if st := h.state(); st.DeltaLink != "ss-3" || st.ConsecutiveFailures != 0 {
		t.Fatalf("cursor/breaker: delta=%q failures=%d", st.DeltaLink, st.ConsecutiveFailures)
	}
	for i := 0; i < 5; i++ {
		h.advance(5 * time.Minute)
		_ = h.poll()
	}
	st := h.state()
	if len(st.Pending) != 0 || st.DroppedByReason["fetch_400"] != 1 {
		t.Errorf("bad mail must be dropped as fetch_400: pending=%d dropped=%v", len(st.Pending), st.DroppedByReason)
	}
	if st.ConsecutiveFailures != 0 || !st.BackoffUntil.IsZero() {
		t.Error("one unreadable mail must not open the breaker")
	}
}

func TestEWSWatcherYieldsToInteractiveUse(t *testing.T) {
	h := primed(t, 1)
	h.advance(30 * time.Second)
	if err := watch.MarkInteractive(h.dir, wmbx, h.now.Add(-10*time.Second)); err != nil {
		t.Fatal(err)
	}
	h.mustPoll()
	if n := h.ews.count(""); n != 0 {
		t.Fatalf("watcher sent %d request(s) within 60 s of interactive use", n)
	}
	h.advance(60 * time.Second)
	h.mustPoll()
	if n := h.ews.count(""); n == 0 {
		t.Fatal("watcher must poll again once the interactive window passed")
	}
}

func TestEWSWatchReaderCatchUpFiltersBySince(t *testing.T) {
	f := newFakeEWS(t)
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	f.add("older", now.Add(-2*time.Hour), "")
	f.add("newer", now.Add(-time.Minute), "")
	cfg := &config.Config{EWSURL: f.srv.URL, EWSUser: "DOM\\svc", AllowedMailboxes: []string{wmbx}}
	c := ews.New(cfg, "secret")
	c.SetHTTPClient(f.srv.Client())
	r := ewsbackend.NewWatchReader(c)
	got, err := r.GetForMailbox(context.Background(), wmbx,
		"mailFolders/inbox/messages?$filter=receivedDateTime+ge+"+now.Add(-time.Hour).Format(time.RFC3339)+
			"&$orderby=receivedDateTime+desc&$top=10&$select=id,receivedDateTime")
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"value":[{"id":"newer","receivedDateTime":"2026-12-21T08:59:00Z"}]}`; string(got) != want {
		t.Errorf("catch-up list = %s, want %s", got, want)
	}
}

// Review round 1 (GC 39c28a94) ------------------------------------------------

// An unknown or server-side EWS code on GetItem is transient: the mail stays
// pending (no fetch_400 drop) and the breaker opens.
func TestEWSServerSideCodesOnGetItemBackOffInsteadOfDropping(t *testing.T) {
	for code, class := range map[string]string{
		"ErrorExceededConnectionCount": "throttled", "ErrorTooManyObjectsOpened": "throttled",
		"ErrorInsufficientResources": "throttled", "ErrorADUnavailable": "transient",
		"ErrorMailboxFailover": "transient", "ErrorSomethingNew": "transient",
	} {
		t.Run(code, func(t *testing.T) {
			h := primed(t, 1)
			h.ews.add("new-1", h.now, "a")
			h.ews.always = map[string]string{"GetItem": "code:" + code}
			for i := 0; i < 12; i++ {
				h.advance(31 * time.Minute)
				_ = h.poll()
			}
			st := h.state()
			if len(st.Pending) != 1 || st.DroppedTotal != 0 {
				t.Errorf("mail dropped during %s: pending=%d dropped=%v", code, len(st.Pending), st.DroppedByReason)
			}
			if st.ErrorClass != class || st.ConsecutiveFailures == 0 {
				t.Errorf("class=%q failures=%d, want %q and an open breaker", st.ErrorClass, st.ConsecutiveFailures, class)
			}
		})
	}
}

// Server-side codes on SyncFolderItems never count as a stuck cursor: no
// re-prime, however long they last.
func TestEWSServerSideCodesOnSyncNeverRePrime(t *testing.T) {
	for _, code := range []string{"ErrorExceededConnectionCount", "ErrorADUnavailable", "ErrorMailboxMoveInProgress", "ErrorSomethingNew"} {
		t.Run(code, func(t *testing.T) {
			h := primed(t, 1)
			delta := h.state().DeltaLink
			h.ews.always = map[string]string{"SyncFolderItems": "code:" + code}
			for i := 0; i < 10; i++ {
				h.advance(31 * time.Minute)
				_ = h.poll()
			}
			st := h.state()
			if st.Priming || st.DeltaLink != delta || st.StuckCount != 0 {
				t.Errorf("%s re-primed or counted as stuck: priming=%v delta=%q stuck=%d", code, st.Priming, st.DeltaLink, st.StuckCount)
			}
			if st.ConsecutiveFailures < 5 {
				t.Errorf("breaker not open: failures=%d", st.ConsecutiveFailures)
			}
		})
	}
}

// Item-specific codes keep the poison path: dropped as fetch_400, cursor moved on.
func TestEWSItemCodeOnGetItemIsDroppedAsFetch400(t *testing.T) {
	h := primed(t, 1)
	h.ews.add("bad", h.now, "a")
	h.ews.always = map[string]string{"GetItem": "code:ErrorCorruptData"}
	for i := 0; i < 6; i++ {
		h.advance(5 * time.Minute)
		_ = h.poll()
	}
	st := h.state()
	if len(st.Pending) != 0 || st.DroppedByReason["fetch_400"] != 1 || st.ConsecutiveFailures != 0 {
		t.Errorf("pending=%d dropped=%v failures=%d", len(st.Pending), st.DroppedByReason, st.ConsecutiveFailures)
	}
}

// A cheap sync that works must not hide a GetItem that keeps failing: the
// backoff still grows to the cap.
func TestEWSBackoffGrowsWhenOnlyGetItemFails(t *testing.T) {
	h := primed(t, 1)
	h.ews.add("new-1", h.now, "a")
	h.ews.always = map[string]string{"GetItem": "busy-inner:1000"}
	var waits []time.Duration
	last := 0
	for i := 0; i < 400 && len(waits) < 9; i++ {
		h.advance(30 * time.Second) // poll interval
		if st := h.state(); h.now.Before(st.BackoffUntil) {
			h.now = st.BackoffUntil
		}
		_ = h.poll()
		if st := h.state(); st.ConsecutiveFailures > last {
			last = st.ConsecutiveFailures
			waits = append(waits, st.BackoffUntil.Sub(h.now))
		}
	}
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute,
		16 * time.Minute, 30 * time.Minute, 30 * time.Minute, 30 * time.Minute}
	if fmt.Sprint(waits) != fmt.Sprint(want) {
		t.Errorf("waits = %v, want %v", waits, want)
	}
}

// The documented HTTP 200 shape (ErrorInternalServerError with an inner
// ErrorServerBusy) is throttling with the server's BackOffMilliseconds.
func TestEWSInternalServerErrorWithInnerBusyIsThrottled(t *testing.T) {
	h := primed(t, 1)
	h.advance(30 * time.Second)
	h.ews.inject("ise-inner:90000")
	err := h.poll()
	if err == nil || !strings.Contains(err.Error(), "Exchange is busy (ErrorServerBusy), retry in 90 s") {
		t.Fatalf("err = %v", err)
	}
	st := h.state()
	if st.ErrorClass != "throttled" || !st.BackoffUntil.Equal(h.now.Add(90*time.Second)) {
		t.Errorf("class=%q until=%v", st.ErrorClass, st.BackoffUntil)
	}
}

// A proxy page with HTTP 200 is transient, not an unreadable (droppable) mail.
func TestEWSNonSOAP200IsTransientNotADrop(t *testing.T) {
	h := primed(t, 1)
	h.ews.add("new-1", h.now, "a")
	h.ews.always = map[string]string{"GetItem": "html200"}
	for i := 0; i < 8; i++ {
		h.advance(31 * time.Minute)
		_ = h.poll()
	}
	st := h.state()
	if len(st.Pending) != 1 || st.DroppedTotal != 0 || st.ErrorClass != "transient" || st.ConsecutiveFailures == 0 {
		t.Errorf("pending=%d dropped=%v class=%q failures=%d", len(st.Pending), st.DroppedByReason, st.ErrorClass, st.ConsecutiveFailures)
	}
}

// Transient catch-up failures do not use up the catch-up's attempts.
func TestEWSTransientCatchUpFailuresDoNotCountAsAttempts(t *testing.T) {
	h := newEWSHarness(t)
	h.seed(1)
	h.ews.always = map[string]string{"FindItem": "503"}
	for i := 0; i < 12; i++ {
		if st, status, _, _ := watch.NewV2Store(h.dir).Load(wmbx, "inbox"); status == watch.LoadOK && h.now.Before(st.BackoffUntil) {
			h.now = st.BackoffUntil
		}
		h.advance(time.Second)
		_ = h.poll()
	}
	st := h.state()
	if st.CatchUp == nil || st.CatchUp.Attempts != 0 {
		t.Fatalf("catch-up must survive transient failures: %+v", st.CatchUp)
	}
	h.ews.always = nil
	h.now = st.BackoffUntil.Add(time.Second)
	h.mustPoll() // probe
	h.advance(30 * time.Second)
	h.mustPoll() // full poll runs the catch-up
	if st := h.state(); st.CatchUp != nil || st.ConsecutiveFailures != 0 {
		t.Errorf("catch-up not done / breaker open: %+v %d", st.CatchUp, st.ConsecutiveFailures)
	}
}

// Continuous interactive use: the watcher yields at most 5 min in a row.
func TestEWSYieldIsCappedAndCaseInsensitive(t *testing.T) {
	h := primed(t, 1)
	polled := []int{}
	for i := 0; i < 14; i++ { // 7 minutes, interactive use every 30 s
		h.advance(30 * time.Second)
		if err := watch.MarkInteractive(h.dir, "Agent@Example.COM", h.now); err != nil {
			t.Fatal(err)
		}
		before := h.ews.count("")
		h.mustPoll()
		if h.ews.count("") > before {
			polled = append(polled, i)
		}
	}
	// Streak starts at i=0 (09:00:30); 5 min later (i=10) one poll runs anyway.
	if fmt.Sprint(polled) != "[10]" {
		t.Errorf("polls ran at %v, want [10]", polled)
	}
	log := h.log.String()
	if !strings.Contains(log, "agent@example.com: interactive use in the last 1m0s; watcher yields (at most 5m0s in a row)") ||
		!strings.Contains(log, "agent@example.com: yielded to interactive use for 5m0s; polling once anyway") {
		t.Errorf("missing yield log lines:\n%s", log)
	}
}

// A shutdown during the probe does not close the breaker.
func TestEWSCancelledProbeKeepsTheBreaker(t *testing.T) {
	h := primed(t, 1)
	h.ews.inject("503")
	h.advance(30 * time.Second)
	_ = h.poll()
	before := h.state()
	h.now = before.BackoffUntil.Add(time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = h.eng.Poll(ctx, wmbx)
	st := h.state()
	if st.ConsecutiveFailures != before.ConsecutiveFailures || !st.BackoffUntil.Equal(before.BackoffUntil) {
		t.Errorf("cancelled probe changed the breaker: %d/%v → %d/%v", before.ConsecutiveFailures, before.BackoffUntil, st.ConsecutiveFailures, st.BackoffUntil)
	}
}

// A backoff_until far in the future (clock jump, edited file) is clamped to 30 min.
func TestEWSBackoffUntilIsClampedOnLoad(t *testing.T) {
	h := primed(t, 1)
	st := h.state()
	st.BackoffUntil, st.ConsecutiveFailures = h.now.Add(10*time.Hour), 3
	if err := watch.NewV2Store(h.dir).Save(wmbx, "inbox", &st); err != nil {
		t.Fatal(err)
	}
	h.restart()
	h.mustPoll()
	h.advance(30*time.Minute + time.Second)
	h.mustPoll()
	if n := h.ews.count(""); n != 1 {
		t.Errorf("after the 30 min cap: %d request(s), want 1 probe", n)
	}
}

// Review round 2 (GC 39c28a94) ------------------------------------------------

// A poison mail whose GetItem always fails transiently does not block newer
// mail, and is dropped as fetch_failed once other fetches keep succeeding.
func TestEWSPoisonMailDoesNotBlockTheQueueAndIsDroppedAsFetchFailed(t *testing.T) {
	h := primed(t, 1)
	h.ews.add("poison", h.now, "x")
	h.ews.add("good-0", h.now, "fine")
	h.ews.failID = map[string]string{"poison": "code:ErrorInternalServerError"}
	start := h.now
	var firstGood time.Duration
	n := 1
	for i := 0; i < 600; i++ { // 5 h of 30 s polls, new mail every 5 min
		h.advance(30 * time.Second)
		if i%10 == 9 {
			h.ews.add(fmt.Sprintf("good-%d", n), h.now, "fine")
			n++
		}
		_ = h.poll()
		if firstGood == 0 {
			for _, p := range h.hook.all() {
				if strings.Contains(p, `"id":"good-0"`) {
					firstGood = h.now.Sub(start)
				}
			}
		}
		if h.state().DroppedByReason["fetch_failed"] == 1 {
			break
		}
	}
	if firstGood == 0 || firstGood > 3*time.Minute {
		t.Errorf("good mail behind the poison delivered after %s, want within 3 min", firstGood)
	}
	st := h.state()
	if st.DroppedByReason["fetch_failed"] != 1 || st.DroppedTotal != 1 {
		t.Fatalf("poison not dropped as fetch_failed: %v", st.DroppedByReason)
	}
	for _, p := range st.Pending {
		if p.ID == "poison" {
			t.Error("poison still pending")
		}
	}
	got := map[string]bool{}
	for _, p := range h.hook.all() {
		var doc struct{ Messages []struct{ ID string } }
		_ = json.Unmarshal([]byte(p), &doc)
		got[doc.Messages[0].ID] = true
	}
	if got["poison"] {
		t.Error("poison delivered")
	}
	// Every good mail found before the drop was delivered or is still pending.
	pending := map[string]bool{}
	for _, p := range st.Pending {
		pending[p.ID] = true
	}
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("good-%d", i)
		if !got[id] && !pending[id] && i < n-1 {
			t.Errorf("%s lost", id)
		}
	}
	if !strings.Contains(h.log.String(), "its fetch failed 5 times while other messages were fetched fine") {
		t.Errorf("missing drop log line:\n%s", h.log)
	}
	if strings.Contains(h.log.String(), "poison") {
		t.Error("message id in the log")
	}
}

// If every fetch fails it stays the server's problem: nothing is dropped and
// the backoff grows to the cap.
func TestEWSAllFetchesFailingDropNothingAndBackoffGrowsToCap(t *testing.T) {
	h := primed(t, 1)
	h.ews.add("a", h.now, "x")
	h.ews.add("b", h.now, "y")
	h.ews.always = map[string]string{"GetItem": "code:ErrorInternalServerError"}
	capped := 0
	for i := 0; i < 2000 && capped < 3; i++ { // < 24 h
		h.advance(30 * time.Second)
		if st := h.state(); h.now.Before(st.BackoffUntil) {
			h.now = st.BackoffUntil
		}
		before := h.state().ConsecutiveFailures
		_ = h.poll()
		if st := h.state(); st.ConsecutiveFailures > before && st.BackoffUntil.Sub(h.now) == 30*time.Minute {
			capped++
		}
	}
	st := h.state()
	if capped < 3 {
		t.Errorf("backoff never reached the 30 min cap (failures=%d)", st.ConsecutiveFailures)
	}
	if st.DroppedTotal != 0 || len(st.Pending) != 2 {
		t.Errorf("dropped=%v pending=%d, want nothing dropped", st.DroppedByReason, len(st.Pending))
	}
	if h.now.Sub(time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)) >= 24*time.Hour {
		t.Fatal("test ran into the 24 h expiry; shorten it")
	}
}

// A forced poll that lands inside an open backoff sends nothing and does not
// restart the 5-min yield streak: the first poll after the backoff runs.
func TestEWSForcedYieldPollInsideBackoffDoesNotRestartTheStreak(t *testing.T) {
	h := primed(t, 1)
	h.advance(30 * time.Second)
	h.ews.inject("busy-fault:420000") // 7 min
	_ = h.poll()
	h.restart() // only the persisted backoff_until remains (no in-memory Retry-After)
	until := h.state().BackoffUntil
	sentAt := time.Time{}
	for i := 0; i < 30 && sentAt.IsZero(); i++ {
		h.advance(30 * time.Second)
		if err := watch.MarkInteractive(h.dir, wmbx, h.now); err != nil {
			t.Fatal(err)
		}
		before := h.ews.count("")
		_ = h.poll()
		if h.ews.count("") > before {
			sentAt = h.now
		}
	}
	if sentAt.IsZero() || sentAt.Sub(until) >= 30*time.Second {
		t.Errorf("first request at %v, backoff until %v: want the first poll after the backoff", sentAt, until)
	}
}

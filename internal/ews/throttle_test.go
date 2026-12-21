package ews

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

const busyFaultTmpl = `<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><s:Fault>` +
	`<faultcode xmlns:a="http://schemas.microsoft.com/exchange/services/2006/types">a:ErrorServerBusy</faultcode>` +
	`<faultstring xml:lang="en-US">The server cannot service this request right now. Try again later.</faultstring>` +
	`<detail><e:ResponseCode xmlns:e="http://schemas.microsoft.com/exchange/services/2006/errors">ErrorServerBusy</e:ResponseCode>` +
	`<e:Message xmlns:e="http://schemas.microsoft.com/exchange/services/2006/errors">The server cannot service this request right now. Try again later.</e:Message>` +
	`<t:MessageXml xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types"><t:Value Name="BackOffMilliseconds">MS</t:Value></t:MessageXml>` +
	`</detail></s:Fault></s:Body></s:Envelope>`

const busyInnerTmpl = `<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>` +
	`<m:FindItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">` +
	`<m:ResponseMessages><m:FindItemResponseMessage ResponseClass="Error"><m:MessageText>busy</m:MessageText>` +
	`<m:ResponseCode>ErrorServerBusy</m:ResponseCode><m:DescriptiveLinkKey>0</m:DescriptiveLinkKey>` +
	`<m:MessageXml><t:Value Name="BackOffMilliseconds">MS</t:Value></m:MessageXml>` +
	`</m:FindItemResponseMessage></m:ResponseMessages></m:FindItemResponse></s:Body></s:Envelope>`

// scripted answers the n-th request with steps[n] ("fault:<ms>", "inner:<ms>",
// "503", or "ok").
func scripted(t *testing.T, steps ...string) (*Client, *int) {
	n := 0
	c, _ := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		step := "ok"
		if n < len(steps) {
			step = steps[n]
		}
		n++
		switch {
		case strings.HasPrefix(step, "fault:"):
			w.WriteHeader(500)
			_, _ = io.WriteString(w, strings.Replace(busyFaultTmpl, "MS", strings.TrimPrefix(step, "fault:"), 1))
		case strings.HasPrefix(step, "inner:"):
			_, _ = io.WriteString(w, strings.Replace(busyInnerTmpl, "MS", strings.TrimPrefix(step, "inner:"), 1))
		case step == "503":
			w.WriteHeader(503)
			_, _ = io.WriteString(w, "Service Unavailable")
		default:
			_, _ = io.WriteString(w, findItemSuccess)
		}
	})
	return c, &n
}

func TestServerBusyIsTypedFromFaultAndInnerResponse(t *testing.T) {
	for _, step := range []string{"fault:297749", "inner:297749"} {
		c, _ := scripted(t, step)
		_, err := c.FindInbox(context.Background(), mbx, 5)
		var e *Error
		if !errors.As(err, &e) {
			t.Fatalf("%s: want *Error, got %T %v", step, err, err)
		}
		if e.Code != "ErrorServerBusy" || e.BackOff != 297749*time.Millisecond || !e.Throttled() ||
			e.RetryAfterDuration() != e.BackOff || e.HTTPStatus() != 503 {
			t.Errorf("%s: %+v", step, e)
		}
		if got := err.Error(); got != "Exchange is busy (ErrorServerBusy), retry in 298 s" {
			t.Errorf("%s: message %q", step, got)
		}
	}
}

func TestHTTP503IsThrottled(t *testing.T) {
	c, _ := scripted(t, "503")
	_, err := c.FindInbox(context.Background(), mbx, 5)
	var e *Error
	if !errors.As(err, &e) || !e.Throttled() || e.HTTPStatus() != 503 {
		t.Fatalf("503: %#v", err)
	}
}

func TestErrorCodesMapToEngineStatuses(t *testing.T) {
	for code, want := range map[string]int{
		"ErrorItemNotFound": 404, "ErrorInvalidSyncStateData": 410, "ErrorImpersonateUserDenied": 403,
		"ErrorInvalidIdMalformed": 400, "ErrorCorruptData": 400, "ErrorInternalServerTransientError": 503,
	} {
		e := &Error{Code: code}
		if got := e.HTTPStatus(); got != want {
			t.Errorf("%s → %d, want %d", code, got, want)
		}
	}
	if !(&Error{Code: "ErrorInvalidSyncStateData"}).SyncStateLost() {
		t.Error("ErrorInvalidSyncStateData must be a lost sync state")
	}
	if (&Error{Unreadable: true, Status: 200}).HTTPStatus() != 400 {
		t.Error("an unreadable response is a per-item 400")
	}
}

func TestInteractiveRetriesOnceAfterShortBackoff(t *testing.T) {
	for _, step := range []string{"fault:2000", "inner:2000"} {
		c, n := scripted(t, step, "ok")
		c.BusyRetryMax = 10 * time.Second
		var slept []time.Duration
		c.Sleep = func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }
		if _, err := c.FindInbox(context.Background(), mbx, 5); err != nil {
			t.Fatalf("%s: retry should succeed: %v", step, err)
		}
		if *n != 2 || len(slept) != 1 || slept[0] != 2*time.Second {
			t.Errorf("%s: requests=%d slept=%v, want 2 requests after one 2s wait", step, *n, slept)
		}
	}
}

func TestInteractiveRetriesOnlyOnce(t *testing.T) {
	c, n := scripted(t, "fault:2000", "fault:2000", "ok")
	c.BusyRetryMax = 10 * time.Second
	c.Sleep = func(context.Context, time.Duration) error { return nil }
	_, err := c.FindInbox(context.Background(), mbx, 5)
	if err == nil || !strings.Contains(err.Error(), "Exchange is busy") || *n != 2 {
		t.Fatalf("err=%v requests=%d, want busy after exactly 2", err, *n)
	}
}

func TestInteractiveFailsFastOnLongBackoff(t *testing.T) {
	c, n := scripted(t, "fault:30000", "ok")
	c.BusyRetryMax = 10 * time.Second
	c.Sleep = func(context.Context, time.Duration) error { t.Fatal("must not wait 30 s"); return nil }
	_, err := c.FindInbox(context.Background(), mbx, 5)
	if err == nil || err.Error() != "Exchange is busy (ErrorServerBusy), retry in 30 s" || *n != 1 {
		t.Fatalf("err=%v requests=%d", err, *n)
	}
}

func TestWatcherClientNeverRetriesBusy(t *testing.T) {
	c, n := scripted(t, "fault:1000", "ok")
	c.Sleep = func(context.Context, time.Duration) error { t.Fatal("watcher client must not wait"); return nil }
	if _, err := c.FindInbox(context.Background(), mbx, 5); err == nil || *n != 1 {
		t.Fatalf("err=%v requests=%d", err, *n)
	}
}

func TestSanitizeXMLReplacesIllegalCharacters(t *testing.T) {
	for in, want := range map[string]string{
		"a\x01b":              "a\uFFFDb",
		"a&#x1;b":             "a\uFFFDb",
		"a&#X1F;b":            "a\uFFFDb",
		"a&#1;b":              "a\uFFFDb",
		"a&#xFFFE;b":          "a\uFFFDb",
		"a&#xD800;b":          "a\uFFFDb",
		"a&#x110000;b":        "a\uFFFDb",
		"a\xffb":              "a\uFFFDb",
		"a&#x41;&#65;&#x9;b":  "a&#x41;&#65;&#x9;b",
		"tab\tnl\ncr\r ok äö": "tab\tnl\ncr\r ok äö",
		"emoji 😀 &amp; &lt;":  "emoji 😀 &amp; &lt;",
	} {
		if got := string(sanitizeXML([]byte(in))); got != want {
			t.Errorf("sanitizeXML(%q) = %q, want %q", in, got, want)
		}
	}
	clean := []byte("<a>fine</a>")
	if out := sanitizeXML(clean); &out[0] != &clean[0] {
		t.Error("legal input must be returned without copying")
	}
}

func TestGetMessageWithControlCharacterParses(t *testing.T) {
	for _, body := range []string{"x\x01y", "x&#x1;y"} {
		c, _ := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `<?xml version="1.0"?><soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/"><soap:Body>`+
				`<m:GetItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">`+
				`<m:ResponseMessages><m:GetItemResponseMessage ResponseClass="Success"><m:ResponseCode>NoError</m:ResponseCode>`+
				`<m:Items><t:Message><t:ItemId Id="A"/><t:Body BodyType="Text">`+body+`</t:Body></t:Message></m:Items>`+
				`</m:GetItemResponseMessage></m:ResponseMessages></m:GetItemResponse></soap:Body></soap:Envelope>`)
		})
		it, err := c.GetMessage(context.Background(), mbx, "A")
		if err != nil {
			t.Fatalf("%q: %v", body, err)
		}
		if it.Body.Content != "x\uFFFDy" {
			t.Errorf("%q: body %q", body, it.Body.Content)
		}
	}
}

func TestSyncInboxIDsIsIdOnlyAndReturnsCreatedOnly(t *testing.T) {
	c, req := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `<soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/"><soap:Body>`+
			`<m:SyncFolderItemsResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">`+
			`<m:ResponseMessages><m:SyncFolderItemsResponseMessage ResponseClass="Success"><m:ResponseCode>NoError</m:ResponseCode>`+
			`<m:SyncState>S2</m:SyncState><m:IncludesLastItemInRange>false</m:IncludesLastItemInRange><m:Changes>`+
			`<t:Create><t:Message><t:ItemId Id="N1"/></t:Message></t:Create>`+
			`<t:Update><t:Message><t:ItemId Id="U1"/></t:Message></t:Update>`+
			`<t:ReadFlagChange><t:ItemId Id="R1"/><t:IsRead>true</t:IsRead></t:ReadFlagChange>`+
			`<t:Delete><t:ItemId Id="D1"/></t:Delete>`+
			`</m:Changes></m:SyncFolderItemsResponseMessage></m:ResponseMessages></m:SyncFolderItemsResponse></soap:Body></soap:Envelope>`)
	})
	p, err := c.SyncInboxIDs(context.Background(), mbx, "S1", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Created) != 1 || p.Created[0] != "N1" || p.SyncState != "S2" || !p.More {
		t.Errorf("page = %+v", p)
	}
	if strings.Contains(*req, "AdditionalProperties") || strings.Contains(*req, "item:Body") ||
		!strings.Contains(*req, "<m:SyncState>S1</m:SyncState><m:MaxChangesReturned>100</m:MaxChangesReturned>") {
		t.Errorf("request = %s", *req)
	}
}

// Review round 1 (GC 39c28a94): unknown codes are transient, only an
// allowlist of item codes is per-item (400).
func TestCodeClassification(t *testing.T) {
	for code, want := range map[string]struct {
		status    int
		throttled bool
	}{
		"ErrorServerBusy":                     {503, true},
		"ErrorExceededConnectionCount":        {503, true},
		"ErrorExceededSubscriptionCount":      {503, true},
		"ErrorExceededFindCountLimit":         {503, true},
		"ErrorTooManyObjectsOpened":           {503, true},
		"ErrorInsufficientResources":          {503, true},
		"ErrorADUnavailable":                  {503, false},
		"ErrorMailboxFailover":                {503, false},
		"ErrorMailboxMoveInProgress":          {503, false},
		"ErrorInternalServerError":            {503, false},
		"ErrorSomethingNobodyKnows":           {503, false},
		"ErrorInvalidIdMalformed":             {400, false},
		"ErrorInvalidIdNotAnItemAttachmentId": {400, false},
		"ErrorCorruptData":                    {400, false},
		"ErrorItemCorrupt":                    {400, false},
		"ErrorItemNotFound":                   {404, false},
		"ErrorInvalidSyncStateData":           {410, false},
		"ErrorImpersonateUserDenied":          {403, false},
	} {
		e := &Error{Code: code, Status: 200}
		if e.HTTPStatus() != want.status || e.Throttled() != want.throttled {
			t.Errorf("%s → %d/%v, want %d/%v", code, e.HTTPStatus(), e.Throttled(), want.status, want.throttled)
		}
	}
}

const iseInnerBusyTmpl = `<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body>` +
	`<m:FindItemResponse xmlns:m="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:t="http://schemas.microsoft.com/exchange/services/2006/types">` +
	`<m:ResponseMessages><m:FindItemResponseMessage ResponseClass="Error"><m:MessageText>An internal server error occurred. The operation failed.</m:MessageText>` +
	`<m:ResponseCode>ErrorInternalServerError</m:ResponseCode><m:DescriptiveLinkKey>0</m:DescriptiveLinkKey>` +
	`<m:MessageXml><t:Value Name="InnerErrorMessageText">The server cannot service this request right now. Try again later.</t:Value>` +
	`<t:Value Name="InnerErrorResponseCode">ErrorServerBusy</t:Value><t:Value Name="InnerErrorDescriptiveLinkKey">0</t:Value>` +
	`<t:Value Name="BackOffMilliseconds">4000</t:Value></m:MessageXml>` +
	`</m:FindItemResponseMessage></m:ResponseMessages></m:FindItemResponse></s:Body></s:Envelope>`

func TestInternalServerErrorWithInnerBusyIsThrottledAndRetriedInteractively(t *testing.T) {
	n := 0
	c, _ := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		n++
		if n == 1 {
			_, _ = io.WriteString(w, iseInnerBusyTmpl)
			return
		}
		_, _ = io.WriteString(w, findItemSuccess)
	})
	_, err := c.FindInbox(context.Background(), mbx, 5)
	var e *Error
	if !errors.As(err, &e) || e.Code != "ErrorServerBusy" || e.BackOff != 4*time.Second || !e.Throttled() {
		t.Fatalf("want typed busy with 4 s, got %#v", err)
	}
	n = 0
	c.BusyRetryMax = 10 * time.Second
	c.Sleep = func(context.Context, time.Duration) error { return nil }
	if _, err := c.FindInbox(context.Background(), mbx, 5); err != nil || n != 2 {
		t.Fatalf("interactive retry: err=%v requests=%d", err, n)
	}
}

func TestFaultWithInnerBusyIsThrottled(t *testing.T) {
	c, _ := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(500)
		_, _ = io.WriteString(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><s:Fault>`+
			`<faultcode>a:ErrorInternalServerError</faultcode><faultstring>internal</faultstring><detail>`+
			`<e:ResponseCode xmlns:e="x">ErrorInternalServerError</e:ResponseCode>`+
			`<t:MessageXml xmlns:t="y"><t:Value Name="InnerErrorResponseCode">ErrorServerBusy</t:Value>`+
			`<t:Value Name="BackOffMilliseconds">7000</t:Value></t:MessageXml></detail></s:Fault></s:Body></s:Envelope>`)
	})
	_, err := c.FindInbox(context.Background(), mbx, 5)
	var e *Error
	if !errors.As(err, &e) || e.Code != "ErrorServerBusy" || e.BackOff != 7*time.Second {
		t.Fatalf("got %#v", err)
	}
}

func TestNonSOAP200IsTransientButBrokenSOAPIsUnreadable(t *testing.T) {
	for body, want := range map[string]struct {
		status     int
		unreadable bool
	}{
		"<html><body>proxy login</body></html>": {503, false},
		"":                                      {503, false},
		`<soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/"><soap:Body><broken`: {400, true},
	} {
		c, _ := testClient(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) })
		_, err := c.FindInbox(context.Background(), mbx, 5)
		var e *Error
		if !errors.As(err, &e) || e.HTTPStatus() != want.status || e.Unreadable != want.unreadable {
			t.Errorf("%q: got %#v", body, err)
		}
	}
}

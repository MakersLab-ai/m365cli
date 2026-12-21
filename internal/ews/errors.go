package ews

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// codeServerBusy is EWS throttling: "the server cannot service this request
// right now". It carries BackOffMilliseconds in MessageXml and arrives either
// as an HTTP 500 soap:Fault or as HTTP 200 with an inner ResponseCode.
// https://learn.microsoft.com/en-us/exchange/client-developer/exchange-web-services/ews-throttling-in-exchange
const codeServerBusy = "ErrorServerBusy"

// Error is a typed EWS failure. It answers the behaviour probes the watch
// engine asks for (HTTPStatus, RetryAfterDuration, Throttled, SyncStateLost),
// so the engine stays transport-neutral.
type Error struct {
	Op      string        // EWS operation for response-message errors ("GetItem"); empty for transport/fault errors
	Code    string        // EWS ResponseCode (e.g. ErrorServerBusy); empty for plain HTTP errors
	Status  int           // HTTP status of the response (0 if none)
	BackOff time.Duration // server-requested BackOffMilliseconds (ErrorServerBusy)
	// Unreadable: the response could not be parsed as XML. On a per-message
	// fetch this is a property of that one message, not of the server.
	Unreadable bool
	msg        string
}

func (e *Error) Error() string {
	if e.Code == codeServerBusy {
		if e.BackOff > 0 {
			return fmt.Sprintf("Exchange is busy (%s), retry in %d s", codeServerBusy, int(math.Ceil(e.BackOff.Seconds())))
		}
		return fmt.Sprintf("Exchange is busy (%s), retry later", codeServerBusy)
	}
	return e.msg
}

// throttleCodes are the EWS throttling errors (EWS throttling in Exchange,
// table 3, plus the resource-exhaustion codes Exchange answers under load).
var throttleCodes = map[string]bool{
	codeServerBusy:                   true,
	"ErrorExceededConnectionCount":   true,
	"ErrorExceededSubscriptionCount": true,
	"ErrorExceededFindCountLimit":    true,
	"ErrorTooManyObjectsOpened":      true,
	"ErrorInsufficientResources":     true,
}

// itemCodes are the EWS errors that concern this one item (or its id), not
// the server: retrying it later will not help, so the engine drops it after a
// few attempts (fetch_400). Everything not listed here or below is treated as
// transient, so a server under stress never makes us drop mail or re-prime.
var itemCodes = map[string]bool{
	"ErrorCorruptData":                         true,
	"ErrorItemCorrupt":                         true,
	"ErrorInvalidIdEmpty":                      true,
	"ErrorInvalidIdMalformed":                  true,
	"ErrorInvalidIdMalformedEwsLegacyIdFormat": true,
	"ErrorInvalidIdMonikerTooLong":             true,
	"ErrorInvalidIdNotAnItemAttachmentId":      true,
	"ErrorInvalidIdReturnedByResolveNames":     true,
	"ErrorInvalidIdStoreObjectIdTooLong":       true,
	"ErrorInvalidIdTooManyAttachmentLevels":    true,
	"ErrorInvalidIdXml":                        true,
	"ErrorInvalidItemForOperation":             true,
}

// authCodes: the service account may not reach this mailbox.
var authCodes = map[string]bool{
	"ErrorAccessDenied":          true,
	"ErrorImpersonateUserDenied": true,
	"ErrorImpersonationDenied":   true,
	"ErrorNonExistentMailbox":    true,
}

// Throttled: the server asked us to slow down (a throttling code, HTTP 429,
// or HTTP 503 = IIS request queue full).
func (e *Error) Throttled() bool {
	return throttleCodes[e.Code] || e.Status == 429 || e.Status == 503
}

// RetryAfterDuration is the server-requested backoff (0 if none).
func (e *Error) RetryAfterDuration() time.Duration { return e.BackOff }

// SyncStateLost: the stored SyncState is no longer accepted; re-sync from scratch.
func (e *Error) SyncStateLost() bool { return e.Code == "ErrorInvalidSyncStateData" }

// HTTPStatus maps the EWS error onto the HTTP status the watch engine reasons
// about: 404 gone, 400 this item is bad, 410 lost cursor, 401/403 auth, and
// 503 for everything else, i.e. throttling and any unknown code (fail safe:
// back off, never drop mail or re-prime because of an error we don't know).
func (e *Error) HTTPStatus() int {
	switch c := e.Code; {
	case c == "ErrorInvalidSyncStateData":
		return 410
	case c == "ErrorItemNotFound":
		return 404
	case authCodes[c]:
		return 403
	case itemCodes[c]:
		return 400
	case c != "":
		return 503 // throttling, ErrorADUnavailable, ErrorMailboxFailover, unknown, ...
	}
	if e.Unreadable {
		return 400 // a SOAP response for this one message cannot be read; the server is fine
	}
	if e.Status >= 400 {
		return e.Status // plain HTTP error (401, 429, 503, ...)
	}
	return 503 // HTTP 2xx that is not an EWS answer (proxy page, captive portal)
}

// messageXML is the MessageXml detail of a fault or response message, e.g.
// <t:Value Name="BackOffMilliseconds">297749</t:Value>.
type messageXML struct {
	Values []struct {
		Name  string `xml:"Name,attr"`
		Value string `xml:",chardata"`
	} `xml:"Value"`
}

// innerBusy: the HTTP 200 shape of throttling — ResponseCode
// ErrorInternalServerError with an inner ErrorServerBusy in MessageXml
// (<t:Value Name="InnerErrorResponseCode">ErrorServerBusy</t:Value>).
func (m messageXML) innerBusy() bool {
	for _, v := range m.Values {
		if strings.HasSuffix(v.Name, "ResponseCode") && strings.TrimSpace(v.Value) == codeServerBusy {
			return true
		}
	}
	return false
}

func (m messageXML) backOff() time.Duration {
	for _, v := range m.Values {
		if v.Name == "BackOffMilliseconds" {
			if ms, err := strconv.ParseInt(strings.TrimSpace(v.Value), 10, 64); err == nil && ms > 0 {
				return time.Duration(ms) * time.Millisecond
			}
		}
	}
	return 0
}

// respErr builds the typed error for a non-Success response message.
func respErr(op, code, text string, mx messageXML) error {
	return &Error{Op: op, Code: code, BackOff: mx.backOff(), msg: fmt.Sprintf("ews %s %s: %s", op, code, text)}
}

// anyResponse captures every response message of any operation, so a
// throttled answer is recognised generically: <XxxResponse><ResponseMessages>
// <XxxResponseMessage ResponseClass=".."><ResponseCode>..</ResponseCode>.
type anyResponse struct {
	Body struct {
		Resp struct {
			Messages struct {
				Items []struct {
					ResponseCode string     `xml:"ResponseCode"`
					MessageText  string     `xml:"MessageText"`
					MessageXML   messageXML `xml:"MessageXml"`
				} `xml:",any"`
			} `xml:"ResponseMessages"`
		} `xml:",any"`
	} `xml:"Body"`
}

// innerBusy returns a typed ErrorServerBusy when any response message of a
// (HTTP 200) response carries it, directly or as the inner code of an
// ErrorInternalServerError ("HTTP 200 … ErrorInternalServerError error code.
// An inner ErrorServerBusy error code may be present", EWS throttling doc). Throttling concerns the whole request, so
// one busy message makes the request busy.
func innerBusy(body []byte) error {
	if !bytes.Contains(body, []byte(codeServerBusy)) {
		return nil
	}
	var r anyResponse
	if xml.Unmarshal(body, &r) != nil {
		return nil
	}
	for _, m := range r.Body.Resp.Messages.Items {
		if strings.TrimSpace(m.ResponseCode) == codeServerBusy || m.MessageXML.innerBusy() {
			return &Error{Code: codeServerBusy, Status: 200, BackOff: m.MessageXML.backOff()}
		}
	}
	return nil
}

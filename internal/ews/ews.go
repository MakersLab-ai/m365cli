// Package ews is a thin Exchange Web Services (SOAP/XML) client for on-premise
// Exchange. It is the EWS counterpart of internal/graph: the central mailbox
// allowlist choke point. Every mailbox-scoped call goes through here and is
// refused for out-of-scope mailboxes before any network I/O.
//
// Auth is NTLM with a domain service account (go-ntlmssp); the account reaches
// each target mailbox via EWS ExchangeImpersonation. The client returns neutral
// Go structs (Item); mapping to the JSON output contract is the backend's job.
package ews

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/Azure/go-ntlmssp"

	"github.com/MakersLab-ai/m365cli/internal/config"
)

// Client talks EWS to a single on-premise endpoint as one service account.
type Client struct {
	URL      string
	User     string
	password string
	cfg      *config.Config
	http     *http.Client

	// BusyRetryMax > 0: wait out one ErrorServerBusy whose BackOffMilliseconds
	// is at most this long and retry once (interactive commands). 0 = never.
	BusyRetryMax time.Duration
	// Sleep replaces the backoff wait (tests). nil = a real, ctx-aware timer.
	Sleep func(ctx context.Context, d time.Duration) error
}

// New builds an NTLM-authenticated EWS client. password is the service
// account's secret (already read from ews_password_file); it is never logged.
func New(cfg *config.Config, password string) *Client {
	return &Client{
		URL:      cfg.EWSURL,
		User:     cfg.EWSUser,
		password: password,
		cfg:      cfg,
		http:     NewNTLMClient(),
	}
}

// NewNTLMClient returns an *http.Client whose transport performs the NTLM
// handshake. NTLM is connection-bound, so keep-alives must stay enabled (the
// default) and the client must be reused across requests.
func NewNTLMClient() *http.Client {
	return &http.Client{
		Timeout: 30 * time.Second,
		Transport: ntlmssp.Negotiator{
			RoundTripper: ntlmTransport(),
		},
	}
}

// ntlmTransport builds the underlying transport for NTLM. It MUST stay pinned to
// HTTP/1.1: the NTLM handshake is bound to a single TCP connection (challenge on
// the 401, response on the retry), which HTTP/2 multiplexing cannot express — over
// h2 the server never honours the type-3 message and every request dies as a bare
// 401. Exchange offers h2 via ALPN and a zero-value &http.Transport{} auto-upgrades
// to it, so the pin is what makes NTLM work at all (this is why curl, which drops
// to HTTP/1.1 for NTLM, succeeds where we used to fail). A non-nil empty
// TLSNextProto is the documented way to disable HTTP/2 on a Transport.
func ntlmTransport() *http.Transport {
	return &http.Transport{
		TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{},
	}
}

// SetHTTPClient overrides the transport (used by tests to inject a plain client
// pointed at an httptest server, bypassing NTLM).
func (c *Client) SetHTTPClient(h *http.Client) { c.http = h }

// post sends a SOAP envelope and returns the parsed response envelope. It fails
// loudly on HTTP errors and SOAP faults; ResponseMessage-level errors are left
// for the caller to inspect per operation, except ErrorServerBusy, which is
// returned as a typed *Error for every operation.
//
// With BusyRetryMax > 0 (interactive commands) an ErrorServerBusy whose
// BackOffMilliseconds is at most BusyRetryMax is waited out once and the
// request retried once; anything longer fails at once ("Exchange is busy,
// retry in N s"). The watcher leaves BusyRetryMax at 0: its circuit breaker
// handles throttling ("If you do get throttled, stop sending requests").
func (c *Client) post(ctx context.Context, body []byte) (*envelope, error) {
	env, err := c.postOnce(ctx, body)
	var e *Error
	if err == nil || c.BusyRetryMax <= 0 || !errors.As(err, &e) || e.Code != codeServerBusy ||
		e.BackOff <= 0 || e.BackOff > c.BusyRetryMax {
		return env, err
	}
	if serr := c.sleep(ctx, e.BackOff); serr != nil {
		return nil, err
	}
	return c.postOnce(ctx, body)
}

func (c *Client) sleep(ctx context.Context, d time.Duration) error {
	if c.Sleep != nil {
		return c.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c *Client) postOnce(ctx context.Context, body []byte) (*envelope, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	// go-ntlmssp converts these Basic credentials into the NTLM handshake.
	req.SetBasicAuth(c.User, c.password)
	req.Header.Set("Content-Type", "text/xml; charset=utf-8")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	// A plain NTLM auth failure is a bodyless 401; surface it distinctly.
	if resp.StatusCode == http.StatusUnauthorized {
		// Credentials only — a rejected impersonation is a soap:Fault
		// (ErrorImpersonateUserDenied) below, never a 401. Naming it here sent a
		// real diagnosis down the wrong path for days.
		return nil, &Error{Status: 401, msg: fmt.Sprintf("ews auth failed (401) for user %q — check ews_user (DOMAIN\\user) and ews_password_file", c.User)}
	}

	// One control character in one mail body must not fail the whole response.
	respBody = sanitizeXML(respBody)

	var env envelope
	// Faults arrive with HTTP 500 and a soap:Fault body; try to parse either way.
	if xmlErr := xml.Unmarshal(respBody, &env); xmlErr != nil {
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, &Error{Status: resp.StatusCode, msg: fmt.Sprintf("ews http %s: %s", resp.Status, truncate(respBody))}
		}
		if !reSOAPEnvelope.Match(respBody) {
			// HTTP 200 but no SOAP: a proxy or portal page, not Exchange. That
			// says nothing about the item; treat it as a transient failure.
			return nil, &Error{Status: resp.StatusCode, msg: fmt.Sprintf("ews: HTTP %d response is not SOAP (proxy page?): %v", resp.StatusCode, xmlErr)}
		}
		return nil, &Error{Status: resp.StatusCode, Unreadable: true, msg: fmt.Sprintf("ews: parse response: %v", xmlErr)}
	}
	if env.XMLName.Local != "Envelope" {
		// Well-formed XML/HTML that is not SOAP: a proxy page, not Exchange.
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, &Error{Status: resp.StatusCode, msg: fmt.Sprintf("ews http %s: %s", resp.Status, truncate(respBody))}
		}
		return nil, &Error{Status: resp.StatusCode, msg: fmt.Sprintf("ews: HTTP %d response is not SOAP (proxy page?)", resp.StatusCode)}
	}
	if f := env.Body.Fault; f != nil {
		code := strings.TrimSpace(f.Detail.ResponseCode)
		if code == "" {
			code = strings.TrimSpace(f.FaultCode)
		}
		msg := f.Detail.Message
		if msg == "" {
			msg = f.FaultString
		}
		e := &Error{Status: resp.StatusCode, BackOff: f.Detail.MessageXML.backOff(),
			msg: fmt.Sprintf("ews fault %s: %s", code, msg)}
		if i := strings.LastIndex(code, ":"); i >= 0 {
			code = code[i+1:] // "a:ErrorServerBusy" → ErrorServerBusy
		}
		if strings.HasPrefix(code, "Error") {
			e.Code = code
		}
		if f.Detail.MessageXML.innerBusy() {
			e.Code = codeServerBusy // ErrorInternalServerError with an inner ErrorServerBusy
		}
		return nil, e
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &Error{Status: resp.StatusCode, msg: fmt.Sprintf("ews http %s: %s", resp.Status, truncate(respBody))}
	}
	if err := innerBusy(respBody); err != nil {
		return nil, err
	}
	return &env, nil
}

// reSOAPEnvelope recognises a SOAP envelope start tag with any prefix.
var reSOAPEnvelope = regexp.MustCompile(`<([A-Za-z_][\w.-]*:)?Envelope[\s>]`)

// requireAllowed enforces the mailbox allowlist before any network I/O — the
// EWS choke point, mirroring internal/graph. Fail-closed: empty allowlist denies.
func (c *Client) requireAllowed(mailbox string) error {
	if !c.cfg.IsMailboxAllowed(mailbox) {
		return fmt.Errorf("mailbox %q is not in allowed_mailboxes (out of scope)", mailbox)
	}
	return nil
}

func truncate(b []byte) string {
	const max = 512
	if len(b) > max {
		return string(b[:max]) + "…"
	}
	return string(b)
}

// Package graph is a thin Microsoft Graph REST client. It is the central choke
// point for the mailbox allowlist: every mailbox-scoped call goes through
// GetForMailbox, which refuses out-of-scope mailboxes before any network I/O
// (defense-in-depth on top of RBAC-for-Applications).
package graph

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/MakersLab-ai/m365cli/internal/config"
)

// TokenSource provides app-only bearer tokens for Graph.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// Client talks to Microsoft Graph v1.0.
type Client struct {
	BaseURL string
	cfg     *config.Config
	tokens  TokenSource
	http    *http.Client
}

// New builds a Graph client bound to cfg's allowlists and a token source.
func New(cfg *config.Config, tokens TokenSource) *Client {
	return &Client{
		BaseURL: "https://graph.microsoft.com/v1.0",
		cfg:     cfg,
		tokens:  tokens,
		http:    &http.Client{Timeout: 30 * time.Second},
	}
}

// GetForMailbox performs GET /users/{mailbox}/{suffix} after verifying mailbox
// is permitted by allowed_mailboxes. Out-of-scope mailboxes fail before I/O.
func (c *Client) GetForMailbox(ctx context.Context, mailbox, suffix string) ([]byte, error) {
	path, err := c.mailboxPath(mailbox, suffix)
	if err != nil {
		return nil, err
	}
	return c.do(ctx, http.MethodGet, path, nil)
}

// PostForMailbox performs POST /users/{mailbox}/{suffix} with a JSON payload,
// after the same allowlist check. Out-of-scope mailboxes fail before I/O.
func (c *Client) PostForMailbox(ctx context.Context, mailbox, suffix string, payload []byte) ([]byte, error) {
	path, err := c.mailboxPath(mailbox, suffix)
	if err != nil {
		return nil, err
	}
	return c.do(ctx, http.MethodPost, path, payload)
}

// PatchForMailbox performs PATCH /users/{mailbox}/{suffix} with a JSON payload,
// after the same allowlist check. Used e.g. to set a draft reply's body.
func (c *Client) PatchForMailbox(ctx context.Context, mailbox, suffix string, payload []byte) ([]byte, error) {
	path, err := c.mailboxPath(mailbox, suffix)
	if err != nil {
		return nil, err
	}
	return c.do(ctx, http.MethodPatch, path, payload)
}

// DeleteForMailbox performs DELETE /users/{mailbox}/{suffix} after the same
// allowlist check. Out-of-scope mailboxes fail before I/O.
func (c *Client) DeleteForMailbox(ctx context.Context, mailbox, suffix string) error {
	path, err := c.mailboxPath(mailbox, suffix)
	if err != nil {
		return err
	}
	_, err = c.do(ctx, http.MethodDelete, path, nil)
	return err
}

// PutRawForMailbox performs PUT /users/{mailbox}/{suffix} with a raw body and an
// explicit content type (e.g. uploading file bytes to a drive). Out-of-scope
// mailboxes fail before I/O.
func (c *Client) PutRawForMailbox(ctx context.Context, mailbox, suffix, contentType string, payload []byte) ([]byte, error) {
	path, err := c.mailboxPath(mailbox, suffix)
	if err != nil {
		return nil, err
	}
	return c.doRaw(ctx, http.MethodPut, path, contentType, payload)
}

// PutUploadChunk sends one chunk of a file to a Graph upload session (the
// uploadUrl returned by createUploadSession). The URL is pre-authenticated and
// Microsoft rejects requests that also carry a bearer token, so no
// Authorization header is sent. It only accepts URLs on Microsoft's hosts (or
// on BaseURL's host, for tests), so a crafted response cannot redirect file
// bytes elsewhere.
func (c *Client) PutUploadChunk(ctx context.Context, uploadURL string, start, total int, chunk []byte) error {
	if !c.isUploadHost(uploadURL) {
		return fmt.Errorf("upload url is not on a Microsoft host: %q", uploadURL)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, bytes.NewReader(chunk))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+len(chunk)-1, total))
	req.ContentLength = int64(len(chunk))
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("upload chunk %d-%d: %s: %s", start, start+len(chunk)-1, resp.Status, string(body))
	}
	return nil
}

func (c *Client) isUploadHost(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	if base, err := url.Parse(c.BaseURL); err == nil && base.Host == u.Host && base.Scheme == u.Scheme {
		return true
	}
	if u.Scheme != "https" {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "graph.microsoft.com" || h == "outlook.office.com" || h == "outlook.office365.com" ||
		strings.HasSuffix(h, ".outlook.office.com") || strings.HasSuffix(h, ".outlook.office365.com")
}

// SearchSites performs GET /sites?search={query}. This is an intentionally
// UN-scoped discovery call (it does not consult allowed_sites): it only returns
// site metadata to help an operator find the site ID to add to the allowlist.
// Under Sites.Selected it returns the granted sites; broader directory search
// needs Sites.Read.All.
func (c *Client) SearchSites(ctx context.Context, query string) ([]byte, error) {
	return c.do(ctx, http.MethodGet, "/sites?search="+url.QueryEscape(query), nil)
}

// GetForSite performs GET /sites/{siteID}/{suffix} after verifying siteID is
// permitted by allowed_sites. This is the SharePoint counterpart to the mailbox
// choke point; out-of-scope sites fail before I/O.
func (c *Client) GetForSite(ctx context.Context, siteID, suffix string) ([]byte, error) {
	path, err := c.sitePath(siteID, suffix)
	if err != nil {
		return nil, err
	}
	return c.do(ctx, http.MethodGet, path, nil)
}

// PutRawForSite performs PUT /sites/{siteID}/{suffix} with a raw body (file
// bytes for `sp upload`) after the allowed_sites check. Out-of-scope sites fail
// before I/O.
func (c *Client) PutRawForSite(ctx context.Context, siteID, suffix, contentType string, payload []byte) ([]byte, error) {
	path, err := c.sitePath(siteID, suffix)
	if err != nil {
		return nil, err
	}
	return c.doRaw(ctx, http.MethodPut, path, contentType, payload)
}

// PatchForSite performs PATCH /sites/{siteID}/{suffix} with a JSON payload
// (e.g. a new parentReference for `sp move`) after the allowed_sites check.
func (c *Client) PatchForSite(ctx context.Context, siteID, suffix string, payload []byte) ([]byte, error) {
	path, err := c.sitePath(siteID, suffix)
	if err != nil {
		return nil, err
	}
	return c.do(ctx, http.MethodPatch, path, payload)
}

// MailboxDelta GETs a mailbox messages/delta resource: either an initial suffix
// (e.g. "mailFolders/inbox/messages/delta?$select=...") or an absolute
// deltaLink/nextLink returned by a previous call. It enforces the mailbox
// allowlist and, for absolute URLs, that they target the Graph host and the same
// mailbox — so a cursor can never be redirected off-tenant.
func (c *Client) MailboxDelta(ctx context.Context, mailbox, urlOrSuffix string) ([]byte, error) {
	return c.MailboxDeltaPage(ctx, mailbox, urlOrSuffix, 0)
}

// GetPageForMailbox GETs one page of a mailbox-scoped collection: either the
// initial suffix or an absolute @odata.nextLink from the previous page. A
// nextLink gets the same checks as a delta link (Graph host, same mailbox).
func (c *Client) GetPageForMailbox(ctx context.Context, mailbox, urlOrSuffix string) ([]byte, error) {
	return c.MailboxDeltaPage(ctx, mailbox, urlOrSuffix, 0)
}

// MailboxDeltaPage is MailboxDelta with a page-size hint: maxPageSize > 0 sends
// "Prefer: odata.maxpagesize=<n>" (documented for message delta; Graph may
// return fewer). The same allowlist and link checks apply.
func (c *Client) MailboxDeltaPage(ctx context.Context, mailbox, urlOrSuffix string, maxPageSize int) ([]byte, error) {
	if !c.cfg.IsMailboxAllowed(mailbox) {
		return nil, fmt.Errorf("mailbox %q is not in allowed_mailboxes (out of scope)", mailbox)
	}
	var hdr http.Header
	if maxPageSize > 0 {
		hdr = http.Header{"Prefer": []string{fmt.Sprintf("odata.maxpagesize=%d", maxPageSize)}}
	}
	if isAbsoluteURL(urlOrSuffix) {
		if !c.isGraphHost(urlOrSuffix) {
			return nil, fmt.Errorf("paging/delta url is not on the Microsoft Graph host")
		}
		if !strings.Contains(urlOrSuffix, "/users/"+url.PathEscape(mailbox)+"/") &&
			!strings.Contains(urlOrSuffix, "/users/"+mailbox+"/") {
			return nil, fmt.Errorf("paging/delta url does not belong to mailbox %q", mailbox)
		}
		return c.doRawHeaders(ctx, http.MethodGet, urlOrSuffix, "", nil, hdr)
	}
	return c.doRawHeaders(ctx, http.MethodGet, "/users/"+url.PathEscape(mailbox)+"/"+urlOrSuffix, "", nil, hdr)
}

func isAbsoluteURL(s string) bool {
	return strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://")
}

// isGraphHost accepts https://graph.microsoft.com/... and, for tests against an
// httptest server, links on BaseURL's own scheme+host.
func (c *Client) isGraphHost(raw string) bool {
	if strings.HasPrefix(raw, "https://graph.microsoft.com/") {
		return true
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	base, err := url.Parse(c.BaseURL)
	return err == nil && base.Host == u.Host && base.Scheme == u.Scheme
}

// mailboxPath enforces the allowlist and builds the scoped Graph path. This is
// the single choke point through which every mailbox-scoped call must pass.
func (c *Client) mailboxPath(mailbox, suffix string) (string, error) {
	if !c.cfg.IsMailboxAllowed(mailbox) {
		return "", fmt.Errorf("mailbox %q is not in allowed_mailboxes (out of scope)", mailbox)
	}
	return "/users/" + url.PathEscape(mailbox) + "/" + suffix, nil
}

// sitePath enforces allowed_sites and builds the scoped SharePoint path. Site
// IDs contain commas (host,siteGuid,webGuid); those are left intact (Graph
// expects them literally), only spaces would be escaped.
func (c *Client) sitePath(siteID, suffix string) (string, error) {
	if !c.cfg.IsSiteAllowed(siteID) {
		return "", fmt.Errorf("site %q is not in allowed_sites (out of scope)", siteID)
	}
	return "/sites/" + siteID + "/" + suffix, nil
}

// do issues a JSON request (Content-Type application/json for any body).
func (c *Client) do(ctx context.Context, method, path string, payload []byte) ([]byte, error) {
	return c.doRaw(ctx, method, path, "application/json", payload)
}

// doRaw issues an authenticated request with an explicit body content type and
// returns the body for 2xx responses, or an *APIError carrying the status.
func (c *Client) doRaw(ctx context.Context, method, path, contentType string, payload []byte) ([]byte, error) {
	return c.doRawHeaders(ctx, method, path, contentType, payload, nil)
}

// doRawHeaders is doRaw with extra request headers. Errors never carry the
// request's query string (see RedactURL): delta links hold sync tokens.
func (c *Client) doRawHeaders(ctx context.Context, method, path, contentType string, payload []byte, hdr http.Header) ([]byte, error) {
	token, err := c.tokens.Token(ctx)
	if err != nil {
		return nil, err
	}
	var bodyReader io.Reader
	if payload != nil {
		bodyReader = bytes.NewReader(payload)
	}
	target := path
	if !isAbsoluteURL(path) {
		target = c.BaseURL + path
	}
	req, err := http.NewRequestWithContext(ctx, method, target, bodyReader)
	if err != nil {
		return nil, redactTransportError(err)
	}
	for k, vs := range hdr {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", contentType)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, redactTransportError(err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, redactTransportError(err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, newAPIError(method, path, resp, respBody, time.Now())
	}
	return respBody, nil
}

// Package api is a client for JSON APIs that authenticate with a bearer token.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	headerTimeout    = 30 * time.Second // until a response starts
	requestTimeout   = 2 * time.Minute  // until it ends: users can make it large, and a slow link then needs the time
	maxResponseBytes = 1 << 30          // far above the 32 MiB of text that a user can store in Authentik
	maxErrorBytes    = 512
)

// streaming decodes as encoding/json does, except for how it reports errors: for that, encoding/json keeps the whole
// response in memory. This way, only one text at a time is, and what no field asks for is checked, but skipped.
var streaming = jsonv2.JoinOptions(json.DefaultOptionsV1(), json.ReportErrorsWithLegacySemantics(false))

type Client struct {
	baseURL          *url.URL
	token            string
	httpClient       *http.Client
	maxResponseBytes int64
}

func New(baseURL *url.URL, token string) *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// HTTP/2 keeps a connection after a timeout. Without pings, one that went silent would fail every request.
	transport.HTTP2 = &http.HTTP2Config{SendPingTimeout: 15 * time.Second, PingTimeout: 5 * time.Second}
	transport.ResponseHeaderTimeout = headerTimeout
	return &Client{
		baseURL:          baseURL,
		token:            token,
		maxResponseBytes: maxResponseBytes,
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   requestTimeout,
			// A redirect can only be a misconfiguration; never send the token anywhere else.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// StatusError is an answer with a status other than 2xx. Body is its beginning.
type StatusError struct{ Status, Body string }

func (e *StatusError) Error() string { return fmt.Sprintf("%s: %q", e.Status, e.Body) }

type maskedError struct {
	msg string
	err error
}

func (e *maskedError) Error() string { return e.msg }
func (e *maskedError) Unwrap() error { return e.err }

func (c *Client) Get(ctx context.Context, path string, query url.Values, out any) error {
	return c.do(ctx, http.MethodGet, path, query, nil, out)
}

// Post sends body as JSON, or no body when it's nil.
func (c *Client) Post(ctx context.Context, path string, body any) error {
	return c.do(ctx, http.MethodPost, path, nil, body, nil)
}

func (c *Client) Put(ctx context.Context, path string, body any) error {
	return c.do(ctx, http.MethodPut, path, nil, body, nil)
}

// do masks the token in every error: a server can repeat it in an error page, but also in a status or a header that Go
// then quotes. Generated tokens have no characters that Go would escape there.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	if err := c.send(ctx, method, path, query, body, out); err != nil {
		return &maskedError{c.maskToken(err.Error()), err}
	}
	return nil
}

// maskToken keeps the length, so that cutting the text afterwards can't leave a part of a token.
func (c *Client) maskToken(s string) string {
	return strings.ReplaceAll(s, c.token, strings.Repeat("*", len(c.token)))
}

func (c *Client) send(ctx context.Context, method, path string, query url.Values, body, out any) error {
	var reqBody io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reqBody = bytes.NewReader(b)
	}
	endpoint := c.baseURL.JoinPath(path) //nolint:gosec // G125: callers build paths from constants and IDs
	endpoint.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), reqBody)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// Reads far enough to find a token that starts within the limit.
		page, _ := io.ReadAll(io.LimitReader(resp.Body, int64(maxErrorBytes+len(c.token)-1)))
		msg := c.maskToken(string(page))
		msg = strings.TrimSpace(msg[:min(len(msg), maxErrorBytes)])
		return fmt.Errorf("%s %s: %w", method, endpoint.Redacted(), &StatusError{c.maskToken(resp.Status), msg})
	}
	if out == nil {
		return nil
	}
	err = jsonv2.UnmarshalRead(http.MaxBytesReader(nil, resp.Body, c.maxResponseBytes), out, streaming)
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		// MaxBytesReader is made for servers: its own error says that the request is too large.
		err = fmt.Errorf("it's larger than %d MiB", c.maxResponseBytes>>20)
	}
	if syntaxErr, ok := errors.AsType[*jsontext.SyntacticError](err); ok {
		// It names the place by the server's own keys, and shortens them. A shortened token couldn't be masked.
		syntaxErr.JSONPointer = ""
	}
	if err != nil {
		return fmt.Errorf("%s %s: decoding the response: %w", method, endpoint.Redacted(), err)
	}
	return nil
}

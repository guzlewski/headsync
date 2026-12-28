package api

import (
	"context"
	"crypto/tls"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

func newTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	base, err := url.Parse(server.URL + "/api")
	if err != nil {
		t.Fatal(err)
	}
	return New(base, "secret-token")
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func TestGetSendsTheTokenAndDecodesTheResponse(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		got := []string{r.Method, r.URL.RequestURI(), r.Header.Get("Authorization")}
		want := []string{"GET", "/api/users/?a=b", "Bearer secret-token"}
		if !slices.Equal(got, want) {
			t.Errorf("request %q, want %q", got, want)
		}
		writeJSON(w, map[string]string{"answer": "42"})
	})
	var out struct{ Answer string }

	err := client.Get(t.Context(), "users/", url.Values{"a": {"b"}}, &out)

	if err != nil || out.Answer != "42" {
		t.Errorf("answer %q, error %v", out.Answer, err)
	}
}

func TestSendWritesJSONOrNoBody(t *testing.T) {
	tests := []struct {
		name string
		send func(*Client, context.Context) error
		want []string
	}{
		{"put", func(c *Client, ctx context.Context) error { return c.Put(ctx, "policy", map[string]string{"q": "?"}) },
			[]string{"PUT", "/api/policy", "Bearer secret-token", "application/json", `{"q":"?"}`}},
		{"post", func(c *Client, ctx context.Context) error {
			return c.Post(ctx, "key/expire", map[string]string{"id": "7"})
		},
			[]string{"POST", "/api/key/expire", "Bearer secret-token", "application/json", `{"id":"7"}`}},
		{"post without a body", func(c *Client, ctx context.Context) error { return c.Post(ctx, "node/7/expire", nil) },
			[]string{"POST", "/api/node/7/expire", "Bearer secret-token", "", ""}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := newTestClient(t, func(_ http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				got := []string{r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), r.Header.Get("Content-Type"), string(body)}
				if !slices.Equal(got, tt.want) {
					t.Errorf("request %q, want %q", got, tt.want)
				}
			})

			if err := tt.send(client, t.Context()); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	elsewhere := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("%s redirect to another host followed", r.Method)
	}))
	defer elsewhere.Close()
	for _, status := range []int{301, 302, 303, 307, 308} {
		for name, target := range map[string]string{"same host": "/elsewhere", "another host": elsewhere.URL} {
			client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/user" {
					t.Errorf("%s redirect on the same host followed", r.Method)
					return
				}
				http.Redirect(w, r, target, status)
			})
			for method, err := range map[string]error{
				"GET":  client.Get(t.Context(), "user", nil, nil),
				"POST": client.Post(t.Context(), "user", nil),
				"PUT":  client.Put(t.Context(), "user", map[string]string{}),
			} {
				if err == nil || !strings.Contains(err.Error(), strconv.Itoa(status)+" "+http.StatusText(status)) {
					t.Errorf("%s, redirect %d to %s: error %v, want the status", method, status, name, err)
				}
			}
		}
	}
}

func TestFailedWritesAreReported(t *testing.T) {
	for name, tt := range map[string]struct {
		fail    http.HandlerFunc
		wantErr string
	}{
		"server error":       {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }, "500 Internal Server Error"},
		"dropped connection": {func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, "EOF"},
	} {
		t.Run(name, func(t *testing.T) {
			client := newTestClient(t, tt.fail)
			for method, err := range map[string]error{
				"POST": client.Post(t.Context(), "node/7/expire", nil),
				"PUT":  client.Put(t.Context(), "policy", map[string]string{}),
			} {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("%s: error %v, want %q", method, err, tt.wantErr)
				}
			}
		})
	}
}

func TestGetFailsOnAResponseThatIsNotCompleteJSON(t *testing.T) {
	for name, body := range map[string]string{
		"empty":          "",
		"HTML":           "<!DOCTYPE html><title>Sign in</title>",
		"cut off":        `{"nodes": [{"id": "1"}`,
		"more after it":  `{"nodes": [{"id": "1"}]}{"nodes": []}`,
		"broken skipped": `{"nodes": [{"id": "1"}], "skipped": ["\q"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) })
			var out struct{ Nodes []any }

			err := client.Get(t.Context(), "node", nil, &out)

			if err == nil || !strings.Contains(err.Error(), "/api/node: decoding the response: ") {
				t.Errorf("error %v, want a decoding error", err)
			}
		})
	}
}

func TestErrorsIncludeTheStatusAndATruncatedBody(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "denied"+strings.Repeat("x", 1000), http.StatusForbidden)
	})

	err := client.Get(t.Context(), "user", nil, nil)

	if err == nil {
		t.Fatal("no error")
	}
	if msg := err.Error(); !strings.HasSuffix(msg, `/api/user: 403 Forbidden: "denied`+strings.Repeat("x", 512-len("denied"))+`"`) {
		t.Errorf("error %q, want 403 with 512 bytes of the body", msg)
	}
}

// newRawClient gets the answer as it is, so that it can have any status and broken headers.
func newRawClient(t *testing.T, answer string) *Client {
	t.Helper()
	return newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = io.WriteString(conn, answer)
	})
}

func TestErrorsNeverContainTheToken(t *testing.T) {
	const page = "HTTP/1.1 502 Bad Gateway\r\nConnection: close\r\n\r\n"
	for name, tt := range map[string]struct{ answer, want string }{
		"error page":           {page + "Authorization: Bearer secret-token", `502 Bad Gateway: "Authorization: Bearer ************"`},
		"cut off at the limit": {page + strings.Repeat("x", 505) + "secret-token", strings.Repeat("x", 505) + `*******"`},
		"twice":                {page + "secret-token" + strings.Repeat("x", 494) + "secret-token", strings.Repeat("x", 494) + `******"`},
		"status":               {"HTTP/1.1 400 Bearer secret-token\r\nConnection: close\r\n\r\n", `400 Bearer ************: ""`},
		"broken header":        {"HTTP/1.1 400 Bad Request\r\nBearer secret-token\r\n\r\n", `missing colon: "Bearer ************"`},
		"wrong type":           {"HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n" + `{"id": "secret-token"}`, "decoding the response: "},
		"long key in bad JSON": {"HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n" + `{"` + strings.Repeat("x", 100) + "secret-token" + strings.Repeat("x", 44) + `": "\q"}`, "invalid escape sequence"},
	} {
		t.Run(name, func(t *testing.T) {
			var out struct {
				ID uint64 `json:"id,string"`
			}

			err := newRawClient(t, tt.answer).Get(t.Context(), "user", nil, &out)

			if err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "secr") || strings.Contains(err.Error(), "token") {
				t.Errorf("error %v, want %q and no part of the token", err, tt.want)
			}
		})
	}
}

func TestAStatusErrorHasTheStatusAndTheBodyWithoutTheToken(t *testing.T) {
	client := newRawClient(t, "HTTP/1.1 403 No secret-token\r\nConnection: close\r\n\r\nnot allowed: secret-token\n")

	err := client.Get(t.Context(), "node", nil, nil)

	if got, ok := errors.AsType[*StatusError](err); !ok || *got != (StatusError{"403 No ************", "not allowed: ************"}) {
		t.Errorf("error %#v, want the status and the body, both masked", got)
	}
}

// writeLargeJSON sends {"skipped": ["", "xx...", ...], "answer": "42"}, with 20 texts of 4 MiB.
func writeLargeJSON(w http.ResponseWriter, _ *http.Request) {
	text := `, "` + strings.Repeat("x", 4<<20) + `"`
	_, _ = io.WriteString(w, `{"skipped": [""`)
	for range 20 {
		_, _ = io.WriteString(w, text)
	}
	_, _ = io.WriteString(w, `], "answer": "42"}`)
}

func TestLargeResponsesArentKeptInMemory(t *testing.T) {
	client := newTestClient(t, writeLargeJSON)
	var out struct{ Answer string }
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	err := client.Get(t.Context(), "", nil, &out)

	runtime.ReadMemStats(&after)
	if err != nil || out.Answer != "42" {
		t.Errorf("answer %q, error %v", out.Answer, err)
	}
	if mib := (after.TotalAlloc - before.TotalAlloc) >> 20; mib > 64 {
		t.Errorf("allocated %d MiB for a response of 80 MiB, want room for one text of 4 MiB", mib)
	}
}

func TestResponsesAreLimitedInSize(t *testing.T) {
	client := newTestClient(t, writeLargeJSON)
	if client.maxResponseBytes != 1<<30 {
		t.Errorf("the limit is %d bytes, want 1 GiB", client.maxResponseBytes)
	}
	client.maxResponseBytes = 79 << 20
	var out struct{ Answer string }

	err := client.Get(t.Context(), "policy", nil, &out)

	if err == nil || !strings.Contains(err.Error(), "/api/policy: decoding the response: it's larger than 79 MiB") {
		t.Errorf("error %v, want a size limit error", err)
	}
}

// A difference between the two decoders could make a member or a tag disappear.
func FuzzResponsesAreDecodedAsByEncodingJSON(f *testing.F) {
	for _, seed := range []string{
		`{"pagination": {"next": 0}, "results": [{"pk": "a", "parents": [], "users": [4], "users_obj": [
			{"pk": 4, "username": "alice", "name": "Alice \"A\" \u0141\\", "is_active": true, "attributes": {"settings": {"locale": "en"}, "x": [1.5e3, null]}, "uid": "a1"}]}]}`,
		`{"nodes": [{"id": "18446744073709551615", "expiry": "2027-01-01T00:00:00Z", "tags": ["tag:router"], "user": {"providerId": "a/b"}}, {"id": "1", "expiry": null, "tags": []}]}`,
		`{"preAuthKeys": [{"id": "7", "user": {"provider": "oidc"}, "reusable": false, "used": true, "expiration": "0001-01-01T00:00:00Z"}, {"id": null, "user": null}, {"id": "null"}]}`,
		`{}`, `null`, `[]`, `"a"`, `{"results": null}`, `{"results": [null, {}]}`, `{"nodes": [{"id": 1}]}`, `{"nodes": [{"id": "x"}]}`, `{"nodes": [{"expiry": "x"}]}`,
		`{"RESULTS": [{"PK": "a"}]}`, `{"results": [{"users-obj": [{"isactive": true}]}]}`, `{"results": [{"users_obj": [{"u\u017fername": "a", "U\u0131D": "b"}]}]}`, `{"results": [{"pk": "a", "pk": "b"}], "results": [{"users": [1]}]}`,
		`{"results": [{"pk": 5}]}`, `{"pagination": {"next": 1.5}}`, `{"results": [{"pk": "\ud800\ud83d\ude00"}]}`, "{\"results\": [{\"pk\": \"\xff\"}]}",
		`{"x": "\q"}`, "{\"x\": \"\n\"}", `{"x": "\u12g4"}`, `{"results": []} x`, `{"results": []}{}`, `{"results": [`, `{"x": "a`,
	} {
		for pieces := range uint8(3) {
			f.Add([]byte(seed), pieces)
		}
	}
	// The same kinds of fields as in the packages that use this one.
	type Member struct{ UID, Username, Email string }
	type user struct{ Name, Email, Provider, ProviderID string }
	type response struct {
		Pagination struct{ Next, Count int }
		Results    []struct {
			PK, Name string
			Parents  []string
			Users    []int
			Members  []struct {
				PK int
				Member
				IsActive *bool `json:"is_active"`
			} `json:"users_obj"`
		}
		Nodes []struct {
			ID     uint64 `json:"id,string"`
			Expiry *time.Time
			Tags   []string
			User   user
		}
		PreAuthKeys []struct {
			ID         uint64 `json:"id,string"`
			User       *user
			Reusable   *bool
			Used       bool
			Expiration *time.Time
		}
		Policy string
	}
	f.Fuzz(func(t *testing.T, data []byte, pieces uint8) {
		wrap := []func(io.Reader) io.Reader{iotest.DataErrReader, iotest.OneByteReader, iotest.HalfReader}[pieces%3]
		var want, got response

		wantErr := json.Unmarshal(data, &want)
		err := jsonv2.UnmarshalRead(wrap(strings.NewReader(string(data))), &got, streaming)

		if (err != nil) != (wantErr != nil) || err == nil && !reflect.DeepEqual(got, want) {
			t.Errorf("got %+v, %v\nwant %+v, %v", got, err, want, wantErr)
		}
	})
}

// newInMemoryClient connects to the handler without a real network, for tests with a fake clock.
func newInMemoryClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	client := New(&url.URL{Scheme: "http", Host: "headscale"}, "secret-token")
	transport := client.httpClient.Transport.(*http.Transport)
	transport.Proxy = nil // a proxy from the environment isn't in memory
	transport.DialContext = httptest.NewTestServer(t, handler).Client().Transport.(*http.Transport).DialContext
	t.Cleanup(transport.CloseIdleConnections)
	return client
}

func hang(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }

func TestACancelledContextStopsTheRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := newInMemoryClient(t, hang)
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(time.Second, cancel)
		start := time.Now()

		err := client.Get(ctx, "user", nil, nil)

		if took := time.Since(start); !errors.Is(err, context.Canceled) || took != time.Second {
			t.Errorf("error %v after %s, want context.Canceled after 1 s", err, took)
		}
	})
}

func TestRequestsTimeOut(t *testing.T) {
	for name, tt := range map[string]struct {
		status int
		start  string
		want   time.Duration
	}{
		"no response":              {0, "", 30 * time.Second},
		"a response without end":   {http.StatusOK, `{"nodes": [`, 2 * time.Minute},
		"an error page that hangs": {http.StatusBadGateway, "Bad", 2 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := newInMemoryClient(t, func(w http.ResponseWriter, r *http.Request) {
					if tt.status != 0 {
						w.WriteHeader(tt.status)
						_, _ = io.WriteString(w, tt.start)
						_ = http.NewResponseController(w).Flush()
					}
					hang(w, r)
				})
				// Ends a request without a timeout, so the test fails instead of deadlocking.
				ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
				defer cancel()
				var out struct{ Nodes []any }
				start := time.Now()

				err := client.Get(ctx, "user", nil, &out)

				if took := time.Since(start); err == nil || took != tt.want {
					t.Errorf("error %v after %s, want a timeout after %s", err, took, tt.want)
				}
			})
		})
	}
}

// silentConn loses what is written once it's silent, like a firewall that forgot the connection.
type silentConn struct {
	net.Conn
	silent *atomic.Bool
}

func (c silentConn) Write(b []byte) (int, error) {
	if c.silent.Load() {
		return len(b), nil
	}
	return c.Conn.Write(b)
}

func TestASilentConnectionFailsOneRequestOnly(t *testing.T) {
	for name, http2 := range map[string]bool{"HTTP/1.1": false, "HTTP/2": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, r.ProtoMajor) }))
				server.EnableHTTP2 = http2
				inMemory := server.Client().Transport.(*http.Transport)
				client := New(&url.URL{Scheme: "https", Host: "headscale"}, "secret-token")
				transport := client.httpClient.Transport.(*http.Transport)
				transport.Proxy = nil                                             // a proxy from the environment isn't in memory
				transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // G402: the test server's certificate
				var silent atomic.Bool
				connections := 0
				transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
					conn, err := inMemory.DialTLSContext(ctx, network, addr)
					if err != nil {
						return nil, err
					}
					raw := conn.(*tls.Conn).NetConn()
					if connections++; connections > 1 {
						return raw, nil
					}
					return silentConn{raw, &silent}, nil
				}
				defer transport.CloseIdleConnections()
				var version int
				if err := client.Get(t.Context(), "", nil, &version); err != nil || (version == 2) != http2 {
					t.Fatalf("HTTP/%d, error %v", version, err)
				}
				silent.Store(true)

				silenced, next := client.Get(t.Context(), "", nil, &version), client.Get(t.Context(), "", nil, &version)

				if silenced == nil || next != nil {
					t.Errorf("errors %v and %v, want only the first request to fail", silenced, next)
				}
			})
		})
	}
}

func TestLargeResponsesAreRead(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]string{"policy": strings.Repeat("x", 1<<20)})
	})
	var out struct{ Policy string }

	if err := client.Get(t.Context(), "policy", nil, &out); err != nil || len(out.Policy) != 1<<20 {
		t.Errorf("read %d bytes, error %v", len(out.Policy), err)
	}
}

package zohosend

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// GYST-325. Every address and id is made up (example.com, fake digits); the
// server is a local fake and no request leaves the machine.

type rec struct {
	method, path, rawQuery, host, ctype string
	body                                []byte
}

// toServer sends every request, whatever its host, to the fake.
func toServer(srv *httptest.Server) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		u := *r.URL
		u.Scheme, u.Host = "http", strings.TrimPrefix(srv.URL, "http://")
		out := r.Clone(r.Context())
		out.URL, out.RequestURI = &u, ""
		out.Host = r.URL.Host
		return http.DefaultTransport.RoundTrip(out)
	})}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func fake(t *testing.T, status int, answer string) (*Client, *[]rec) {
	t.Helper()
	var got []rec
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, rec{r.Method, r.URL.Path, r.URL.RawQuery, r.Host, r.Header.Get("Content-Type"), b})
		w.WriteHeader(status)
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(srv.Close)
	return New(toServer(srv)), &got
}

const accountsOK = `{"data":[{"accountId":"1234567890","primaryEmailAddress":"company.box@example.com"}]}`

func TestAccountReadsIdAndPrimaryAddress(t *testing.T) {
	for name, ans := range map[string]string{
		"string id":        accountsOK,
		"number id":        `{"data":[{"accountId":1234567890,"primaryEmailAddress":"company.box@example.com"}]}`,
		"spaced id":        `{"data":[{"accountId":" 1234567890 ","primaryEmailAddress":"company.box@example.com"}]}`,
		"nested primary":   `{"data":[{"accountId":"1234567890","emailAddress":[{"mailId":"alias@example.com","isPrimary":false},{"mailId":"company.box@example.com","isPrimary":true}]}]}`,
		"first of several": `{"data":[{"accountId":"1234567890","primaryEmailAddress":"company.box@example.com"},{"accountId":"99","primaryEmailAddress":"other@example.com"}]}`,
	} {
		c, got := fake(t, 200, ans)
		a, err := c.Account(context.Background())
		if err != nil || a.ID != "1234567890" || a.Address != "company.box@example.com" {
			t.Errorf("%s: %+v %v", name, a, err)
		}
		if len(*got) != 1 || (*got)[0].method != "GET" || (*got)[0].path != "/api/accounts" || (*got)[0].rawQuery != "" {
			t.Errorf("%s: request %+v", name, *got)
		}
	}
}

func TestAccountRefusesAnyOtherShape(t *testing.T) {
	for name, ans := range map[string]string{
		"not digits":    `{"data":[{"accountId":"12ab","primaryEmailAddress":"a@example.com"}]}`,
		"path-like id":  `{"data":[{"accountId":"1/../2","primaryEmailAddress":"a@example.com"}]}`,
		"bool id":       `{"data":[{"accountId":true,"primaryEmailAddress":"a@example.com"}]}`,
		"list id":       `{"data":[{"accountId":["1"],"primaryEmailAddress":"a@example.com"}]}`,
		"no id":         `{"data":[{"primaryEmailAddress":"a@example.com"}]}`,
		"no address":    `{"data":[{"accountId":"1"}]}`,
		"two addresses": `{"data":[{"accountId":"1","primaryEmailAddress":"a@example.com,b@example.com"}]}`,
		"display name":  `{"data":[{"accountId":"1","primaryEmailAddress":"Pat <a@example.com>"}]}`,
		"empty list":    `{"data":[]}`,
		"not json":      `nope`,
	} {
		c, _ := fake(t, 200, ans)
		if _, err := c.Account(context.Background()); !errors.Is(err, ErrRefused) {
			t.Errorf("%s: %v", name, err)
		}
	}
	c, _ := fake(t, 500, accountsOK)
	if _, err := c.Account(context.Background()); !errors.Is(err, ErrRefused) {
		t.Errorf("500: %v", err)
	}
}

func TestSendPostsOnePlainTextMessageFromTheAccountAddress(t *testing.T) {
	c, got := fake(t, 200, `{"status":{"code":200,"description":"success"},"data":{}}`)
	a := Account{ID: "1234567890", Address: "company.box@example.com"}
	err := c.Send(context.Background(), a, Message{To: []string{"a@example.com"}, Subject: "Example subject", Body: "Line one\nLine two"})
	if err != nil {
		t.Fatal(err)
	}
	if len(*got) != 1 {
		t.Fatalf("%d requests", len(*got))
	}
	r := (*got)[0]
	if r.method != "POST" || r.path != "/api/accounts/1234567890/messages" || r.rawQuery != "" || r.host != Host || r.ctype != "application/json" {
		t.Fatalf("request %+v", r)
	}
	var m map[string]any
	if err := json.Unmarshal(r.body, &m); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"fromAddress": "company.box@example.com", "toAddress": "a@example.com",
		"subject": "Example subject", "content": "Line one\nLine two", "mailFormat": "plaintext"}
	if len(m) != len(want) {
		t.Fatalf("fields %v", m)
	}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("%s = %v", k, m[k])
		}
	}
}

func TestSendOutcomeMapping(t *testing.T) {
	a := Account{ID: "1", Address: "company.box@example.com"}
	m := Message{To: []string{"a@example.com"}, Subject: "s", Body: "b"}
	for _, tc := range []struct {
		status int
		answer string
		want   error
	}{
		{200, `{"data":{}}`, nil}, {201, `{}`, nil}, {202, `{}`, ErrUnknown}, {204, ``, ErrUnknown},
		{400, `{}`, ErrRefused}, {401, `{}`, ErrRefused}, {403, `{}`, ErrRefused}, {404, `{}`, ErrRefused}, {429, `{}`, ErrRefused},
		{500, `{}`, ErrUnknown}, {503, `{}`, ErrUnknown}, {302, ``, ErrUnknown}, {200, `not json`, ErrUnknown}, {200, ``, ErrUnknown},
		{409, `{}`, ErrUnknown},
	} {
		c, got := fake(t, tc.status, tc.answer)
		err := c.Send(context.Background(), a, m)
		if !errors.Is(err, tc.want) && !(tc.want == nil && err == nil) {
			t.Errorf("%d %q: %v, want %v", tc.status, tc.answer, err, tc.want)
		}
		if len(*got) != 1 {
			t.Errorf("%d: %d POSTs", tc.status, len(*got))
		}
	}
}

func TestSendRefusesAListBeforeAnyRequest(t *testing.T) {
	c, got := fake(t, 200, `{}`)
	a := Account{ID: "1", Address: "a@example.com"}
	for name, m := range map[string]Message{
		"two to": {To: []string{"x@example.com", "y@example.com"}}, "cc": {To: []string{"x@example.com"}, Cc: []string{"y@example.com"}},
		"bcc": {To: []string{"x@example.com"}, Bcc: []string{"y@example.com"}},
	} {
		err := c.Send(context.Background(), a, m)
		if !errors.Is(err, ErrOneRecipient) || !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "one recipient per send in this version") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(*got) != 0 {
		t.Fatalf("%d requests", len(*got))
	}
}

func TestSendRefusesBadInputBeforeAnyRequest(t *testing.T) {
	c, got := fake(t, 200, `{}`)
	for _, a := range []Account{{ID: "", Address: "a@example.com"}, {ID: "1/2", Address: "a@example.com"}, {ID: "1", Address: "a b@example.com"}} {
		if err := c.Send(context.Background(), a, Message{To: []string{"x@example.com"}}); !errors.Is(err, ErrRefused) {
			t.Errorf("%+v: %v", a, err)
		}
	}
	if err := c.Send(context.Background(), Account{ID: "1", Address: "a@example.com"}, Message{}); !errors.Is(err, ErrRefused) {
		t.Errorf("no recipient: %v", err)
	}
	if len(*got) != 0 {
		t.Fatalf("%d requests", len(*got))
	}
}

func TestErrorsCarryNoAnswerText(t *testing.T) {
	c, _ := fake(t, 400, `{"message":"planted.person@example.com planted-subject"}`)
	err := c.Send(context.Background(), Account{ID: "1", Address: "a@example.com"}, Message{To: []string{"x@example.com"}, Subject: "planted-subject"})
	if err == nil || strings.Contains(err.Error(), "planted") || strings.Contains(err.Error(), "example") {
		t.Fatalf("error %v", err)
	}
}

func TestTransportErrorIsUnknownAndOversizeAnswerIsUnknown(t *testing.T) {
	dead := New(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("boom planted@example.com") })})
	err := dead.Send(context.Background(), Account{ID: "1", Address: "a@example.com"}, Message{To: []string{"x@example.com"}})
	if !errors.Is(err, ErrUnknown) || strings.Contains(err.Error(), "planted") {
		t.Fatalf("%v", err)
	}
	c, _ := fake(t, 200, `{"x":"`+strings.Repeat("a", 70<<10)+`"}`)
	if err := c.Send(context.Background(), Account{ID: "1", Address: "a@example.com"}, Message{To: []string{"x@example.com"}}); !errors.Is(err, ErrUnknown) {
		t.Fatalf("oversize: %v", err)
	}
}

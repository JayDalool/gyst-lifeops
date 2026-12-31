package zoho

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

// GYST-308 tests. Every id, name and subject is made up; the answers are Zoho's
// documented shapes.

type rt func(*http.Request) (*http.Response, error)

func (f rt) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func answer(r *http.Request, status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
}

func reader(f func(*http.Request) (*http.Response, error)) *Mail {
	return NewMail(&http.Client{Transport: rt(f)})
}

func TestAccountFoldersAndCount(t *testing.T) {
	var urls []string
	m := reader(func(r *http.Request) (*http.Response, error) {
		urls = append(urls, r.Method+" "+r.URL.String())
		switch {
		case r.URL.Path == "/api/accounts":
			return answer(r, 200, `{"status":{"code":200,"description":"success"},"data":[{"accountId":"1000000000001","displayName":"Fictional Co"}]}`)
		case strings.HasSuffix(r.URL.Path, "/folders"):
			return answer(r, 200, `{"status":{"code":200},"data":[{"folderId":"11","folderType":"Drafts"},{"folderId":22,"folderType":"Inbox"},{"folderId":"33","folderType":"Sent"}]}`)
		}
		return answer(r, 200, `{"status":{"code":200},"data":[{"messageId":"1","subject":"Fictional subject","fromAddress":"x@example.invalid","summary":"body"},{"messageId":"2"}]}`)
	})
	ctx := context.Background()
	id, err := m.Account(ctx)
	if err != nil || id != "1000000000001" {
		t.Fatalf("account %q %v", id, err)
	}
	f, err := m.Folders(ctx, id)
	if err != nil || f.Inbox != "22" || f.Sent != "33" {
		t.Fatalf("folders %+v %v", f, err)
	}
	n, err := m.Count(ctx, id, f.Inbox, "unread", 201, 200)
	if err != nil || n != 2 {
		t.Fatalf("count %d %v", n, err)
	}
	want := "GET https://mail.zohocloud.ca/api/accounts/1000000000001/messages/view?folderId=22&limit=200&start=201&status=unread"
	if urls[2] != want {
		t.Errorf("list request %q", urls[2])
	}
	for _, u := range urls {
		if !strings.HasPrefix(u, "GET ") {
			t.Errorf("not a GET: %s", u)
		}
	}
}

func TestErrorsAreFixedWords(t *testing.T) {
	planted := "pat.planted@leakscan-only.test"
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"401", 401, `{"status":{"code":401}}`, ErrUnauthorized},
		{"401 scope", 401, `{"status":{"code":401},"data":{"errorCode":"INVALID_OAUTHSCOPE","moreInfo":"` + planted + `"}}`, ErrScopeRefused},
		{"401 array data", 401, `{"data":[1]}`, ErrUnauthorized},
		{"403", 403, `{"status":{"code":403},"data":{"moreInfo":"` + planted + `"}}`, ErrScopeRefused},
		{"429", 429, `{}`, ErrRateLimited},
		{"other 4xx", 418, `{}`, ErrRateLimited},
		{"400", 400, `{}`, ErrBadAnswer},
		{"404", 404, `{}`, ErrBadAnswer},
		{"500", 500, `{}`, ErrServer},
		{"503", 503, `x`, ErrServer},
		{"200 with status 500", 200, `{"status":{"code":500},"data":[]}`, ErrServer},
		{"200 with status 400", 200, `{"status":{"code":400},"data":[]}`, ErrBadAnswer},
		{"200 with no status", 200, `{"data":[]}`, ErrBadAnswer},
		{"200 not json", 200, `<html>`, ErrBadAnswer},
		{"too large", 200, `{"status":{"code":200},"data":"` + strings.Repeat("a", BodyLimit) + `"}`, ErrBadAnswer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := reader(func(r *http.Request) (*http.Response, error) { return answer(r, tc.status, tc.body) })
			_, err := m.Account(context.Background())
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v want %v", err, tc.want)
			}
			if strings.Contains(err.Error(), planted) || strings.Contains(err.Error(), "mail.zohocloud.ca") {
				t.Errorf("error text carries provider or URL text: %q", err)
			}
		})
	}
}

func TestTransportErrorHidesTheURL(t *testing.T) {
	boom := errors.New("dial failed")
	m := reader(func(r *http.Request) (*http.Response, error) { return nil, boom })
	_, err := m.Account(context.Background())
	if !errors.Is(err, ErrUnreachable) || !errors.Is(err, boom) || strings.Contains(err.Error(), "zohocloud") {
		t.Fatalf("transport error %v", err)
	}
}

func TestFoldersWithoutInboxOrSentIsBadAnswer(t *testing.T) {
	for name, data := range map[string]string{
		"no inbox": `[{"folderId":"1","folderType":"Sent"}]`,
		"no sent":  `[{"folderId":"1","folderType":"Inbox"}]`,
		"empty":    `[]`,
		"bad id":   `[{"folderId":"../x","folderType":"Inbox"},{"folderId":"2","folderType":"Sent"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			m := reader(func(r *http.Request) (*http.Response, error) {
				return answer(r, 200, `{"status":{"code":200},"data":`+data+`}`)
			})
			if _, err := m.Folders(context.Background(), "9"); !errors.Is(err, ErrBadAnswer) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

// An id from an answer is built into a path, so only digits are used.
func TestIDsFromAnswersCannotAddASegment(t *testing.T) {
	called := 0
	m := reader(func(r *http.Request) (*http.Response, error) {
		called++
		return answer(r, 200, `{"status":{"code":200},"data":[{"accountId":"1/../../x"}]}`)
	})
	if _, err := m.Account(context.Background()); !errors.Is(err, ErrBadAnswer) {
		t.Fatalf("got %v", err)
	}
	if _, err := m.Folders(context.Background(), "1/x"); !errors.Is(err, ErrBadAnswer) {
		t.Fatalf("folders %v", err)
	}
	if _, err := m.Count(context.Background(), "1", "2?x=1", "unread", 1, 200); !errors.Is(err, ErrBadAnswer) {
		t.Fatalf("count %v", err)
	}
	if _, err := m.Count(context.Background(), "1", "2", "unread", 1, 201); !errors.Is(err, ErrBadAnswer) {
		t.Fatalf("limit %v", err)
	}
	if called != 1 {
		t.Errorf("%d requests: a bad id still reached the network", called)
	}
}

func TestCountOfAnEmptyPage(t *testing.T) {
	for _, body := range []string{`{"status":{"code":200},"data":[]}`, `{"status":{"code":200},"data":null}`, `{"status":{"code":200}}`} {
		m := reader(func(r *http.Request) (*http.Response, error) { return answer(r, 200, body) })
		if n, err := m.Count(context.Background(), "1", "2", "unread", 1, 200); err != nil || n != 0 {
			t.Errorf("body %q: %d %v", body, n, err)
		}
	}
}

// GYST-323: Headers decodes exactly sender, subject, received time and read state.
// The synthetic page also carries a summary, recipients, a message id and an
// attachment flag, each with a marker; none may appear in any returned value.
func TestHeadersDecodeOnlyTheFourFields(t *testing.T) {
	var got string
	m := reader(func(r *http.Request) (*http.Response, error) {
		got = r.Method + " " + r.URL.String()
		return answer(r, 200, `{"status":{"code":200},"data":[
		 {"messageId":"MARK-MSGID-1","summary":"MARK-BODY snippet","toAddress":"MARK-TO@example.com","ccAddress":"MARK-CC@example.com",
		  "hasAttachment":"1","threadId":"MARK-THREAD","sender":"Pat","fromAddress":"pat@example.com","subject":"Synthetic\u202e   invoice\n42","receivedTime":"1766400000000","status":"0"},
		 {"messageId":"MARK-MSGID-2","sender":"","fromAddress":"lee@example.com","subject":"Synthetic lunch","receivedTime":1766396400000,"status":"1"},
		 {"subject":"no time","fromAddress":"x@example.com"}
		]}`)
	})
	rows, err := m.Headers(context.Background(), "1000000000001", "22", 50)
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows %v %v", rows, err)
	}
	if rows[0].Sender != "Pat <pat@example.com>" || rows[0].Subject != "Synthetic invoice 42" || !rows[0].Unread || rows[0].Received.Sub(epoch).Milliseconds() != 1766400000000 {
		t.Errorf("row 0 %+v", rows[0])
	}
	if rows[1].Sender != "lee@example.com" || rows[1].Unread || rows[1].Received.Sub(epoch).Milliseconds() != 1766396400000 {
		t.Errorf("row 1 %+v", rows[1])
	}
	if s := fmt.Sprintf("%+v", rows); strings.Contains(s, "MARK") || strings.Contains(s, "snippet") {
		t.Errorf("an undecoded field leaked into the result: %s", s)
	}
	if got != "GET https://mail.zohocloud.ca/api/accounts/1000000000001/messages/view?folderId=22&limit=50&start=1&status=all" {
		t.Errorf("request %q", got)
	}
	// Bad ids and limits are refused before any request.
	for _, bad := range []struct {
		acct, folder string
		limit        int
	}{{"../x", "22", 10}, {"1", "2/3", 10}, {"1", "22", 0}, {"1", "22", 51}} {
		if _, err := m.Headers(context.Background(), bad.acct, bad.folder, bad.limit); !errors.Is(err, ErrBadAnswer) {
			t.Errorf("%+v: %v", bad, err)
		}
	}
	// Caps: a long sender and subject are cut in runes.
	long := reader(func(r *http.Request) (*http.Response, error) {
		return answer(r, 200, `{"status":{"code":200},"data":[{"sender":"`+strings.Repeat("é", 400)+`","subject":"`+strings.Repeat("s", 400)+`","receivedTime":"1766400000000","status":"0"}]}`)
	})
	rows, err = long.Headers(context.Background(), "1", "22", 5)
	if err != nil || len(rows) != 1 || len([]rune(rows[0].Sender)) != SenderCap || len([]rune(rows[0].Subject)) != SubjectCap {
		t.Fatalf("caps %v %v", rows, err)
	}
	// An empty or null page is an empty list, not an error; junk is a bad answer.
	for body, want := range map[string]error{`{"status":{"code":200},"data":null}`: nil, `{"status":{"code":200},"data":[]}`: nil, `{"status":{"code":200},"data":"x"}`: ErrBadAnswer} {
		e := reader(func(r *http.Request) (*http.Response, error) { return answer(r, 200, body) })
		if rows, err := e.Headers(context.Background(), "1", "22", 5); !errors.Is(err, want) && !(want == nil && err == nil) || (want == nil && rows == nil) {
			t.Errorf("%s: %v %v", body, rows, err)
		}
	}
}

// GYST-321: Count streams a page past BodyLimit and keeps get's error mapping.
func TestCountStreamsAPageOverBodyLimitAndMapsErrors(t *testing.T) {
	row := `{"messageId":"1","toAddress":"` + strings.Repeat("fictional@example.invalid,", 300) + `"}`
	rows := make([]string, 200)
	for i := range rows {
		rows[i] = row
	}
	big := `{"status":{"code":200},"data":[` + strings.Join(rows, ",") + `]}`
	if len(big) <= BodyLimit {
		t.Fatalf("fixture %d bytes", len(big))
	}
	for _, tc := range []struct {
		name string
		body string
		want error
		n    int
	}{
		{"over 1 MiB", big, nil, 200},
		{"status 500 before data", `{"status":{"code":500},"data":[{"a":1}]}`, ErrServer, 0},
		{"status 500 after data", `{"data":[{"a":1}],"status":{"code":500}}`, ErrServer, 0},
		{"no status", `{"data":[{"a":1}]}`, ErrBadAnswer, 0},
		{"data not an array", `{"status":{"code":200},"data":{"a":1}}`, ErrBadAnswer, 0},
		{"truncated", `{"status":{"code":200},"data":[{"a":1},{"a"`, ErrBadAnswer, 0},
		{"trailing bytes", `{"status":{"code":200},"data":[]} PLANTED`, ErrBadAnswer, 0},
		{"not json", `<html>PLANTED`, ErrBadAnswer, 0},
		{"over the ceiling", `{"status":{"code":200},"data":"` + strings.Repeat("a", CountStreamLimit) + `"}`, ErrBadAnswer, 0},
	} {
		m := reader(func(r *http.Request) (*http.Response, error) { return answer(r, 200, tc.body) })
		n, err := m.Count(context.Background(), "1", "2", "unread", 1, 200)
		if !errors.Is(err, tc.want) || n != tc.n && tc.want == nil {
			t.Errorf("%s: %d %v", tc.name, n, err)
		}
		if err != nil && strings.Contains(err.Error(), "PLANTED") {
			t.Errorf("%s: body text in the error", tc.name)
		}
	}
	// A read error mid-stream is Unreachable, not a bad answer.
	m := reader(func(r *http.Request) (*http.Response, error) {
		body := io.MultiReader(strings.NewReader(`{"status":{"code":200},"data":[{"a":1},`), errReader{})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(body), Header: http.Header{}, Request: r}, nil
	})
	if _, err := m.Count(context.Background(), "1", "2", "unread", 1, 200); !errors.Is(err, ErrUnreachable) {
		t.Errorf("mid-stream read error: %v", err)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("link broke") }

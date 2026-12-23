package zoho

import (
	"context"
	"errors"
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

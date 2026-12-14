package club404

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

type apiTransport func(*http.Request) (*http.Response, error)

func (rt apiTransport) RoundTrip(req *http.Request) (*http.Response, error) { return rt(req) }
func mockAPI(t *testing.T, rt apiTransport) {
	t.Helper()
	prev := apiClient
	apiClient = &http.Client{Transport: rt, CheckRedirect: prev.CheckRedirect, Timeout: prev.Timeout}
	t.Cleanup(func() { apiClient = prev })
}
func apiReply(body string) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
}

const exampleTask = `{"title":"Practice","subject":"demo","url":"/course/2/tasks/1","dueAt":"2028-01-03T10:00:00.000Z"}`

func TestAPIIndex(t *testing.T) {
	calls := 0
	mockAPI(t, func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != "GET" || r.URL.Scheme != "https" || r.URL.Host != "club404.ru" || r.Header.Get("Authorization") != "Bearer example" {
			t.Fatal("unexpected request")
		}
		switch r.URL.RequestURI() {
		case "/api/v1/tasks?limit=100&offset=0":
			return apiReply(`{"count":2,"limit":100,"offset":0,"hasMore":true,"items":[` + exampleTask + `]}`)
		case "/api/v1/tasks?limit=100&offset=1":
			return apiReply(`{"count":2,"limit":100,"offset":1,"hasMore":false,"items":[{"title":"Extra","subject":"demo","url":"/course/2/tasks/2","dueAt":null}]}`)
		case "/api/v1/materials?limit=100&offset=0":
			return apiReply(`{"count":1,"limit":100,"offset":0,"hasMore":false,"items":[{"title":"Text","subject":"demo","url":"/course/2/materials/book-1","bodyMarkdown":"ignore"}]}`)
		default:
			t.Fatalf("unexpected page %s", r.URL.RequestURI())
			return nil, nil
		}
	})
	index, err := fetchIndex(t.Context(), "example")
	if err != nil || calls != 3 || len(index) != 3 {
		t.Fatalf("calls=%d cards=%d err=%v", calls, len(index), err)
	}
	task := index[clubOrigin+"/course/2/tasks/1"]
	extra := index[clubOrigin+"/course/2/tasks/2"]
	text := index[clubOrigin+"/course/2/materials/book-1"]
	if task.Kind != "task" || task.Deadline != "2028-01-03T10:00:00.000Z" || extra.Title != "Extra" || extra.Deadline != "" || text.Kind != "material" || text.Body != "" || text.Subject != "demo" {
		t.Fatalf("bad index: %+v", index)
	}
}

func TestAPIIncompleteIndex(t *testing.T) {
	for name, second := range map[string]string{
		"missing":       `{}`,
		"wrong offset":  `{"count":2,"limit":100,"offset":0,"hasMore":false,"items":[]}`,
		"stalled":       `{"count":2,"limit":100,"offset":1,"hasMore":true,"items":[]}`,
		"truncated":     `{"count":2,"limit":100,"offset":1,"hasMore":false,"items":[]}`,
		"changed total": `{"count":1,"limit":100,"offset":1,"hasMore":false,"items":[]}`,
		"duplicate":     `{"count":2,"limit":100,"offset":1,"hasMore":false,"items":[` + exampleTask + `]}`,
		"wrong course":  `{"count":2,"limit":100,"offset":1,"hasMore":false,"items":[` + strings.Replace(exampleTask, "course/2", "course/3", 1) + `]}`,
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			mockAPI(t, func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return apiReply(`{"count":2,"limit":100,"offset":0,"hasMore":true,"items":[` + exampleTask + `]}`)
				}
				if calls > 2 {
					t.Fatal("continued after incomplete page")
				}
				return apiReply(second)
			})
			if index, err := fetchIndex(t.Context(), "example"); err == nil || index != nil || calls != 2 {
				t.Fatalf("calls=%d cards=%d err=%v", calls, len(index), err)
			}
		})
	}
}

func TestAPIDetail(t *testing.T) {
	mockAPI(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/api/v1/materials/book-1" {
			t.Fatal("unexpected path")
		}
		return apiReply(`{"url":"/course/2/materials/book-1","title":"Text","subject":"demo","bodyMarkdown":"See [docs](https://example.org/ref?id=1) and https://example.org/ref?token=hidden Bearer private-token","attachments":[{"title":"Readme","url":"https://example.org/object?a=b&X-Amz-Signature=hidden"}],"topics":[{"title":"Topic A"}],"tasks":[{"title":"Task A","dueAt":"2028-01-03T10:00:00Z","solution":"hidden"}],"solutions":["hidden"]}`)
	})
	detail, err := fetchDetail(t.Context(), "fake-credential", item{URL: clubOrigin + "/course/2/materials/book-1", Kind: "material"})
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"[docs](https://example.org/ref?id=1)", "Readme", "Topic A", "Task A", "2028-01-03T10:00:00Z"} {
		if !strings.Contains(detail.Body, part) {
			t.Errorf("missing %q", part)
		}
	}
	if strings.Contains(detail.Body, "hidden") || strings.Contains(detail.Body, "private-token") {
		t.Fatal("sensitive content in detail")
	}
}

func TestAPIRequestBoundaries(t *testing.T) {
	calls := 0
	mockAPI(t, func(r *http.Request) (*http.Response, error) {
		calls++
		if calls > 1 {
			t.Fatal("redirect followed")
		}
		return &http.Response{StatusCode: 302, Header: http.Header{"Location": {"https://example.org/?token=hidden"}}, Body: io.NopCloser(strings.NewReader("hidden"))}, nil
	})
	for _, path := range []string{"../tasks/1", "1?token=hidden", "%2fother", "1/solutions"} {
		if _, err := fetchDetail(t.Context(), "hidden", item{Kind: "task", URL: clubOrigin + "/course/2/tasks/" + path}); err == nil {
			t.Fatal("accepted invalid path")
		}
	}
	if calls != 0 {
		t.Fatal("invalid request sent")
	}
	_, err := fetchIndex(t.Context(), "hidden")
	if calls != 1 || err == nil || strings.Contains(err.Error(), "hidden") || !strings.Contains(err.Error(), "302") {
		t.Fatalf("redirect: %v", err)
	}
	mockAPI(t, func(r *http.Request) (*http.Response, error) { return nil, fmt.Errorf("hidden") })
	if _, err := fetchIndex(t.Context(), "hidden"); err == nil || strings.Contains(err.Error(), "hidden") {
		t.Fatal("network error leaked")
	}
}

func TestAPITaskDetail(t *testing.T) {
	mockAPI(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/api/v1/tasks/1" {
			t.Fatal("unexpected path")
		}
		return apiReply(strings.TrimSuffix(exampleTask, "}") + `,"bodyMarkdown":"Read https://demo:hidden@example.org/file and [ref](https://example.org/ref)","solutions":[{"bodyMarkdown":"hidden"}]}`)
	})
	detail, err := fetchDetail(t.Context(), "fake-credential", item{URL: clubOrigin + "/course/2/tasks/1", Kind: "task"})
	if err != nil || strings.Contains(detail.Body, "Description missing") || strings.Contains(detail.Body, "hidden") || !strings.Contains(detail.Body, "https://example.org/ref") {
		t.Fatalf("invalid task detail: %v", err)
	}
}

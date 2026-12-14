package club404

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const clubOrigin = "https://club404.ru"

var errAPILimited = errors.New("club404 API: HTTP 429")

var apiClient = &http.Client{
	Timeout:       30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func apiGet(ctx context.Context, token, endpoint string, dst any) error {
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return errors.New("club404 API: invalid credential")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, clubOrigin+"/api/v1/"+endpoint, nil)
	if err != nil {
		return errors.New("club404 API: invalid request")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := apiClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("club404 API: request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return errAPILimited
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("club404 API: HTTP %d", resp.StatusCode)
	}
	const maxResponse = 16 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(raw) > maxResponse || json.Unmarshal(raw, dst) != nil {
		return errors.New("club404 API: invalid or incomplete response")
	}
	return nil
}

type apiCard struct {
	Title, Subject, URL, DueAt string
}

type apiPage struct {
	Count, Limit, Offset *int
	HasMore              *bool
	Items                []apiCard
}

var coursePath = regexp.MustCompile(`^/course/2/(tasks/[0-9]+|materials/[a-zA-Z0-9_-]+)$`)

func (c apiCard) parse(kind, token string) (item, error) {
	if !coursePath.MatchString(c.URL) || !strings.HasPrefix(c.URL, "/course/2/"+kind+"s/") || strings.TrimSpace(c.Title) == "" || !validSubject(c.Subject) {
		return item{}, errors.New("club404 API: invalid card")
	}
	if c.DueAt != "" {
		if _, err := time.Parse(time.RFC3339, c.DueAt); err != nil {
			return item{}, errors.New("club404 API: invalid deadline")
		}
	}
	return item{URL: clubOrigin + c.URL, Title: cleanAPIText(c.Title, token), Subject: c.Subject, Deadline: c.DueAt, Kind: kind}, nil
}

func fetchIndex(ctx context.Context, token string) (map[string]item, error) {
	index := make(map[string]item)
	for _, kind := range []string{"task", "material"} {
		total := -1
		for offset := 0; ; {
			var p apiPage
			endpoint := fmt.Sprintf("%ss?limit=100&offset=%d", kind, offset)
			if err := apiGet(ctx, token, endpoint, &p); err != nil {
				return nil, fmt.Errorf("%s: %w", kind, err)
			}
			next := offset + len(p.Items)
			if p.Count == nil || p.Limit == nil || p.Offset == nil || p.HasMore == nil || p.Items == nil ||
				*p.Offset != offset || *p.Limit != 100 || len(p.Items) > *p.Limit ||
				(total != -1 && *p.Count != total) || next > *p.Count || *p.HasMore != (next < *p.Count) || (*p.HasMore && next == offset) {
				return nil, fmt.Errorf("club404 API: inconsistent %s page at offset %d", kind, offset)
			}
			total = *p.Count
			for _, row := range p.Items {
				card, err := row.parse(kind, token)
				if err != nil {
					return nil, err
				}
				if _, exists := index[card.URL]; exists {
					return nil, errors.New("club404 API: duplicate card")
				}
				index[card.URL] = card
			}
			if !*p.HasMore {
				break
			}
			offset = next
		}
	}
	if len(index) == 0 {
		return nil, errors.New("club404 API: empty catalog")
	}
	return index, nil
}

type apiDetail struct {
	apiCard
	BodyMarkdown string
	Attachments  []struct{ Title, URL string }
	Topics       []struct{ Title string }
	Tasks        []struct{ Title, DueAt string }
}

// Keep ordinary Markdown links, not credentials or temporary download signatures.
var restrictedLink = regexp.MustCompile(`(?i)(?:https?://|/)[^\s<>()]*[?&#](?:[^\s<>()=&]*(?:token|signature|secret|credential|password)|sig|key|api[_-]?key|auth|policy|expires|jwt|x-goog-credential|x-amz-security-token)=[^\s<>()]*`)
var privateAuthority = regexp.MustCompile(`(?i)https?://[^/\s<>]+@[^\s<>()]*`)
var bearerValue = regexp.MustCompile(`(?i)bearer[ \t]+[a-z0-9._~+/-]+=*`)

func cleanAPIText(s, token string) string {
	s = restrictedLink.ReplaceAllString(s, "[private link omitted]")
	s = privateAuthority.ReplaceAllString(s, "[private link omitted]")
	s = bearerValue.ReplaceAllString(s, "[credential omitted]")
	return strings.ReplaceAll(s, token, "[credential omitted]")
}

func fetchDetail(ctx context.Context, token string, card item) (item, error) {
	path, ok := strings.CutPrefix(card.URL, clubOrigin)
	if !ok || !coursePath.MatchString(path) || !strings.HasPrefix(path, "/course/2/"+card.Kind+"s/") {
		return item{}, errors.New("club404 API: invalid detail URL")
	}
	var d apiDetail
	if err := apiGet(ctx, token, strings.TrimPrefix(path, "/course/2/"), &d); err != nil {
		return item{}, err
	}
	result, err := d.parse(card.Kind, token)
	if err != nil || result.URL != card.URL {
		return item{}, errors.New("club404 API: unexpected detail card")
	}
	var b strings.Builder
	b.WriteString(strings.TrimSpace(d.BodyMarkdown))
	for _, a := range d.Attachments {
		fmt.Fprintf(&b, "\n- Attachment: %s %s", a.Title, a.URL)
	}
	for _, topic := range d.Topics {
		fmt.Fprintf(&b, "\n- Topic: %s", topic.Title)
	}
	for _, task := range d.Tasks {
		fmt.Fprintf(&b, "\n- Task: %s", task.Title)
		if task.DueAt != "" {
			fmt.Fprintf(&b, " (%s)", task.DueAt)
		}
	}
	result.Body = cleanAPIText(strings.TrimSpace(b.String()), token)
	if strings.TrimSpace(d.BodyMarkdown) == "" {
		result.Body = "Description missing in API; only linked data may be available.\n" + result.Body
	}
	return result, nil
}

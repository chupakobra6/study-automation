package club404

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/chupakobra6/study-automation/internal/monitor"
)

const APIAccount = "club404-api:study"

// SyncWithBackup reserves the last minute of the source budget for the API.
// Never run a second collector after a local persistence failure.
func SyncWithBackup(ctx context.Context, cfg Config, harvest string, runner Runner, now time.Time, secret func(context.Context) (string, error)) (monitor.Result, error) {
	if !cfg.APIBackup {
		return Sync(ctx, cfg, harvest, runner, now)
	}
	browser, cancel := context.WithTimeout(ctx, 12*time.Minute)
	defer cancel()
	result, err := Sync(browser, cfg, harvest, runner, now)
	if err == nil || !errors.Is(err, errBrowser) || ctx.Err() != nil {
		return result, err
	}
	token, keyErr := secret(ctx)
	if keyErr != nil || token == "" {
		result.Detail += "; API credential unavailable"
		return result, errors.New(result.Detail)
	}
	backup, apiErr := backupIndex(ctx, cfg, token, now)
	if apiErr != nil {
		result.Detail += "; backup: " + apiErr.Error()
		return result, errors.New(result.Detail)
	}
	backup.Detail = result.Detail + "; " + backup.Detail
	return backup, errors.New(backup.Detail)
}

// Only metadata from the same browser generation may suppress repeat notices.
type apiObservation struct {
	Baseline string
	Seen     map[string]string
}

var errBrowser = errors.New("club404 browser unavailable")

func displayDeadline(iso string) string {
	if iso == "" {
		return ""
	}
	d, _ := time.Parse(time.RFC3339, iso) // validated by apiCard.parse
	d = d.In(time.FixedZone("MSK", 3*3600))
	month := strings.Fields("янв фев мар апр май июн июл авг сен окт ноя дек")[d.Month()-1]
	return fmt.Sprintf("%d %s %d, %02d:%02d", d.Day(), month, d.Year(), d.Hour(), d.Minute())
}

// The index cannot detect body-only edits. Keep the last complete browser
// checkpoint untouched, and compare only visible metadata within its scope.
func backupIndex(ctx context.Context, cfg Config, token string, now time.Time) (monitor.Result, error) {
	result := monitor.Result{Source: "club404", Report: cfg.LatestReport, Status: "incomplete", AnalysisDecisionKnown: true}
	var prev checkpoint
	raw, err := os.ReadFile(cfg.Checkpoint)
	if err != nil || json.Unmarshal(raw, &prev) != nil || prev.Version != 1 || len(prev.Items) == 0 {
		return result, errors.New("no browser baseline for API comparison")
	}
	cards, err := fetchIndex(ctx, token)
	if err != nil {
		return result, err
	}
	cache := filepath.Join(cfg.StateDir, "api-observed.json")
	info, err := os.Stat(cfg.Checkpoint)
	if err != nil {
		return result, err
	}
	generation := fmt.Sprintf("%x:%d", sha256.Sum256(raw), info.ModTime().UnixNano())
	last := apiObservation{}
	if data, err := os.ReadFile(cache); err == nil {
		_ = json.Unmarshal(data, &last)
	}
	if last.Baseline != generation || last.Seen == nil {
		last = apiObservation{generation, map[string]string{}}
	}
	// Always leave time for writing the index even if a detail page stalls.
	details := ctx
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) > 5*time.Second {
		var cancel context.CancelFunc
		details, cancel = context.WithDeadline(ctx, deadline.Add(-5*time.Second))
		defer cancel()
	}
	var changes []string
	var checked, missing, unavailable int
	limited := false
	for url, card := range cards {
		if !cfg.Catalog && !slices.Contains(cfg.Subjects, card.Subject) {
			continue
		}
		checked++
		old, known := prev.Items[url]
		key := digest(card)
		prior := last.Seen[url]
		if prior == key || (prior == "" && known && old.Title == card.Title && old.Subject == card.Subject && old.Deadline == displayDeadline(card.Deadline)) {
			continue
		}
		var detail item
		detailErr := errAPILimited
		if !limited && details.Err() == nil {
			detail, detailErr = fetchDetail(details, token, card)
			limited = errors.Is(detailErr, errAPILimited)
		}
		if detailErr != nil || detail.Subject != card.Subject || detail.Title != card.Title || detail.Deadline != card.Deadline {
			unavailable++
			key = "pending:" + key
			if prior == key {
				continue
			}
			detail = card
			detail.Body = "API detail unavailable or inconsistent; only index metadata verified."
		}
		last.Seen[url] = key
		detail.Deadline = displayDeadline(card.Deadline)
		path := filepath.Join(cfg.StateDir, "evidence", digest(detail)+".md")
		if err := writeAtomic(path, []byte(renderItem(detail))); err != nil {
			return result, err
		}
		changes = append(changes, fmt.Sprintf("- API metadata change: [%s](%s); evidence: %s", detail.Title, url, path))
		result.RequiredEvidence = append(result.RequiredEvidence, path)
	}
	if checked == 0 {
		return result, errors.New("no API cards in scope")
	}
	for url, old := range prev.Items {
		if _, ok := cards[url]; !ok && (cfg.Catalog || slices.Contains(cfg.Subjects, old.Subject)) {
			missing++
		}
	}
	sort.Strings(changes)
	sort.Strings(result.RequiredEvidence)
	result.Added = len(changes)
	result.Attachments = len(changes)
	result.NeedsAnalysis = len(changes) > 0
	result.Detail = fmt.Sprintf("API index only: %d cards, %d differences, %d previous URLs absent; %d details unavailable; body-only edits unverified", checked, len(changes), missing, unavailable)
	body := fmt.Sprintf("# club404 – secondary API backup\nGenerated at: %s\n%s\nNot a submission record. Confirm in primary sources. Missing URLs do not prove removal.\n%s\n", now.Format(time.RFC3339), result.Detail, strings.Join(changes, "\n"))
	if err := writeAtomic(cfg.LatestReport, []byte(body)); err != nil {
		return result, err
	}
	if len(changes) > 0 {
		data, err := json.Marshal(last)
		if err != nil {
			return result, err
		}
		if err = writeAtomic(cache, data); err != nil {
			result.Detail += "; API deduplication cache not saved"
		}
	}
	return result, nil
}

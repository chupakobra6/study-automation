package monitor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/chupakobra6/study-automation/internal/queue"
)

type Result struct {
	DeferredCount         int
	DetailRefreshDueAt    *time.Time
	Source                string
	Status                string
	Detail                string
	Report                string
	Added                 int
	Attachments           int
	RequiredEvidence      []string
	NeedsAnalysis         bool
	AnalysisDecisionKnown bool
	DurationMillis        int64
}

type Source struct {
	Name       string
	ReportPath string
	Timeout    time.Duration
	Background bool
	RetryDelay time.Duration
	Sync       func(context.Context) (Result, error)
	Progress   func(Progress)
}

type Progress struct {
	DeferredCount      int
	DetailRefreshDueAt *time.Time
	Source             string
	Phase              string
	Attempt            int
	Status             string
	Detail             string
	Timeout            time.Duration
	Duration           time.Duration
}

type Report struct {
	GeneratedAt   time.Time
	Results       []Result
	NeedsAnalysis bool
	Path          string
	Pending       queue.Summary
}

type RunError struct {
	Failures []string
}

func (e *RunError) Error() string {
	return "monitoring failed: " + strings.Join(e.Failures, "; ")
}

func Run(ctx context.Context, sources []Source, reportPath, queueDir string, now time.Time) (Report, error) {
	report := Report{GeneratedAt: now.UTC(), Path: reportPath}
	store, err := queue.Open(queueDir)
	if err != nil {
		return report, err
	}
	defer store.Close()
	return RunLocked(ctx, sources, reportPath, store, now)
}

// RunLocked holds the caller's queue lease through the last progress update.
// Two sequential lanes overlap only independent source profiles. Their queue
// entries and report paths are disjoint; callbacks may share the same journal.
func RunLocked(ctx context.Context, sources []Source, reportPath string, store *queue.Store, now time.Time) (Report, error) {
	report := Report{GeneratedAt: now.UTC(), Path: reportPath}
	if err := store.Recover(); err != nil {
		return report, fmt.Errorf("recover pending source report: %w", err)
	}
	var primary, background []int
	names, paths := map[string]bool{}, map[string]bool{}
	for i, source := range sources {
		path, err := filepath.Abs(source.ReportPath)
		if err != nil {
			return report, err
		}
		if names[source.Name] || paths[path] {
			return report, fmt.Errorf("duplicate source or report path: %s", source.Name)
		}
		names[source.Name], paths[path] = true, true
		if source.Background {
			background = append(background, i)
		} else {
			primary = append(primary, i)
		}
	}
	results := make([]Result, len(sources))
	var mu sync.Mutex
	progress := func(source Source, p Progress) {
		mu.Lock()
		defer mu.Unlock()
		notify(source, p)
	}
	// Leave time for the scheduled review. Never truncate the first pass.
	retryDeadline := time.Now().Add(55 * time.Minute)
	lane := func(indices []int) error {
		type retry struct {
			index int
			after time.Time
		}
		var retries []retry
		collect := func(i, attempt int) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			source := sources[i]
			startedAt := now
			if attempt > 1 {
				startedAt = time.Now()
				source.Timeout = min(sourceTimeout(source), time.Until(retryDeadline))
				if source.Timeout <= 0 {
					return nil
				}
			}
			if err := store.Start(source.Name, source.ReportPath, startedAt); err != nil {
				return fmt.Errorf("prepare durable source %s: %w", source.Name, err)
			}
			progress(source, Progress{Source: source.Name, Phase: "started", Attempt: attempt, Timeout: sourceTimeout(source)})
			started := time.Now()
			result, err := syncSource(ctx, source)
			result.DurationMillis = time.Since(started).Milliseconds()
			result.Source = source.Name
			if err != nil && !Failed(result.Status) || result.Status == "" {
				result.Status = "failed"
			}
			failed := Failed(result.Status)
			if failed && result.Detail == "" {
				if err != nil {
					result.Detail = err.Error()
				} else {
					result.Detail = "source reported " + result.Status
				}
			}
			results[i] = result
			if err := store.Complete(queue.Outcome{Source: source.Name, Status: result.Status, Detail: result.Detail, Added: result.Added, Attachments: result.Attachments, RequiredEvidence: result.RequiredEvidence, NeedsAnalysis: result.NeedsAnalysis, AnalysisDecisionKnown: result.AnalysisDecisionKnown, Failed: failed}); err != nil {
				return fmt.Errorf("preserve source %s in pending queue: %w", source.Name, err)
			}
			progress(source, Progress{Source: source.Name, Phase: "finished", DeferredCount: result.DeferredCount, DetailRefreshDueAt: result.DetailRefreshDueAt, Attempt: attempt, Status: result.Status, Detail: result.Detail, Duration: time.Duration(result.DurationMillis) * time.Millisecond})
			if attempt == 1 && source.RetryDelay > 0 && retryable(result, err) {
				retries = append(retries, retry{i, time.Now().Add(source.RetryDelay)})
			}
			return nil
		}
		for _, i := range indices {
			if err := collect(i, 1); err != nil {
				return err
			}
		}
		for _, r := range retries {
			if !r.after.Before(retryDeadline) || !time.Now().Before(retryDeadline) {
				continue
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Until(r.after)):
			}
			if err := collect(r.index, 2); err != nil {
				return err
			}
		}
		return nil
	}
	var err error
	if len(background) > 0 && len(primary) > 0 {
		done := make(chan error, 1)
		go func() { done <- lane(background) }()
		err = errors.Join(lane(primary), <-done)
	} else {
		err = lane(append(primary, background...))
	}
	var failures []string
	for _, result := range results {
		if result.Source == "" {
			continue
		}
		report.Results = append(report.Results, result)
		if Failed(result.Status) {
			failures = append(failures, fmt.Sprintf("%s: %s", result.Source, result.Detail))
		}
	}
	if err != nil {
		return report, err
	}
	report.Pending, err = store.Summary(10, time.Now())
	if err != nil {
		return report, err
	}
	report.NeedsAnalysis = len(report.Pending.Items) > 0
	if err := writeAtomic(reportPath, []byte(render(report)), 0o600); err != nil {
		return report, err
	}
	if len(failures) > 0 {
		return report, &RunError{Failures: failures}
	}
	return report, nil
}

func Failed(status string) bool {
	switch status {
	case "failed", "partial", "blocked", "incomplete":
		return true
	}
	return false
}

// Retry only transport failures and incomplete browser scans. Item-level mail
// backoff, permanent authorization/configuration failures and manual work have
// their own recovery conditions.
func retryable(r Result, cause error) bool {
	if !Failed(r.Status) || (r.Status == "blocked" && r.Source != "github") || r.Source == "manual" {
		return false
	}
	detail := strings.ToLower(r.Detail)
	if cause != nil {
		detail += " " + strings.ToLower(cause.Error())
	}
	for _, s := range []string{"invalid_grant", "unauthorized", "forbidden", "credential", "authentication", "allowlist", "password", "rate limit", "flood_wait", "permission denied", "http 401", "http 403", "http 429", "captcha", "login required", "unrecognized arguments", "max_pages", "max pages"} {
		if strings.Contains(detail, s) {
			return false
		}
	}
	if r.Status == "incomplete" {
		return r.Source == "club404" || r.Source == "netology" || r.Source == "smart_lms"
	}
	for _, s := range []string{"deadline exceeded", "timeout", "timed out", "connection reset", "connection refused", "temporary failure", "temporarily unavailable", "network is unreachable", "no such host", "unexpected eof", "bad gateway", "http 502", "http 503", "http 504", "browser scan failed"} {
		if strings.Contains(detail, s) {
			return true
		}
	}
	return false
}

// Sync runs synchronously: its writes must finish before the queue snapshots
// its report. Collectors must honor cancellation through their I/O adapters.
func syncSource(ctx context.Context, source Source) (Result, error) {
	sourceCtx, cancel := context.WithTimeout(ctx, sourceTimeout(source))
	defer cancel()
	result, err := source.Sync(sourceCtx)
	if contextErr := sourceCtx.Err(); contextErr != nil {
		err = contextErr
		result.Status = "failed"
		result.Detail = contextErr.Error()
	}
	return result, err
}

func sourceTimeout(source Source) time.Duration {
	if source.Timeout > 0 {
		return source.Timeout
	}
	return 5 * time.Minute
}

func notify(source Source, progress Progress) {
	if source.Progress != nil {
		source.Progress(progress)
	}
}

func render(report Report) string {
	var output strings.Builder
	fmt.Fprintln(&output, "# Study Monitoring")
	fmt.Fprintln(&output)
	fmt.Fprintf(&output, "Generated at: %s\n", report.GeneratedAt.Format(time.RFC3339))
	fmt.Fprintf(&output, "Needs analysis: `%t`\n\n", report.NeedsAnalysis)
	fmt.Fprintf(&output, "Pending analysis: %d\n", report.Pending.Pending)
	if report.Pending.OldestAt != nil {
		fmt.Fprintf(&output, "Oldest pending: %s\n", report.Pending.OldestAt.Format(time.RFC3339))
	}
	names := make([]string, 0, len(report.Pending.BySource))
	for source := range report.Pending.BySource {
		names = append(names, source)
	}
	sort.Strings(names)
	for _, source := range names {
		fmt.Fprintf(&output, "- %s: %d pending\n", source, report.Pending.BySource[source])
	}
	for _, item := range report.Pending.Items {
		fmt.Fprintf(&output, "- `%s` | %s | %s | %s | `%s`\n", item.ID, item.Source, item.Kind, item.CreatedAt.Format(time.RFC3339), item.ReportPath)
	}
	if report.Pending.Truncated {
		fmt.Fprintln(&output, "More pending items exist; use the queue summary command.")
	}
	fmt.Fprintln(&output)
	for _, result := range report.Results {
		fmt.Fprintf(&output, "## %s\n\n", result.Source)
		fmt.Fprintf(&output, "- Status: `%s`\n", result.Status)
		fmt.Fprintf(&output, "- Detail: %s\n", result.Detail)
		if result.Added > 0 {
			fmt.Fprintf(&output, "- Added: %d\n", result.Added)
		}
		if result.Attachments > 0 {
			fmt.Fprintf(&output, "- Attachments: %d\n", result.Attachments)
		}
		if len(result.RequiredEvidence) > 0 {
			fmt.Fprintf(&output, "- Required evidence review: %d file(s)\n", len(result.RequiredEvidence))
		}
		if result.Report != "" {
			fmt.Fprintf(&output, "- Source report: `%s`\n", result.Report)
		}
		fmt.Fprintln(&output)
	}
	return output.String()
}

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".monitoring-*.tmp")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if err := temp.Chmod(mode); err != nil {
		temp.Close()
		return err
	}
	if _, err := temp.Write(data); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tempName, path); err != nil {
		return err
	}
	return nil
}

func IsRunError(err error) bool {
	var target *RunError
	return errors.As(err, &target)
}

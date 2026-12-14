package club404

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/chupakobra6/study-automation/internal/monitor"
)

type Config struct {
	APIBackup    bool     `toml:"api_backup"`
	Catalog      bool     `toml:"catalog"`
	Subjects     []string `toml:"subjects"`
	Profile      string   `toml:"profile"`
	StateDir     string   `toml:"state_dir"`
	Checkpoint   string   `toml:"checkpoint"`
	LatestReport string   `toml:"latest_report"`
}

type Runner interface {
	Run(ctx context.Context, dir, name string, args ...string) (stdout, stderr string, err error)
}

type link struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

type item struct {
	Kind               string `json:"kind"`
	URL                string `json:"url"`
	Title              string `json:"title"`
	Subject            string `json:"subject"`
	Deadline           string `json:"deadline"`
	Body               string `json:"body"`
	Links              []link `json:"links"`
	DescriptionMissing bool   `json:"description_missing,omitempty"`
}

type export struct {
	Version  int      `json:"version"`
	BaseURL  string   `json:"base_url"`
	Catalog  bool     `json:"catalog"`
	Subjects []string `json:"subjects"`
	Counts   struct {
		Subjects  int `json:"subjects"`
		Tasks     int `json:"tasks"`
		Materials int `json:"materials"`
	} `json:"counts"`
	Items []item `json:"items"`
}

type checkpoint struct {
	Version  int             `json:"version"`
	Subjects []string        `json:"subjects"`
	Items    map[string]item `json:"items"`
}

func Validate(cfg Config) error {
	if !cfg.Enabled() || cfg.Profile == "" || cfg.StateDir == "" || cfg.Checkpoint == "" || cfg.LatestReport == "" {
		return errors.New("club404 needs catalog or subjects, profile, state, checkpoint and report paths")
	}
	seen := map[string]bool{}
	for _, slug := range cfg.Subjects {
		if slug == "" || seen[slug] {
			return errors.New("club404 subjects must be unique nonempty slugs")
		}
		if !validSubject(slug) {
			return errors.New("club404 subject slug contains an invalid character")
		}
		seen[slug] = true
	}
	return nil
}

func (cfg Config) Enabled() bool {
	return cfg.Catalog || len(cfg.Subjects) > 0
}

func (cfg Config) Scope() string {
	if cfg.Catalog {
		return fmt.Sprintf("course catalog; %d explicitly included subjects", len(cfg.Subjects))
	}
	return fmt.Sprintf("%d configured subjects", len(cfg.Subjects))
}

func validSubject(slug string) bool {
	return slug != "" && strings.IndexFunc(slug, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-'
	}) < 0
}

func Sync(ctx context.Context, cfg Config, harvestDir string, runner Runner, now time.Time) (result monitor.Result, err error) {
	result = monitor.Result{Source: "club404", Status: "failed", Report: cfg.LatestReport}
	if err := Validate(cfg); err != nil {
		result.Detail = err.Error()
		return result, err
	}
	binary := filepath.Join(harvestDir, ".venv", "bin", "hse-lms-harvest")
	if info, statErr := os.Stat(binary); statErr != nil || !info.Mode().IsRegular() {
		err := errors.New("club404 browser adapter is missing")
		result.Detail = err.Error()
		return result, errors.Join(errBrowser, err)
	}
	scanPath := filepath.Join(cfg.StateDir, "scan.json")
	args := []string{"club404-export", "--headless", "--profile", cfg.Profile, "--out", scanPath}
	if cfg.Catalog {
		args = append(args, "--catalog")
	}
	for _, subject := range cfg.Subjects {
		args = append(args, "--subject", subject)
	}
	_, _, runErr := runner.Run(ctx, harvestDir, binary, args...)
	if runErr != nil {
		result.Detail = "club404 browser scan failed: " + runErr.Error()
		return result, errors.Join(errBrowser, runErr)
	}
	data, readErr := os.ReadFile(scanPath)
	if readErr != nil {
		result.Detail = "club404 scan output is missing"
		return result, errors.Join(errBrowser, readErr)
	}
	var current export
	if err := json.Unmarshal(data, &current); err != nil {
		result.Detail = "club404 scan output is invalid"
		return result, errors.Join(errBrowser, err)
	}
	if err := validateExport(current, cfg); err != nil {
		result.Detail = err.Error()
		return result, errors.Join(errBrowser, err)
	}
	previous := checkpoint{Items: map[string]item{}}
	data, readErr = os.ReadFile(cfg.Checkpoint)
	if readErr == nil {
		if err := json.Unmarshal(data, &previous); err != nil || previous.Version != 1 {
			result.Detail = "club404 checkpoint is invalid"
			return result, errors.New(result.Detail)
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		result.Detail = "club404 checkpoint is unreadable"
		return result, readErr
	}
	baseline := errors.Is(readErr, os.ErrNotExist)
	if previous.Subjects == nil {
		// Old checkpoints only record subjects that had at least one item.
		for _, old := range previous.Items {
			if !slices.Contains(previous.Subjects, old.Subject) {
				previous.Subjects = append(previous.Subjects, old.Subject)
			}
		}
	}
	next := checkpoint{Version: 1, Subjects: current.Subjects, Items: map[string]item{}}
	for _, item := range current.Items {
		next.Items[item.URL] = item
	}
	var changes []string
	var evidence []string
	urls := make([]string, 0, len(next.Items))
	for url := range next.Items {
		urls = append(urls, url)
	}
	sort.Strings(urls)
	for _, url := range urls {
		item := next.Items[url]
		old, exists := previous.Items[url]
		if exists && digest(item) == digest(old) {
			continue
		}
		label := "Updated"
		if !exists {
			label = "New"
			if !slices.Contains(previous.Subjects, item.Subject) {
				label = "First observed"
			}
		}
		path := filepath.Join(cfg.StateDir, "evidence", digest(item)+".md")
		if err := writeAtomic(path, []byte(renderItem(item))); err != nil {
			result.Detail = "club404 evidence write failed"
			return result, err
		}
		changes = append(changes, fmt.Sprintf("- %s %s: [%s](%s); evidence: `%s`", label, item.Kind, item.Title, url, path))
		evidence = append(evidence, path)
	}
	for url, old := range previous.Items {
		if _, exists := next.Items[url]; exists || !slices.Contains(next.Subjects, old.Subject) {
			continue
		}
		path := filepath.Join(cfg.StateDir, "evidence", "removed-"+digest(old)+".md")
		if err := writeAtomic(path, []byte("Removed from the current club404 scan; verify in the primary source.\n\n"+renderItem(old))); err != nil {
			result.Detail = "club404 removed-item evidence write failed"
			return result, err
		}
		changes = append(changes, fmt.Sprintf("- Removed %s: [%s](%s); previous evidence: `%s`; verify in primary source", old.Kind, old.Title, url, path))
		evidence = append(evidence, path)
	}
	sort.Strings(changes)
	var outOfScope []string
	for _, slug := range previous.Subjects {
		if !slices.Contains(next.Subjects, slug) {
			outOfScope = append(outOfScope, slug)
		}
	}
	sort.Strings(outOfScope)
	status := "no-changes"
	if baseline {
		status = "baseline"
	} else if len(changes) > 0 {
		status = "delta"
	}
	report := renderReport(now, current, status, changes, outOfScope)
	if err := writeAtomic(cfg.LatestReport, []byte(report)); err != nil {
		result.Detail = "club404 report write failed"
		return result, err
	}
	encoded, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return result, err
	}
	if err := writeAtomic(cfg.Checkpoint, append(encoded, '\n')); err != nil {
		result.Detail = "club404 checkpoint write failed"
		return result, err
	}
	result.Status = status
	result.Detail = fmt.Sprintf("%d subjects; %d tasks; %d materials; %d review items", current.Counts.Subjects, current.Counts.Tasks, current.Counts.Materials, len(changes))
	result.Added = len(changes)
	result.RequiredEvidence = evidence
	result.Attachments = len(evidence)
	result.NeedsAnalysis = len(changes) > 0
	result.AnalysisDecisionKnown = true
	return result, nil
}

func validateExport(current export, cfg Config) error {
	if current.Version != 1 || current.BaseURL != "https://club404.ru" || current.Catalog != cfg.Catalog || current.Counts.Subjects == 0 || current.Counts.Subjects != len(current.Subjects) || len(current.Items) == 0 || len(current.Items) != current.Counts.Tasks+current.Counts.Materials {
		return errors.New("club404 scan is incomplete or has an unexpected schema")
	}
	if !cfg.Catalog && len(current.Subjects) != len(cfg.Subjects) {
		return errors.New("club404 scan does not match the configured subjects")
	}
	allowed := map[string]bool{}
	for _, slug := range current.Subjects {
		if !validSubject(slug) || allowed[slug] {
			return errors.New("club404 scan includes an invalid or repeated subject")
		}
		allowed[slug] = true
	}
	for _, slug := range cfg.Subjects {
		if !allowed[slug] {
			return errors.New("club404 scan is missing a configured subject")
		}
	}
	seen := map[string]bool{}
	tasks, materials := 0, 0
	for _, item := range current.Items {
		if item.DescriptionMissing && item.Kind != "task" {
			return errors.New("club404 missing description is only valid for a task card")
		}
		if !allowed[item.Subject] || item.Title == "" || item.Body == "" || seen[item.URL] || (item.Kind != "task" && item.Kind != "material") {
			return errors.New("club404 scan contains an invalid item")
		}
		prefix := "https://club404.ru/course/2/" + item.Kind + "s/"
		if !strings.HasPrefix(item.URL, prefix) {
			return errors.New("club404 item URL is outside the configured course")
		}
		seen[item.URL] = true
		if item.Kind == "task" {
			tasks++
		} else {
			materials++
		}
	}
	if tasks != current.Counts.Tasks || materials != current.Counts.Materials {
		return errors.New("club404 scan item counts do not match")
	}
	return nil
}

func renderItem(item item) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\nSource: secondary club404\nSubject: %s\nKind: %s\nURL: %s\n", item.Title, item.Subject, item.Kind, item.URL)
	if item.Deadline != "" {
		fmt.Fprintf(&b, "Displayed deadline: %s\n", item.Deadline)
	}
	if item.DescriptionMissing {
		fmt.Fprintln(&b, "Description missing: only the visible task card header is available; assignment requirements are unknown.")
	}
	if strings.Contains(strings.ToLower(item.Body), "произвольная дата") || strings.Contains(strings.ToLower(item.Body), "точного дедлайна пока что нет") {
		fmt.Fprintln(&b, "Deadline warning: club404 says its displayed date is arbitrary; do not use it as a due date.")
	}
	fmt.Fprint(&b, "\n## Content\n\n")
	fmt.Fprintln(&b, item.Body)
	if len(item.Links) > 0 {
		fmt.Fprint(&b, "\n## Links and attachments\n\n")
		for _, link := range item.Links {
			fmt.Fprintf(&b, "- %s: %s\n", link.Label, link.URL)
		}
	}
	return b.String()
}

func renderReport(now time.Time, current export, status string, changes, outOfScope []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# club404 — secondary study source\n\nCollected: %s\nStatus: %s\nSubjects: %d\nTasks: %d\nMaterials: %d\n\n", now.Format(time.RFC3339), status, current.Counts.Subjects, current.Counts.Tasks, current.Counts.Materials)
	fmt.Fprint(&b, "Dates, completion and obligations on this student-run platform require confirmation in LMS, Netology, official schedule, teacher messages or GitHub. A club404 status is not the user's submission status. Content may cover another group.\n\n")
	if len(outOfScope) > 0 {
		fmt.Fprintf(&b, "Subjects outside the current scan: %s. Their pages were not checked for removal.\n\n", strings.Join(outOfScope, ", "))
	}
	if len(changes) > 0 {
		fmt.Fprint(&b, "## Review items\n\nFirst observed means present when a subject enters coverage, not newly published. Review for current obligations without reporting old cards as news.\n\n")
		for _, change := range changes {
			fmt.Fprintln(&b, change)
		}
	}
	return b.String()
}

var relativeBadge = regexp.MustCompile(`([0-9]{2}:[0-9]{2})[0-9]+[[:space:]]+(сек\.|мин\.|час\.|дн\.|день|дня|дней)`)

func digest(value item) string {
	value.Body = relativeBadge.ReplaceAllString(value.Body, "$1")
	value.Links = append([]link(nil), value.Links...)
	for index := range value.Links {
		value.Links[index].Label = relativeBadge.ReplaceAllString(value.Links[index].Label, "$1")
	}
	data, _ := json.Marshal(value)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".club404-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	if err := temp.Chmod(0o600); err != nil {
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
	return os.Rename(temp.Name(), path)
}

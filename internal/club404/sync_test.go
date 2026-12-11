package club404

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chupakobra6/study-automation/internal/monitor"
)

type fixtureRunner struct{ scan export }

func (r fixtureRunner) Run(_ context.Context, _, _ string, args ...string) (string, string, error) {
	for i := range args {
		if args[i] == "--out" && i+1 < len(args) {
			data, _ := json.Marshal(r.scan)
			return "", "", os.WriteFile(args[i+1], data, 0o600)
		}
	}
	return "", "", os.ErrInvalid
}

func TestSecondarySourceBaselineAndChangedDeadline(t *testing.T) {
	dir := t.TempDir()
	harvest := filepath.Join(dir, "harvest")
	binary := filepath.Join(harvest, ".venv", "bin", "hse-lms-harvest")
	if err := os.MkdirAll(filepath.Dir(binary), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, []byte("fixture"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Subjects: []string{"net"}, Profile: filepath.Join(dir, "profile"), StateDir: filepath.Join(dir, "state"), Checkpoint: filepath.Join(dir, "state", "checkpoint.json"), LatestReport: filepath.Join(dir, "report.md")}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	scan := export{Version: 1, BaseURL: "https://club404.ru", Subjects: []string{"net"}}
	scan.Counts.Subjects, scan.Counts.Tasks = 1, 1
	scan.Items = []item{{Kind: "task", URL: "https://club404.ru/course/2/tasks/985", Title: "Сети", Subject: "net", Deadline: "1 окт 2026, 23:59", Body: "Точного дедлайна пока что нет, стоит произвольная дата", Links: []link{{Label: "ЛМС", URL: "https://netology.ru/task"}}}}
	now := time.Date(2026, 9, 30, 7, 0, 0, 0, time.UTC)
	baseline, err := monitor.Run(context.Background(), []monitor.Source{{
		Name: "club404", ReportPath: cfg.LatestReport,
		Sync: func(ctx context.Context) (monitor.Result, error) {
			return Sync(ctx, cfg, harvest, fixtureRunner{scan}, now)
		},
	}}, filepath.Join(dir, "combined.md"), filepath.Join(dir, "queue"), now)
	if err != nil || baseline.Results[0].Status != "baseline" || !baseline.NeedsAnalysis || baseline.Pending.Pending != 1 || len(baseline.Pending.Items[0].RequiredEvidence) != 1 {
		t.Fatalf("first scan must queue the visible task and its evidence: %+v, %v", baseline, err)
	}
	firstReport, err := os.ReadFile(cfg.LatestReport)
	if err != nil || !strings.Contains(string(firstReport), "First observed task:") || strings.Contains(string(firstReport), "New task:") {
		t.Fatalf("first scan described existing content as news: %s, %v", firstReport, err)
	}
	unchanged, err := Sync(context.Background(), cfg, harvest, fixtureRunner{scan}, now.Add(time.Hour))
	if err != nil || unchanged.Status != "no-changes" || unchanged.NeedsAnalysis {
		t.Fatalf("unchanged = %+v, %v", unchanged, err)
	}
	scan.Items[0].Body += "\nНовое пояснение"
	changed, err := Sync(context.Background(), cfg, harvest, fixtureRunner{scan}, now.Add(2*time.Hour))
	if err != nil || changed.Status != "delta" || !changed.NeedsAnalysis || len(changed.RequiredEvidence) != 1 {
		t.Fatalf("changed = %+v, %v", changed, err)
	}
	evidence, err := os.ReadFile(changed.RequiredEvidence[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"secondary club404", "Displayed deadline: 1 окт 2026, 23:59", "arbitrary", "https://netology.ru/task", "Новое пояснение"} {
		if !strings.Contains(string(evidence), want) {
			t.Fatalf("evidence omitted %q", want)
		}
	}
	report, err := os.ReadFile(cfg.LatestReport)
	if err != nil || !strings.Contains(string(report), "verify in primary") && !strings.Contains(string(report), "require confirmation") {
		t.Fatalf("secondary-source report missing provenance: %s, %v", report, err)
	}
	scan.Counts.Tasks, scan.Counts.Materials = 0, 1
	scan.Items = []item{{Kind: "material", URL: "https://club404.ru/course/2/materials/42", Title: "Лекция", Subject: "net", Body: "Текст лекции"}}
	removed, err := Sync(context.Background(), cfg, harvest, fixtureRunner{scan}, now.Add(3*time.Hour))
	if err != nil || removed.Status != "delta" || len(removed.RequiredEvidence) != 2 {
		t.Fatalf("removed item must retain previous content: %+v, %v", removed, err)
	}
	foundPrevious := false
	for _, path := range removed.RequiredEvidence {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		foundPrevious = foundPrevious || strings.Contains(string(data), "Removed from the current club404 scan") && strings.Contains(string(data), "произвольная дата")
	}
	if !foundPrevious {
		t.Fatal("removed item previous content was lost")
	}
}

func TestScopeChangeDoesNotImplyRemovalOrNewPublication(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, ".venv", "bin", "hse-lms-harvest")
	if err := writeAtomic(binary, nil); err != nil {
		t.Fatal(err)
	}
	keep := item{Kind: "task", URL: "https://club404.ru/course/2/tasks/42", Title: "Retained", Subject: "retained", Body: "Instructions"}
	excluded := item{Kind: "task", URL: "https://club404.ru/course/2/tasks/43", Title: "Excluded", Subject: "excluded", Body: "Instructions"}
	cfg := Config{Subjects: []string{keep.Subject}, Profile: dir, StateDir: dir, Checkpoint: filepath.Join(dir, "checkpoint.json"), LatestReport: filepath.Join(dir, "latest.md")}
	// Start with a checkpoint written before subjects were recorded explicitly.
	legacy, err := json.Marshal(checkpoint{Version: 1, Items: map[string]item{keep.URL: keep, excluded.URL: excluded}})
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(cfg.Checkpoint, legacy); err != nil {
		t.Fatal(err)
	}
	scan := export{Version: 1, BaseURL: "https://club404.ru", Subjects: cfg.Subjects, Items: []item{keep}}
	scan.Counts.Subjects, scan.Counts.Tasks = 1, 1
	now := time.Now()
	narrowed, err := Sync(context.Background(), cfg, dir, fixtureRunner{scan}, now)
	if err != nil || narrowed.Status != "no-changes" || narrowed.NeedsAnalysis || len(narrowed.RequiredEvidence) != 0 {
		t.Fatalf("narrowing acted like an academic delta: %+v, %v", narrowed, err)
	}
	report, err := os.ReadFile(cfg.LatestReport)
	if err != nil || !strings.Contains(string(report), "outside the current scan: excluded") || strings.Contains(string(report), "Removed task") {
		t.Fatalf("narrowing report misrepresented exclusion: %s, %v", report, err)
	}
	cfg.Subjects = []string{keep.Subject, excluded.Subject}
	scan.Subjects, scan.Items = cfg.Subjects, []item{keep, excluded}
	scan.Counts.Subjects, scan.Counts.Tasks = 2, 2
	expanded, err := Sync(context.Background(), cfg, dir, fixtureRunner{scan}, now.Add(time.Hour))
	if err != nil || expanded.Status != "delta" || !expanded.NeedsAnalysis || len(expanded.RequiredEvidence) != 1 {
		t.Fatalf("resuming coverage failed to distinguish the first observation: %+v, %v", expanded, err)
	}
	report, err = os.ReadFile(cfg.LatestReport)
	if err != nil || !strings.Contains(string(report), "First observed task: [Excluded]") || strings.Contains(string(report), "New task:") {
		t.Fatalf("scope expansion described existing content as news: %s, %v", report, err)
	}
}

func TestRejectsIncompleteScanWithoutAdvancingCheckpoint(t *testing.T) {
	dir := t.TempDir()
	harvest := filepath.Join(dir, "harvest")
	binary := filepath.Join(harvest, ".venv", "bin", "hse-lms-harvest")
	if err := os.MkdirAll(filepath.Dir(binary), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, []byte("fixture"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Subjects: []string{"net"}, Profile: filepath.Join(dir, "profile"), StateDir: filepath.Join(dir, "state"), Checkpoint: filepath.Join(dir, "state", "checkpoint.json"), LatestReport: filepath.Join(dir, "report.md")}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	scan := export{Version: 1, BaseURL: "https://club404.ru", Subjects: []string{"net"}}
	scan.Counts.Subjects, scan.Counts.Tasks = 1, 1
	_, err := Sync(context.Background(), cfg, harvest, fixtureRunner{scan}, time.Now())
	if err == nil {
		t.Fatal("incomplete scan was accepted")
	}
	if _, err := os.Stat(cfg.Checkpoint); !os.IsNotExist(err) {
		t.Fatalf("checkpoint advanced after incomplete scan: %v", err)
	}
}

func TestCatalogExportIncludesNewAndSupplementalSubjects(t *testing.T) {
	current := export{
		Version: 1, BaseURL: "https://club404.ru", Catalog: true,
		Subjects: []string{"existing", "new-subject", "supplement"},
		Items:    []item{{Kind: "task", URL: "https://club404.ru/course/2/tasks/42", Title: "Task", Subject: "new-subject", Body: "Instructions"}},
	}
	current.Counts.Subjects, current.Counts.Tasks = 3, 1
	cfg := Config{Catalog: true, Subjects: []string{"supplement"}}
	if err := validateExport(current, cfg); err != nil {
		t.Fatal(err)
	}
	current.Catalog = false
	if err := validateExport(current, cfg); err == nil {
		t.Fatal("explicitly scoped output was accepted as catalog output")
	}
	current.Catalog = true
	current.Subjects[2] = "different-subject"
	if err := validateExport(current, cfg); err == nil {
		t.Fatal("catalog output omitted an explicitly included subject")
	}
}

func TestCountdownDoesNotChangeItemDigest(t *testing.T) {
	old := item{Body: "Дедлайн 30 сен 2026, 23:5922 час.", Links: []link{{Label: "Дедлайн 30 сен 2026, 23:5922 час.", URL: "https://club404.ru/course/2/tasks/1024"}}}
	new := item{Body: "Дедлайн 30 сен 2026, 23:5921 час.", Links: []link{{Label: "Дедлайн 30 сен 2026, 23:5921 час.", URL: "https://club404.ru/course/2/tasks/1024"}}}
	if digest(old) != digest(new) {
		t.Fatal("live countdown created a content change")
	}
	new.Body += " Новое условие"
	if digest(old) == digest(new) {
		t.Fatal("real content change was hidden")
	}
}

func TestTaskWithoutDescriptionKeepsEvidenceGap(t *testing.T) {
	value := item{Kind: "task", Title: "Agree a topic", Subject: "net", URL: "https://club404.ru/course/2/tasks/1200", Body: "Agree a topic\nDeadline 10 November", DescriptionMissing: true}
	current := export{Version: 1, BaseURL: "https://club404.ru", Subjects: []string{"net"}, Items: []item{value}}
	current.Counts.Subjects, current.Counts.Tasks = 1, 1
	if err := validateExport(current, Config{Subjects: []string{"net"}}); err != nil {
		t.Fatal(err)
	}
	if evidence := renderItem(value); !strings.Contains(evidence, "assignment requirements are unknown") || !strings.Contains(evidence, value.Body) {
		t.Fatalf("description gap or source header was lost: %s", evidence)
	}
	withDescription := value
	withDescription.DescriptionMissing = false
	if digest(withDescription) == digest(value) {
		t.Fatal("a recovered description did not change the source identity")
	}
	current.Items[0].Kind = "material"
	if err := validateExport(current, Config{Subjects: []string{"net"}}); err == nil {
		t.Fatal("missing material body accepted")
	}
}

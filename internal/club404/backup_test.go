package club404

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chupakobra6/study-automation/internal/monitor"
)

func TestBackupThroughQueue(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{APIBackup: true, Subjects: []string{"demo"}, StateDir: dir, Profile: filepath.Join(dir, "profile"), Checkpoint: filepath.Join(dir, "checkpoint.json"), LatestReport: filepath.Join(dir, "latest.md")}
	original, _ := json.Marshal(checkpoint{Version: 1, Items: map[string]item{"old": {Title: "Old", Subject: "demo"}}})
	if err := os.WriteFile(cfg.Checkpoint, original, 0600); err != nil {
		t.Fatal(err)
	}
	recovered := false
	mockAPI(t, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/api/v1/tasks":
			return apiReply(`{"count":3,"limit":100,"offset":0,"hasMore":false,"items":[` + exampleTask + `,{"title":"Another","subject":"demo","url":"/course/2/tasks/2"},{"title":"Skip","subject":"outside","url":"/course/2/tasks/3"}]}`)
		case "/api/v1/materials":
			return apiReply(`{"count":0,"limit":100,"offset":0,"hasMore":false,"items":[]}`)
		case "/api/v1/tasks/1":
			return apiReply(strings.TrimSuffix(exampleTask, "}") + `,"bodyMarkdown":"Read chapter one"}`)
		case "/api/v1/tasks/2":
			if recovered {
				return apiReply(`{"title":"Another","subject":"demo","url":"/course/2/tasks/2","topics":[{"title":"Study"}]}`)
			}
			resp, _ := apiReply("{}")
			resp.StatusCode = 404
			return resp, nil
		default:
			t.Fatalf("out of scope: %s", r.URL.Path)
			return nil, nil
		}
	})
	source := monitor.Source{Name: "club404", ReportPath: cfg.LatestReport, Sync: func(ctx context.Context) (monitor.Result, error) {
		return SyncWithBackup(ctx, cfg, dir, nil, time.Now(), func(context.Context) (string, error) { return "sample-key", nil })
	}}
	for i, n := range []int{2, 0, 1, 0} {
		recovered = i >= 2
		report, err := monitor.Run(t.Context(), []monitor.Source{source}, filepath.Join(dir, "combined.md"), filepath.Join(dir, "queue"), time.Now())
		if err == nil || len(report.Results) != 1 {
			t.Fatalf("expected partial report: %+v %v", report, err)
		}
		got := report.Results[0]
		if got.Status != "incomplete" || len(got.RequiredEvidence) != n || got.NeedsAnalysis != (n > 0) {
			t.Fatalf("step %d: %+v", i, got)
		}
		if i == 0 && report.Pending.Pending != 1 {
			t.Fatal("missing backup event")
		}
		var all string
		for _, path := range got.RequiredEvidence {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			all += string(data)
		}
		if i == 0 && (!strings.Contains(all, "3 янв 2028, 13:00") || !strings.Contains(all, "Read chapter one") || !strings.Contains(all, "unavailable")) {
			t.Fatal(all)
		}
		if i == 2 && !strings.Contains(all, "Description missing") {
			t.Fatal(all)
		}
		saved, _ := os.ReadFile(cfg.Checkpoint)
		if string(saved) != string(original) {
			t.Fatal("browser checkpoint changed")
		}
	}
}

func TestBrowserSuccessDoesNotReadToken(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{APIBackup: true, Catalog: true, Profile: dir, StateDir: dir, Checkpoint: filepath.Join(dir, "checkpoint.json"), LatestReport: filepath.Join(dir, "report.md")}
	bin := filepath.Join(dir, ".venv", "bin", "hse-lms-harvest")
	if err := os.MkdirAll(filepath.Dir(bin), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, nil, 0700); err != nil {
		t.Fatal(err)
	}
	scan := export{Version: 1, Catalog: true, BaseURL: clubOrigin, Subjects: []string{"demo"}, Items: []item{{Kind: "task", URL: clubOrigin + "/course/2/tasks/1", Subject: "demo", Title: "Practice", Body: "Read"}}}
	scan.Counts.Subjects, scan.Counts.Tasks = 1, 1
	_, err := SyncWithBackup(t.Context(), cfg, dir, fixtureRunner{scan}, time.Now(), func(context.Context) (string, error) { t.Fatal("unexpected credential read"); return "", nil })
	if err != nil {
		t.Fatal(err)
	}
}

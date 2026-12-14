package main

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/chupakobra6/study-automation/internal/monitor"
)

func TestCollectionRunPreservesFailedSourceAndCompletedPeers(t *testing.T) {
	started := time.Date(2026, 9, 24, 4, 0, 0, 0, time.UTC)
	sources := []monitor.Source{{Name: "gmail"}, {Name: "telegram"}}
	run := newCollectionRun(started, sources, true)
	run = applyCollectionProgress(run, monitor.Progress{Source: "gmail", Phase: "started"})
	if run.Sources[0].Status != "running" || run.Sources[1].Status != "pending" {
		t.Fatalf("source progress not isolated: %+v", run.Sources)
	}
	dir := filepath.Join(t.TempDir(), "runs")
	if err := saveCollectionRun(dir, run, false); err != nil {
		t.Fatal(err)
	}
	before, err := loadCollectionRun(dir)
	if err != nil || before.Status != "running" || len(before.Sources) != 2 {
		t.Fatalf("running collection not observable: %+v, %v", before, err)
	}
	aborted := finishCollectionRun(run, errors.New("queue write failed"), started.Add(time.Second))
	if status := collectionBrief(aborted, nil, started.Add(2*time.Second)); status["ready"] != false {
		t.Fatalf("interrupted full collection must not look ready: %+v", status)
	}
	run = applyCollectionProgress(run, monitor.Progress{Source: "gmail", Phase: "finished", Status: "failed", Detail: "credential rejected", Duration: 20 * time.Millisecond})
	run = applyCollectionProgress(run, monitor.Progress{Source: "telegram", Phase: "finished", Status: "delta", Duration: 1200 * time.Millisecond})
	run = finishCollectionRun(run, errors.New("gmail failed"), started.Add(2*time.Second))
	if err := saveCollectionRun(dir, run, true); err != nil {
		t.Fatal(err)
	}
	after, err := loadCollectionRun(dir)
	if err != nil || after.Status != "partial" || after.Sources[0].Detail != "credential rejected" || after.Sources[1].DurationMillis != 1200 {
		t.Fatalf("collection result lost source state: %+v, %v", after, err)
	}
	status := collectionBrief(after, nil, started.Add(3*time.Second))
	if status["ready"] != true {
		t.Fatalf("partial collection should be ready for analysis: %+v", status)
	}
	status = collectionBrief(after, nil, started.Add(24*time.Hour))
	if status["ready"] != false {
		t.Fatalf("yesterday's collection should not look current: %+v", status)
	}
	after.FullScope = false
	status = collectionBrief(after, nil, started.Add(3*time.Second))
	if status["ready"] != false {
		t.Fatalf("single-source diagnostic should not replace full collection: %+v", status)
	}
}

func TestDailyRecoveryUsesEachLatestFinishedSourceWithoutRewritingHistory(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 1, 1, 19, 0, 0, 0, time.UTC)
	save := func(at time.Time, full bool, states ...collectedSource) collectionRun {
		run := newCollectionRun(at, nil, full)
		run.Sources = states
		var err error
		for _, source := range states {
			if monitor.Failed(source.Status) {
				err = &monitor.RunError{Failures: []string{"transport offline"}}
			}
		}
		run = finishCollectionRun(run, err, at.Add(time.Second))
		if err := saveCollectionRun(dir, run, true); err != nil {
			t.Fatal(err)
		}
		return run
	}
	first := save(start, true, collectedSource{Name: "lms", Status: "failed"}, collectedSource{Name: "mail", Status: "incomplete"})
	save(start.Add(time.Minute), false, collectedSource{Name: "mail", Status: "delta"})
	save(start.Add(time.Minute*2), false, collectedSource{Name: "lms", Status: "pending"})
	run, err := loadCollectionRun(dir)
	if err != nil || run.Status != "partial" || run.Sources[1].Status != "delta" || run.Sources[0].Status != "failed" {
		t.Fatalf("partial=%+v %v", run, err)
	}
	lms := save(start.Add(3*time.Minute), false, collectedSource{Name: "lms", Status: "no-changes"})
	save(start.Add(2*time.Hour), false, collectedSource{Name: "mail", Status: "failed"})
	run, err = loadCollectionRun(dir)
	status := collectionBrief(run, err, start.Add(5*time.Minute))
	if err != nil || status["ready"] != true || status["full_status"] != "partial" || status["status"] != "complete" || run.ID != first.ID || run.Sources[0].RecoveryRunID != lms.ID || run.Error != "" {
		t.Fatalf("unexpected recovery: %+v %v", status, err)
	}
	save(start.Add(time.Hour), false, collectedSource{Name: "mail", Status: "blocked"})
	run, err = loadCollectionRun(dir)
	if err != nil || run.Status != "partial" || run.Sources[1].Status != "blocked" {
		t.Fatalf("lost a newer failure: %+v %v", run, err)
	}
	save(start.Add(70*time.Minute), true, collectedSource{Name: "mail", Status: "failed"})
	run, err = loadCollectionRun(dir)
	if err != nil || run.Status != "partial" || run.Sources[0].RecoveryRunID != "" {
		t.Fatalf("old success reused: %+v %v", run, err)
	}
}

func TestFullSyncErrorEndsWithMatchingLaunchMarker(t *testing.T) {
	run := collectionRun{ID: "example", FullScope: true, Status: "partial"}
	err := finishSyncLog(nil, run, errors.New("source error"))
	if err == nil || err.Error() != "source error\ncollection_run_id=example phase=finished full_scope=true status=partial" {
		t.Fatalf("launchd log suffix: %v", err)
	}
}

func TestRecoveryMustMatchTheOriginalCollectionScope(t *testing.T) {
	t0 := time.Now().UTC().Truncate(24 * time.Hour)
	base := collectionRun{FullScope: true, ScopeHash: "entire-plan", StartedAt: t0, Status: "partial", Error: "monitoring failed: offline", FinishedAt: &t0, Sources: []collectedSource{{Name: "lms", Status: "failed"}}}
	t1 := t0.Add(time.Minute)
	update := collectionRun{ID: "B", ScopeHash: "one-course", StartedAt: t1, Status: "complete", FinishedAt: &t1, Sources: []collectedSource{{Name: "lms", Status: "no-changes"}}}
	if effectiveCollection(base, []collectionRun{update}).Status != "partial" {
		t.Fatal("narrower results closed a wider gap")
	}
	update.ScopeHash = base.ScopeHash
	for _, status := range []string{"paused", "unknown"} {
		update.Sources[0].Status = status
		if effectiveCollection(base, []collectionRun{update}).Status != "partial" {
			t.Fatalf("invalid recovery status: %s", status)
		}
	}
}

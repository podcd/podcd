package state

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/podcd/podcd/pkg/model"
)

func TestLoadMissingFileIsEmptyNotAnError(t *testing.T) {
	s := NewFileStore(filepath.Join(t.TempDir(), "state.json"))
	got, err := s.Load()
	if err != nil {
		t.Fatalf("a first run must not fail: %v", err)
	}
	if len(got.Applications) != 0 {
		t.Fatal("a fresh state should be empty")
	}
}

func TestSaveAndLoadRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	store := NewFileStore(path)

	st, _ := store.Load()
	st.Host = "prod-web-01"
	st.RecordApplied(model.Application{Name: "api", Image: "img@sha256:a"}, "infra=abc123", time.Now())
	st.LastSuccess = &Attempt{At: time.Now().UTC(), Actions: []string{"create api"}}
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}

	back, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if back.Host != "prod-web-01" {
		t.Errorf("host = %q", back.Host)
	}
	rec := back.Applications["api"]
	if rec.Image != "img@sha256:a" || rec.SpecHash == "" || rec.Revision != "infra=abc123" {
		t.Errorf("application record did not survive: %+v", rec)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("state file mode = %v, want 0600", info.Mode().Perm())
	}
}

func TestPreviousDeploymentIsKept(t *testing.T) {
	st := State{Applications: map[string]AppRecord{}}
	now := time.Now()
	st.RecordApplied(model.Application{Name: "api", Image: "img@sha256:old"}, "infra=aaa", now)
	st.RecordApplied(model.Application{Name: "api", Image: "img@sha256:new"}, "infra=bbb", now)

	rec := st.Applications["api"]
	if rec.Image != "img@sha256:new" {
		t.Errorf("current image = %q", rec.Image)
	}
	if rec.PreviousImage != "img@sha256:old" || rec.PreviousRevision != "infra=aaa" {
		t.Errorf("the previous deployment was not kept: %+v", rec)
	}
}

func TestUnchangedApplicationDoesNotOverwriteHistory(t *testing.T) {
	st := State{Applications: map[string]AppRecord{}}
	app := model.Application{Name: "api", Image: "img@sha256:a"}
	st.RecordApplied(app, "infra=aaa", time.Now())
	st.RecordApplied(app, "infra=bbb", time.Now())
	if st.Applications["api"].PreviousImage != "" {
		t.Error("re-applying the same spec must not invent a previous deployment")
	}
}

func TestCorruptStateStartsFreshAndSaysSo(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := NewFileStore(path)
	st, err := store.Load()
	if err == nil {
		t.Fatal("a corrupt state file must be reported")
	}
	if st.Applications == nil {
		t.Fatal("the agent must still be able to carry on with an empty state")
	}
}

func TestHealthIsRecorded(t *testing.T) {
	st := State{Applications: map[string]AppRecord{}}
	st.RecordHealth(model.Health{App: "api", Status: model.HealthHealthy, Message: "GET /health: 200", CheckedAt: time.Now()})
	if st.Applications["api"].Health != "healthy" {
		t.Fatalf("health was not recorded: %+v", st.Applications["api"])
	}
}

// Rolled-back updates count per desired version; a success clears the record (#64).
func TestRolledBackAttemptsCountPerVersion(t *testing.T) {
	var s State
	a := model.Application{Name: "api", Image: "a"}
	b := model.Application{Name: "api", Image: "b"}
	cause := errors.New("failed")
	for i, step := range []struct {
		app  model.Application
		want int
	}{{a, 1}, {a, 2}, {b, 1}} {
		if got := s.RecordRolledBack(step.app, "rev", cause, time.Now()); got != step.want {
			t.Errorf("step %d: %d attempts, want %d", i, got, step.want)
		}
	}
	if r := s.Applications["api"].OutOfSync.Reason; r != ReasonRolledBack {
		t.Errorf("reason %q, want %q", r, ReasonRolledBack)
	}
	s.RecordApplied(b, "rev", time.Now())
	if s.Applications["api"].OutOfSync != nil {
		t.Error("a successful apply left the record")
	}
}

// A record written before reasons existed loads as rolled_back, the only reason then.
func TestAnOutOfSyncRecordWithoutReasonLoadsAsRolledBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte(`{"applications":{"api":{"name":"api","outOfSync":{"specHash":"x","attempts":2}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := NewFileStore(path).Load()
	if err != nil {
		t.Fatal(err)
	}
	if o := s.Applications["api"].OutOfSync; o == nil || o.Reason != ReasonRolledBack || o.Attempts != 2 {
		t.Fatalf("record %+v, want reason %q", o, ReasonRolledBack)
	}
}

func TestRecordOutcomeSetsAndClearsTheLastError(t *testing.T) {
	var s State
	t1 := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	s.RecordOutcome("web", OutcomeFailed, errors.New("pull denied"), t1)
	r := s.Applications["web"]
	if r.Name != "web" || r.LastOutcome != "failed" || r.LastError != "pull denied" || r.LastErrorAt != "2026-12-10T09:00:00Z" || r.LastAttemptAt != "2026-12-10T09:00:00Z" {
		t.Fatalf("failed: %+v", r)
	}
	s.RecordOutcome("web", OutcomeNotEvaluated, nil, t2)
	r = s.Applications["web"]
	if r.LastOutcome != "not_evaluated" || r.LastError != "pull denied" || r.LastErrorAt != "2026-12-10T09:00:00Z" || r.LastAttemptAt != "2026-12-10T09:01:00Z" {
		t.Fatalf("not_evaluated must keep the old error and its time: %+v", r)
	}
	s.RecordOutcome("web", OutcomeDegraded, nil, t2)
	if r = s.Applications["web"]; r.LastError != "pull denied" {
		t.Fatalf("degraded must keep the old error: %+v", r)
	}
	s.RecordOutcome("web", OutcomeUnchanged, nil, t2)
	if r = s.Applications["web"]; r.LastError != "" || r.LastErrorAt != "" {
		t.Fatalf("unchanged must clear the error: %+v", r)
	}
}

func TestRecordOutcomeLeavesAppliedFieldsAlone(t *testing.T) {
	s := State{Applications: map[string]AppRecord{"web": {Name: "web", Image: "web:1", SpecHash: "h1", Revision: "9b1e004", PreviousImage: "web:0"}}}
	s.RecordOutcome("web", OutcomeFailed, errors.New("x"), time.Now())
	r := s.Applications["web"]
	if r.Image != "web:1" || r.SpecHash != "h1" || r.Revision != "9b1e004" || r.PreviousImage != "web:0" {
		t.Fatalf("applied fields changed: %+v", r)
	}
}

// A state.json written by an older agent has none of the outcome fields.
func TestStateWithoutOutcomeFieldsLoads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	old := `{"version":1,"consecutiveFailures":0,"applications":{"web":{"name":"web","image":"web:1","specHash":"h1"}}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := NewFileStore(path).Load()
	if err != nil || s.Applications["web"].LastOutcome != "" || s.PreviousSuccess != nil {
		t.Fatalf("load: %v %+v", err, s)
	}
}

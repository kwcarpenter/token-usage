package antigravity

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kmccarp/token-usage/internal/limits"
	"github.com/kmccarp/token-usage/internal/store"
)

const sampleUnused3P = `{"status":"SUCCESS","response":"Gemini Models\tWeekly Limit Remaining\t90%\t2026-12-25T18:06:03Z","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":0.8978295922279358,"reset_time":"2026-12-25T18:06:03Z"},{"id":"gemini-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":0.6127249598503113,"reset_time":"2026-12-18T23:06:03Z"}]},{"name":"Claude and GPT models","buckets":[{"id":"3p-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":1},{"id":"3p-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":1}]}]}}}`

const sampleUsed3P = `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":0.6,"reset_time":"2026-12-18T23:06:03Z"},{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.9,"reset_time":"2026-12-25T18:06:03Z"}]},{"name":"Claude and GPT models","buckets":[{"id":"3p-weekly","window":"weekly","remaining_fraction":0.955,"reset_time":"2026-12-25T20:00:00Z"},{"id":"3p-5h","window":"5h","remaining_fraction":0.82,"reset_time":"2026-12-18T23:30:00Z"}]}]}}}`

const sampleWorkspaceInfo = `{"status":"SUCCESS","response":"Gemini Teams Quota: included with your Google Workspace plan","command":{"name":"usage","data":{"description":"Shared quota across Gemini for business","groups":[]}}}`

func TestParseHidesUntouched3PWithQuietNote(t *testing.T) {
	p := &Provider{Run: func(context.Context, string) ([]byte, error) { return []byte(sampleUnused3P), nil }}
	l, err := p.Fetch(context.Background())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(l.Windows) != 2 {
		t.Fatalf("expected 2 windows, got %+v", l.Windows)
	}
	if l.Windows[0].Key != "gemini-5h" || l.Windows[0].Scope != "Gemini" || l.Windows[0].WindowMinutes != 300 || l.Windows[0].Utilization != 38.7 {
		t.Fatalf("win 0: %+v", l.Windows[0])
	}
	if l.Windows[1].Key != "gemini-weekly" || l.Windows[1].Scope != "Gemini" || l.Windows[1].WindowMinutes != 10080 || l.Windows[1].Utilization != 10.2 {
		t.Fatalf("win 1: %+v", l.Windows[1])
	}
	if len(l.Notes) != 1 || !strings.Contains(l.Notes[0], "Claude & GPT: 0% used") {
		t.Fatalf("notes: %+v", l.Notes)
	}
}

func TestParseShows3PWhenUsed(t *testing.T) {
	p := &Provider{Run: func(context.Context, string) ([]byte, error) { return []byte(sampleUsed3P), nil }}
	l, err := p.Fetch(context.Background())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(l.Windows) != 4 {
		t.Fatalf("expected 4 windows, got %+v", l.Windows)
	}
	if l.Windows[2].Key != "3p-5h" || l.Windows[2].Scope != "Claude & GPT" || l.Windows[2].Utilization != 18 {
		t.Fatalf("win 2: %+v", l.Windows[2])
	}
	if l.Windows[3].Key != "3p-weekly" || l.Windows[3].Scope != "Claude & GPT" || l.Windows[3].Utilization != 4.5 {
		t.Fatalf("win 3: %+v", l.Windows[3])
	}
	if len(l.Notes) != 0 {
		t.Fatalf("unexpected notes: %+v", l.Notes)
	}
}

func TestAbsentOmitsCardFromPoller(t *testing.T) {
	p := &Provider{Bin: filepath.Join(t.TempDir(), "missing-agy"), AntigravityDir: t.TempDir()}
	_, err := p.Fetch(context.Background())
	if !errors.Is(err, limits.ErrAbsent) {
		t.Fatalf("expected ErrAbsent, got %v", err)
	}
	poller := limits.NewPoller([]limits.Provider{p}, nil)
	poller.Refresh(context.Background())
	if got := poller.Latest(); len(got) != 0 {
		t.Fatalf("expected absent provider omitted from Latest, got %+v", got)
	}
}

func TestFallbackToStoredSnapshot(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "idx.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SaveLimitSnapshot("antigravity", time.Now().Add(-5*time.Minute).UnixMilli(), sampleUnused3P); err != nil {
		t.Fatal(err)
	}
	p := &Provider{
		Store: st,
		Run:   func(context.Context, string) ([]byte, error) { return nil, errors.New("offline") },
	}
	l, err := p.Fetch(context.Background())
	if err != nil {
		t.Fatalf("expected fallback snapshot, got err: %v", err)
	}
	if len(l.Windows) != 2 {
		t.Fatalf("windows: %+v", l.Windows)
	}
	if !strings.Contains(strings.Join(l.Notes, "\n"), "last saved snapshot") {
		t.Fatalf("expected fallback note, got %+v", l.Notes)
	}
}

func TestWorkspaceInfoWithoutGroups(t *testing.T) {
	p := &Provider{Run: func(context.Context, string) ([]byte, error) { return []byte(sampleWorkspaceInfo), nil }}
	l, err := p.Fetch(context.Background())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(l.Windows) != 0 || len(l.Notes) != 1 || !strings.Contains(l.Notes[0], "Gemini Teams Quota") {
		t.Fatalf("workspace info: %+v", l)
	}
}

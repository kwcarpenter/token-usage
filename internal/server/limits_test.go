package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/kmccarp/token-usage/internal/limits"
	"github.com/kmccarp/token-usage/internal/model"
	"github.com/kmccarp/token-usage/internal/store"
)

type staticLimits struct {
	src string
	l   model.Limits
}

func (s staticLimits) Source() string                              { return s.src }
func (s staticLimits) Interval() time.Duration                     { return time.Hour }
func (s staticLimits) Fetch(context.Context) (model.Limits, error) { return s.l, nil }

func TestHandleLimitsCountsScopedGroupsSeparately(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "idx.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now()
	b, err := st.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range []model.Event{
		{Source: "antigravity", Key: "s1:1", SessionID: "s1", TS: now.Add(-10 * time.Minute).UnixMilli(), Model: "gemini-4-neon-high", Input: 1000, CacheRead: 500, Output: 100},
		{Source: "antigravity", Key: "s1:2", SessionID: "s1", TS: now.Add(-5 * time.Minute).UnixMilli(), Model: "claude-opus-5-5-high", Input: 200, Output: 50},
		{Source: "antigravity", Key: "s1:3", SessionID: "s1", TS: now.Add(-2 * time.Minute).UnixMilli(), Model: "gpt-5.4", Input: 300, Output: 50},
	} {
		if err := b.Event(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Commit(); err != nil {
		t.Fatal(err)
	}

	poller := limits.NewPoller([]limits.Provider{
		staticLimits{
			src: "antigravity",
			l: model.Limits{
				Source: "antigravity",
				Windows: []model.Window{
					{Key: "gemini-5h", Label: "5-hour", Scope: "Gemini", Utilization: 38.7, WindowMinutes: 300, ResetsAt: now.Add(2 * time.Hour)},
					{Key: "3p-5h", Label: "5-hour", Scope: "Claude & GPT", Utilization: 18, WindowMinutes: 300, ResetsAt: now.Add(4 * time.Hour)},
				},
			},
		},
	}, nil)
	poller.Refresh(context.Background())

	srv := &Server{Store: st, Poller: poller}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/limits", nil))
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var got []limitsView
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || len(got[0].Windows) != 2 {
		t.Fatalf("unexpected limits: %+v", got)
	}
	if got[0].Windows[0].Local.Total != 1600 || got[0].Windows[0].Local.Requests != 1 {
		t.Fatalf("gemini local totals: %+v", got[0].Windows[0].Local)
	}
	if got[0].Windows[1].Local.Total != 600 || got[0].Windows[1].Local.Requests != 2 {
		t.Fatalf("claude & gpt local totals: %+v", got[0].Windows[1].Local)
	}
}

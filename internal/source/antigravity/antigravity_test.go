package antigravity

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/kmccarp/token-usage/internal/store"
	"github.com/kmccarp/token-usage/internal/workspace"
)

const parentTranscript = `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-18T18:07:37Z","content":"<USER_REQUEST>\nAdd antigravity to token usage\n</USER_REQUEST>"}
{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-18T18:07:38Z","model":"gemini-4-neon-high","input_tokens":10000,"cache_read_tokens":0,"output_tokens":300,"tool_calls":[{"name":"invoke_subagent","args":{"Role":"\"Backend Reviewer\"","TypeName":"\"research\""}}]}
{"step_index":2,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-12-18T18:07:40Z","content":"Created At: 2026-12-18T15:07:40-03:00\nCreated the following subagent:\n{\n  \"conversationId\": \"22222222-2222-2222-2222-222222222222\"\n}"}
{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","status":"CANCELED","created_at":"2026-12-18T18:07:50Z","model":"gemini-4-neon-high","input_tokens":2000,"cache_read_tokens":8000,"output_tokens":150}
{"step_index":4,"source":"SYSTEM","type":"CHECKPOINT","status":"DONE","created_at":"2026-12-18T18:08:00Z","input_tokens":3000,"cache_read_tokens":11000,"output_tokens":500,"content":"# Resuming from a compaction"}
`

const childTranscript = `{"step_index":0,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-12-18T18:07:41Z","content":"<SYSTEM_MESSAGE>\n[Message] timestamp=2026-12-18T18:07:40Z sender=11111111-1111-1111-1111-111111111111 priority=MESSAGE_PRIORITY_HIGH content=Review backend code\n</SYSTEM_MESSAGE>"}
{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-18T18:07:42Z","model":"gemini-4-hydrogen-high","input_tokens":4000,"cache_read_tokens":1000,"output_tokens":200}
`

func writeSummariesDB(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`
		CREATE TABLE conversation_summaries (
			conversation_id TEXT PRIMARY KEY,
			title TEXT NOT NULL DEFAULT '',
			workspace_uris TEXT NOT NULL DEFAULT '[]',
			agent_name TEXT NOT NULL DEFAULT '',
			parent_conversation_id TEXT NOT NULL DEFAULT ''
		);
		INSERT INTO conversation_summaries VALUES
			('11111111-1111-1111-1111-111111111111', 'Antigravity Token Usage', '["file:///Users/alice/worktrees/token-usage/antigrav-tokens"]', '', ''),
			('22222222-2222-2222-2222-222222222222', '', '["file:///Users/alice/worktrees/token-usage/antigrav-tokens"]', 'research', '11111111-1111-1111-1111-111111111111');
	`)
	if err != nil {
		t.Fatal(err)
	}
}

func TestScanWithSummariesAndSubagent(t *testing.T) {
	root := t.TempDir()
	parentID := "11111111-1111-1111-1111-111111111111"
	childID := "22222222-2222-2222-2222-222222222222"
	for id, body := range map[string]string{parentID: parentTranscript, childID: childTranscript} {
		dir := filepath.Join(root, "brain", id, ".system_generated", "logs")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "transcript.jsonl"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		// transcript_full.jsonl sits beside transcript.jsonl and must not be double-counted.
		if err := os.WriteFile(filepath.Join(dir, "transcript_full.jsonl"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeSummariesDB(t, filepath.Join(root, "conversation_summaries.db"))

	st, err := store.Open(filepath.Join(t.TempDir(), "idx.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ws, _ := workspace.NewForHome("/Users/alice", nil)
	src := &Source{Root: root}
	ctx := context.Background()

	res, err := src.Scan(ctx, st, ws)
	if err != nil || res.FilesSeen != 2 || res.Events != 4 {
		t.Fatalf("scan: %+v %v", res, err)
	}

	total, _ := st.Totals(ctx, store.Filter{Source: "antigravity"})
	wantInput := int64(10000 + 2000 + 3000 + 4000)
	wantCache := int64(0 + 8000 + 11000 + 1000)
	wantOut := int64(300 + 150 + 500 + 200)
	if total.Requests != 4 || total.Input != wantInput || total.CacheRead != wantCache || total.Output != wantOut {
		t.Fatalf("totals: %+v", total)
	}
	if total.Total != wantInput+wantCache+wantOut {
		t.Fatalf("total mismatch: %d", total.Total)
	}

	sess, ok, _ := st.Session(ctx, "antigravity", parentID)
	if !ok || sess.Title != "Antigravity Token Usage" || sess.Workspace != "antigrav-tokens" || sess.Cwd != "/Users/alice/worktrees/token-usage/antigrav-tokens" {
		t.Fatalf("session: %+v", sess)
	}

	// Subagent events roll up into the parent session under AgentID = childID.
	byAgent, _ := st.GroupBy(ctx, "agent", store.Filter{Source: "antigravity", SessionID: parentID}, 0)
	if len(byAgent) != 2 {
		t.Fatalf("agents in parent session: %+v", byAgent)
	}
	agents, _ := st.Agents(ctx, "antigravity", parentID)
	sub, ok := agents[childID]
	if !ok || sub.AgentType != "research" || sub.Description != "Backend Reviewer" || sub.Model != "gemini-4-hydrogen-high" {
		t.Fatalf("subagent meta: %+v", sub)
	}

	// CHECKPOINT carried forward the preceding model.
	byModel, _ := st.GroupBy(ctx, "model", store.Filter{Source: "antigravity"}, 0)
	if len(byModel) != 2 || byModel[0].Key != "gemini-4-neon-high" || byModel[0].Totals.Requests != 3 {
		t.Fatalf("by model: %+v", byModel)
	}

	// Rewriting the file keeps step keys stable and does not double-count.
	p := filepath.Join(root, "brain", parentID, ".system_generated", "logs", "transcript.jsonl")
	if err := os.WriteFile(p, []byte(parentTranscript), 0o644); err != nil {
		t.Fatal(err)
	}
	os.Chtimes(p, time.Now().Add(time.Second), time.Now().Add(time.Second))
	if _, err := src.Scan(ctx, st, ws); err != nil {
		t.Fatal(err)
	}
	total, _ = st.Totals(ctx, store.Filter{Source: "antigravity"})
	if total.Requests != 4 {
		t.Fatalf("after rewrite: %+v", total)
	}
}

func TestFallbackTitleAndWindowsURI(t *testing.T) {
	if got := fileURIToPath("file:///C:/Users/alice/worktrees/repo/ws"); got != "C:/Users/alice/worktrees/repo/ws" {
		t.Fatalf("windows uri: got %q", got)
	}
	if got := fileURIToPath("file:///Users/alice/my%20repo"); got != "/Users/alice/my repo" {
		t.Fatalf("unescaped uri: got %q", got)
	}

	root := t.TempDir()
	id := "33333333-3333-3333-3333-333333333333"
	dir := filepath.Join(root, "brain", id, ".system_generated", "logs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "transcript.jsonl"), []byte(parentTranscript), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "idx.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ws, _ := workspace.NewForHome("/Users/alice", nil)
	src := &Source{Root: root, StateDB: filepath.Join(root, "missing.db")}
	if _, err := src.Scan(context.Background(), st, ws); err != nil {
		t.Fatal(err)
	}
	sess, ok, _ := st.Session(context.Background(), "antigravity", id)
	if !ok || sess.Title != "Add antigravity to token usage" {
		t.Fatalf("fallback title: %+v", sess)
	}
}

// Package antigravity scans Google Antigravity CLI transcripts under ~/.gemini/antigravity-cli/brain.
//
// Layout: <root>/brain/<conversation-id>/.system_generated/logs/transcript.jsonl.
// Conversation titles, workspace URIs, and parent links for sub-agents live in
// <root>/conversation_summaries.db when present.
package antigravity

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/kmccarp/token-usage/internal/model"
	"github.com/kmccarp/token-usage/internal/source"
	"github.com/kmccarp/token-usage/internal/store"
	"github.com/kmccarp/token-usage/internal/workspace"
)

// Source scans Antigravity CLI transcripts.
type Source struct {
	Root    string // ~/.gemini/antigravity-cli
	StateDB string // optional override for conversation_summaries.db
}

// Name implements source.Source.
func (s *Source) Name() string { return "antigravity" }

// Label implements source.Source.
func (s *Source) Label() string { return "Antigravity" }

type convMeta struct {
	Title     string
	Cwd       string
	AgentName string
	ParentID  string
}

type toolCall struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

type line struct {
	StepIndex       *int       `json:"step_index"`
	Source          string     `json:"source"`
	Type            string     `json:"type"`
	Status          string     `json:"status"`
	CreatedAt       string     `json:"created_at"`
	Model           string     `json:"model"`
	InputTokens     int64      `json:"input_tokens"`
	CacheReadTokens int64      `json:"cache_read_tokens"`
	OutputTokens    int64      `json:"output_tokens"`
	Content         string     `json:"content"`
	ToolCalls       []toolCall `json:"tool_calls"`
}

// Accepts reports whether the path is an Antigravity transcript this source reads.
func (s *Source) Accepts(p string) bool {
	return strings.HasSuffix(filepath.ToSlash(p), "/.system_generated/logs/transcript.jsonl")
}

// convIDFromPath extracts the conversation id from .../<id>/.system_generated/logs/transcript.jsonl.
func convIDFromPath(p string) string {
	parts := strings.Split(filepath.ToSlash(p), "/")
	if len(parts) >= 4 {
		return parts[len(parts)-4]
	}
	return strings.TrimSuffix(filepath.Base(p), ".jsonl")
}

// Scan implements source.Source.
func (s *Source) Scan(ctx context.Context, st *store.Store, ws *workspace.Mapper) (source.ScanResult, error) {
	start := time.Now()
	var res source.ScanResult
	brain := filepath.Join(s.Root, "brain")
	paths, err := source.WalkJSONL(brain, s.Accepts)
	if err != nil {
		return res, err
	}
	states, err := st.FileStates(s.Name())
	if err != nil {
		return res, err
	}
	metas := s.loadMetas()
	res.FilesSeen = len(paths)
	for _, p := range paths {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		prev, seen := states[p]
		size, mtime := fi.Size(), fi.ModTime().UnixMilli()
		if seen && prev.Size == size && prev.MTime == mtime {
			continue
		}
		offset := prev.Offset
		if !seen || size < prev.Offset {
			offset = 0
		}
		n, ev, err := s.scanFile(st, ws, p, prev, offset, metas)
		res.Lines += n
		res.Events += ev
		if err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("%s: %v", p, err))
			continue
		}
		res.FilesChanged++
	}
	res.Duration = time.Since(start)
	return res, nil
}

// Ingest indexes a chunk from another machine, where conversation_summaries.db is not read remotely.
func (s *Source) Ingest(st *store.Store, ws *workspace.Mapper, c source.Chunk) (lines, events int, err error) {
	return s.ingest(st, ws, c.Key, convIDFromPath(c.Path), c.Prev, c.Offset, c.LinesBefore, nil, c.Body, func() (int64, int64, error) { return c.Size, c.MTime, nil })
}

func (s *Source) scanFile(st *store.Store, ws *workspace.Mapper, p string, prev store.FileState, offset int64, metas map[string]convMeta) (lines, events int, err error) {
	f, err := os.Open(p)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return 0, 0, err
		}
	}
	return s.ingest(st, ws, p, convIDFromPath(p), prev, offset, countLinesBefore(p, offset), metas, f, func() (int64, int64, error) {
		fi, err := os.Stat(p)
		if err != nil {
			return 0, 0, err
		}
		return fi.Size(), fi.ModTime().UnixMilli(), nil
	})
}

type pendingSubagent struct {
	role     string
	typeName string
}

var (
	userReqRe   = regexp.MustCompile(`(?s)<USER_REQUEST>\s*(.*?)\s*</USER_REQUEST>`)
	subagentID  = regexp.MustCompile(`"conversationId"\s*:\s*"([^"]+)"`)
	sysContent  = regexp.MustCompile(`(?s)\bcontent=(.*)`)
	winDriveURI = regexp.MustCompile(`^/[A-Za-z]:(/|$)`)
)

func (s *Source) ingest(st *store.Store, ws *workspace.Mapper, key, convID string, prev store.FileState, offset int64, linesBefore int, metas map[string]convMeta, r io.Reader, stat func() (size, mtime int64, err error)) (lines, events int, err error) {
	src := s.Name()
	meta := metas[convID]
	rootID := rootSession(convID, metas)
	eventSession, eventAgent := convID, ""
	sess := model.Session{Source: src, ID: convID, Kind: "session"}
	if rootID != convID {
		eventSession, eventAgent = rootID, convID
		sess.Kind = "subagent"
		sess.ParentID = rootID
	}
	cwd := meta.Cwd
	if cwd == "" && rootID != convID {
		cwd = metas[rootID].Cwd
	}
	sess.Cwd = cwd
	sess.Workspace = ws.Name(cwd)
	sess.Title = meta.Title

	var haveDesc bool
	if eventAgent != "" {
		if existing, err := st.Agents(context.Background(), src, eventSession); err == nil {
			haveDesc = existing[convID].Description != ""
		}
	}
	b, err := st.Begin()
	if err != nil {
		return 0, 0, err
	}
	defer func() {
		if err != nil {
			b.Rollback()
		}
	}()
	agent := model.Agent{Source: src, SessionID: eventSession, ID: convID, AgentType: meta.AgentName}
	var (
		curModel string
		firstTS  int64
		lastTS   int64
		lineNo   = linesBefore
		pending  []pendingSubagent
	)
	handle := func(raw []byte) error {
		lines++
		lineNo++
		if !bytes.Contains(raw, []byte(`_tokens"`)) &&
			!bytes.Contains(raw, []byte(`"USER_INPUT"`)) &&
			!bytes.Contains(raw, []byte(`"SYSTEM_MESSAGE"`)) &&
			!bytes.Contains(raw, []byte(`"invoke_subagent"`)) &&
			!bytes.Contains(raw, []byte(`conversationId`)) {
			return nil
		}
		var l line
		if err := json.Unmarshal(raw, &l); err != nil {
			return nil
		}
		ts := source.ParseTS(l.CreatedAt)
		if ts > 0 {
			if firstTS == 0 || ts < firstTS {
				firstTS = ts
			}
			if ts > lastTS {
				lastTS = ts
			}
		}
		switch l.Type {
		case "USER_INPUT":
			if sess.Title == "" && l.Content != "" {
				sess.Title = firstLine(extractUserRequest(l.Content), 120)
			}
		case "SYSTEM_MESSAGE":
			if eventAgent != "" && !haveDesc && agent.Description == "" && l.Content != "" {
				if m := sysContent.FindStringSubmatch(l.Content); len(m) == 2 {
					agent.Description = firstLine(m[1], 120)
				}
			}
		case "GENERIC":
			if len(pending) > 0 && strings.Contains(l.Content, "Created the following subagent:") {
				if m := subagentID.FindStringSubmatch(l.Content); len(m) == 2 {
					p := pending[0]
					pending = pending[1:]
					sub := model.Agent{Source: src, SessionID: eventSession, ID: m[1], AgentType: p.typeName, Description: p.role}
					if err := b.Agent(sub); err != nil {
						return err
					}
				}
			}
		}
		for _, tc := range l.ToolCalls {
			if tc.Name != "invoke_subagent" {
				continue
			}
			var args struct {
				Role     string `json:"Role"`
				TypeName string `json:"TypeName"`
			}
			if json.Unmarshal(tc.Args, &args) == nil {
				pending = append(pending, pendingSubagent{
					role:     unquoteArg(args.Role),
					typeName: unquoteArg(args.TypeName),
				})
			}
		}
		if l.Model != "" {
			curModel = l.Model
		}
		if l.InputTokens == 0 && l.CacheReadTokens == 0 && l.OutputTokens == 0 {
			return nil
		}
		evKey := fmt.Sprintf("%s:line:%d", convID, lineNo)
		if l.StepIndex != nil {
			evKey = fmt.Sprintf("%s:%d", convID, *l.StepIndex)
		}
		e := model.Event{
			Source: src, Key: evKey, SessionID: eventSession, AgentID: eventAgent,
			TS: ts, Model: curModel, Cwd: cwd, Workspace: sess.Workspace,
			Input: l.InputTokens, CacheRead: l.CacheReadTokens, Output: l.OutputTokens,
		}
		if curModel != "" && agent.Model == "" {
			agent.Model = curModel
		}
		events++
		return b.Event(e)
	}
	newOffset, _, err := source.ReadLines(r, offset, handle)
	if err != nil {
		return lines, events, err
	}
	sess.StartedAt = firstTS
	sess.LastAt = lastTS
	if eventAgent != "" {
		if err = b.Agent(agent); err != nil {
			return
		}
	}
	if err = b.Session(sess); err != nil {
		return
	}
	size, mtime, statErr := stat()
	if statErr != nil {
		err = statErr
		return
	}
	fs := store.FileState{Path: key, Source: src, Size: size, MTime: mtime, Offset: newOffset, SessionID: eventSession, AgentID: eventAgent}
	if err = b.File(fs); err != nil {
		return
	}
	err = b.Commit()
	return
}

func rootSession(id string, metas map[string]convMeta) string {
	cur := id
	seen := map[string]bool{id: true}
	for i := 0; i < 16; i++ {
		parent := metas[cur].ParentID
		if parent == "" || seen[parent] {
			return cur
		}
		seen[parent] = true
		cur = parent
	}
	return cur
}

func (s *Source) loadMetas() map[string]convMeta {
	out := map[string]convMeta{}
	path := s.StateDB
	if path == "" {
		path = filepath.Join(s.Root, "conversation_summaries.db")
	}
	if _, err := os.Stat(path); err != nil {
		return out
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(2000)")
	if err != nil {
		return out
	}
	defer db.Close()
	if rows, err := db.Query("SELECT conversation_id, title, workspace_uris, agent_name, parent_conversation_id FROM conversation_summaries"); err == nil {
		for rows.Next() {
			var id, title, uris, agentName, parentID string
			if rows.Scan(&id, &title, &uris, &agentName, &parentID) == nil {
				out[id] = convMeta{
					Title:     strings.TrimSpace(title),
					Cwd:       firstWorkspacePath(uris),
					AgentName: strings.TrimSpace(agentName),
					ParentID:  strings.TrimSpace(parentID),
				}
			}
		}
		rows.Close()
	}
	if rows, err := db.Query("SELECT conversation_id, parent_id FROM conversation_parents"); err == nil {
		for rows.Next() {
			var child, parent string
			if rows.Scan(&child, &parent) == nil && parent != "" {
				m := out[child]
				if m.ParentID == "" {
					m.ParentID = parent
					out[child] = m
				}
			}
		}
		rows.Close()
	}
	return out
}

func firstWorkspacePath(raw string) string {
	var uris []string
	if err := json.Unmarshal([]byte(raw), &uris); err != nil || len(uris) == 0 {
		return ""
	}
	for _, u := range uris {
		if p := fileURIToPath(u); p != "" {
			return p
		}
	}
	return ""
}

func fileURIToPath(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.HasPrefix(raw, "file://") {
		return workspace.Slash(raw)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	p := u.Path
	if unescaped, err := url.PathUnescape(p); err == nil {
		p = unescaped
	}
	if winDriveURI.MatchString(p) {
		p = p[1:]
	}
	return workspace.Slash(p)
}

func extractUserRequest(content string) string {
	if m := userReqRe.FindStringSubmatch(content); len(m) == 2 {
		return m[1]
	}
	return content
}

// Antigravity's compact transcript.jsonl double-encodes string tool args as JSON strings.
func unquoteArg(s string) string {
	s = strings.TrimSpace(s)
	var unq string
	if len(s) >= 2 && s[0] == '"' && json.Unmarshal([]byte(s), &unq) == nil {
		return strings.TrimSpace(unq)
	}
	return s
}

func firstLine(s string, n int) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > n {
		s = s[:n] + "…"
	}
	return s
}

func countLinesBefore(p string, offset int64) int {
	if offset <= 0 {
		return 0
	}
	f, err := os.Open(p)
	if err != nil {
		return 0
	}
	defer f.Close()
	buf := make([]byte, 1<<20)
	var n int
	var read int64
	for read < offset {
		want := int64(len(buf))
		if offset-read < want {
			want = offset - read
		}
		k, err := f.Read(buf[:want])
		if k > 0 {
			n += bytes.Count(buf[:k], []byte{'\n'})
			read += int64(k)
		}
		if err != nil {
			break
		}
	}
	return n
}

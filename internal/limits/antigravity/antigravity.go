// Package antigravity fetches Antigravity quota limits via `agy usage --json`,
// falling back to the last stored snapshot when a live call fails.
package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/kmccarp/token-usage/internal/limits"
	"github.com/kmccarp/token-usage/internal/model"
	"github.com/kmccarp/token-usage/internal/store"
)

// Provider polls `agy usage --json` and falls back to the store.
type Provider struct {
	Store          *store.Store
	AntigravityDir string        // ~/.gemini/antigravity-cli
	Bin            string        // optional override for the agy binary
	NoLive         bool          // true under -no-limits
	Every          time.Duration // poll interval
	Run            func(ctx context.Context, bin string) ([]byte, error)

	mu sync.Mutex
}

// Source implements limits.Provider.
func (p *Provider) Source() string { return "antigravity" }

// Interval implements limits.Provider.
func (p *Provider) Interval() time.Duration {
	if p.Every == 0 {
		return 2 * time.Minute
	}
	return p.Every
}

// Fetch implements limits.Provider.
func (p *Provider) Fetch(ctx context.Context) (model.Limits, error) {
	if p.NoLive {
		l, err := p.fromStore()
		if err != nil && !p.hasLocalData() {
			return l, limits.ErrAbsent
		}
		return l, err
	}
	bin := p.findBin()
	if bin == "" {
		if l, err := p.fromStore(); err == nil {
			l.Notes = append(l.Notes, "agy binary not found; showing the last saved snapshot")
			return l, nil
		}
		if !p.hasLocalData() {
			return model.Limits{Source: p.Source()}, limits.ErrAbsent
		}
		return model.Limits{Source: p.Source()}, errors.New("agy binary not found in PATH")
	}
	l, liveErr := p.fromLive(ctx, bin)
	if liveErr == nil {
		return l, nil
	}
	if snap, err := p.fromStore(); err == nil {
		snap.Notes = append(snap.Notes, "live usage unavailable ("+liveErr.Error()+"); showing the last saved snapshot")
		return snap, nil
	}
	return l, liveErr
}

func (p *Provider) fromLive(ctx context.Context, bin string) (model.Limits, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	l := model.Limits{Source: p.Source(), FetchedAt: time.Now()}
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	run := p.Run
	if run == nil {
		run = runCLI
	}
	body, err := run(rctx, bin)
	if err != nil {
		return l, err
	}
	parsed, err := parse(body)
	if err != nil {
		return l, err
	}
	l.Windows = parsed.windows
	l.Notes = parsed.notes
	l.Raw = json.RawMessage(body)
	return l, nil
}

func runCLI(ctx context.Context, bin string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, "usage", "--json")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg != "" {
			return nil, fmt.Errorf("agy usage failed: %s", truncate(msg, 200))
		}
		return nil, fmt.Errorf("agy usage failed: %w", err)
	}
	return bytes.TrimSpace(stdout.Bytes()), nil
}

func (p *Provider) findBin() string {
	if p.Bin != "" {
		if _, err := os.Stat(p.Bin); err == nil {
			return p.Bin
		}
		if found, err := exec.LookPath(p.Bin); err == nil {
			return found
		}
		return ""
	}
	if p.Run != nil {
		return "agy"
	}
	if found, err := exec.LookPath("agy"); err == nil {
		return found
	}
	home, _ := os.UserHomeDir()
	var candidates []string
	if runtime.GOOS == "windows" {
		if la := os.Getenv("LOCALAPPDATA"); la != "" {
			candidates = append(candidates, filepath.Join(la, "Programs", "antigravity", "agy.exe"))
		}
		if home != "" {
			candidates = append(candidates,
				filepath.Join(home, ".local", "bin", "agy.exe"),
				filepath.Join(home, ".gemini", "antigravity-cli", "bin", "agy.exe"),
			)
		}
	} else {
		candidates = append(candidates, "/opt/homebrew/bin/agy", "/usr/local/bin/agy")
		if home != "" {
			candidates = append(candidates,
				filepath.Join(home, ".local", "bin", "agy"),
				filepath.Join(home, ".gemini", "antigravity-cli", "bin", "agy"),
				filepath.Join(home, ".antigravity", "bin", "agy"),
			)
		}
	}
	for _, c := range candidates {
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return c
		}
	}
	return ""
}

func (p *Provider) hasLocalData() bool {
	if p.AntigravityDir != "" {
		if entries, err := os.ReadDir(filepath.Join(p.AntigravityDir, "brain")); err == nil && len(entries) > 0 {
			return true
		}
	}
	if p.Store != nil {
		if st, err := p.Store.Stats(context.Background()); err == nil && st.BySource[p.Source()] > 0 {
			return true
		}
	}
	return false
}

func (p *Provider) fromStore() (model.Limits, error) {
	l := model.Limits{Source: p.Source(), FetchedAt: time.Now()}
	if p.Store == nil {
		return l, errors.New("no store configured")
	}
	snap, err := p.Store.LatestLimitSnapshot(p.Source())
	if err != nil {
		return l, err
	}
	if snap.Raw == "" {
		return l, errors.New("no Antigravity rate-limit snapshot saved yet")
	}
	parsed, err := parse([]byte(snap.Raw))
	if err != nil {
		return l, err
	}
	l.FetchedAt = time.UnixMilli(snap.TS)
	l.Windows = parsed.windows
	l.Notes = parsed.notes
	l.Raw = json.RawMessage(snap.Raw)
	return l, nil
}

type cliOutput struct {
	Status   string `json:"status"`
	Response string `json:"response"`
	Command  *struct {
		Name string `json:"name"`
		Data *struct {
			Description string  `json:"description"`
			Groups      []group `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

type group struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Buckets     []bucket `json:"buckets"`
}

type bucket struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	Window            string   `json:"window"`
	RemainingFraction *float64 `json:"remaining_fraction"`
	ResetTime         string   `json:"reset_time"`
}

type parsed struct {
	windows []model.Window
	notes   []string
}

func parse(body []byte) (parsed, error) {
	var out parsed
	var co cliOutput
	if err := json.Unmarshal(body, &co); err != nil {
		return out, fmt.Errorf("decode agy usage: %w", err)
	}
	if co.Status != "" && co.Status != "SUCCESS" {
		return out, fmt.Errorf("agy usage returned status %s: %s", co.Status, truncate(co.Response, 200))
	}
	if co.Command == nil || co.Command.Data == nil {
		if s := strings.TrimSpace(co.Response); s != "" {
			out.notes = append(out.notes, truncate(s, 200))
			return out, nil
		}
		return out, fmt.Errorf("agy usage had no command data: %s", truncate(string(body), 200))
	}
	groups := co.Command.Data.Groups
	if len(groups) == 0 {
		msg := strings.TrimSpace(co.Response)
		if msg == "" {
			msg = strings.TrimSpace(co.Command.Data.Description)
		}
		if msg != "" {
			out.notes = append(out.notes, truncate(msg, 240))
		}
		return out, nil
	}
	for _, g := range groups {
		scope := scopeLabel(g.Name)
		isPrimary := strings.Contains(strings.ToLower(g.Name), "gemini")
		var wins []model.Window
		touched := false
		for _, b := range g.Buckets {
			if b.RemainingFraction == nil {
				continue
			}
			util := clampPct((1.0 - *b.RemainingFraction) * 100.0)
			var resets time.Time
			if b.ResetTime != "" {
				if t, err := time.Parse(time.RFC3339Nano, b.ResetTime); err == nil {
					resets = t
				}
			}
			if util > 0 || !resets.IsZero() {
				touched = true
			}
			w := model.Window{
				Key:           b.ID,
				Label:         windowLabel(b.Window, b.Name),
				Scope:         scope,
				Utilization:   util,
				ResetsAt:      resets,
				WindowMinutes: windowMinutes(b.Window),
			}
			if w.Key == "" {
				w.Key = strings.ToLower(strings.ReplaceAll(scope, " ", "_")) + "-" + b.Window
			}
			wins = append(wins, w)
		}
		sortGroupWindows(wins)
		if !isPrimary && !touched && len(wins) > 0 {
			out.notes = append(out.notes, fmt.Sprintf("%s: 0%% used (5-hour and weekly untouched)", scope))
			continue
		}
		out.windows = append(out.windows, wins...)
	}
	return out, nil
}

func scopeLabel(name string) string {
	low := strings.ToLower(name)
	switch {
	case strings.Contains(low, "gemini"):
		return "Gemini"
	case strings.Contains(low, "claude") && strings.Contains(low, "gpt"):
		return "Claude & GPT"
	default:
		s := strings.TrimSpace(name)
		s = strings.TrimSuffix(s, " Models")
		s = strings.TrimSuffix(s, " models")
		return s
	}
}

func windowLabel(win, fallback string) string {
	switch strings.ToLower(win) {
	case "5h", "five_hour":
		return "5-hour"
	case "weekly", "7d", "seven_day":
		return "Weekly"
	default:
		if fallback != "" {
			return fallback
		}
		return win
	}
}

func windowMinutes(win string) int {
	switch strings.ToLower(win) {
	case "5h", "five_hour":
		return 300
	case "weekly", "7d", "seven_day":
		return 7 * 24 * 60
	default:
		return 0
	}
}

func sortGroupWindows(ws []model.Window) {
	rank := func(w model.Window) int {
		switch w.WindowMinutes {
		case 300:
			return 0
		case 7 * 24 * 60:
			return 1
		default:
			return 2
		}
	}
	for i := 1; i < len(ws); i++ {
		for j := i; j > 0 && rank(ws[j]) < rank(ws[j-1]); j-- {
			ws[j], ws[j-1] = ws[j-1], ws[j]
		}
	}
}

func clampPct(v float64) float64 {
	if v < 0.001 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return math.Round(v*10) / 10
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

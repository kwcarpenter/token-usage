package server

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/kmccarp/token-usage/internal/model"
	"github.com/kmccarp/token-usage/internal/store"
)

func TestDirectoriesOfAWindowsServer(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	b, err := st.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i, cwd := range []string{"C:/Users/alice/a", "C:/Users/alice/b", "D:/x"} {
		if err := b.Event(model.Event{Source: "claude", Key: string(rune('a' + i)), SessionID: "s", TS: 1, Cwd: cwd}); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Commit(); err != nil {
		t.Fatal(err)
	}
	s := &Server{Store: st}
	for dir, want := range map[string][]string{"/": {"C:", "D:"}, "C:": {"C:/Users"}, "C:/Users/alice": {"C:/Users/alice/a", "C:/Users/alice/b"}} {
		got, err := s.directoryBreakdown(ctx, store.Filter{Dir: dir})
		if err != nil {
			t.Fatal(err)
		}
		keys := map[string]bool{}
		for _, g := range got {
			keys[g.Key] = true
		}
		if len(keys) != len(want) {
			t.Errorf("under %q: %v, want %v", dir, keys, want)
		}
		for _, k := range want {
			if !keys[k] {
				t.Errorf("under %q: %v has no %q", dir, keys, k)
			}
		}
	}
}

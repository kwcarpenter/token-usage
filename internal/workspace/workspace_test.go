package workspace

import "testing"

func TestNameOfAWindowsDirectory(t *testing.T) {
	m, err := NewForHome(`C:\Users\alice`, nil)
	if err != nil {
		t.Fatal(err)
	}
	for cwd, want := range map[string]string{
		`C:\Users\alice\worktrees\repo\ws1`:     "ws1",
		`C:\Users\alice\worktrees\repo\ws1\sub`: "ws1",
		`c:\Users\alice\worktrees\repo\ws1`:     "ws1",
		`C:/Users/alice/worktrees/repo/ws1`:     "ws1",
		`C:\Users\alice\dev\git\repo`:           "repo",
		`C:\Users\alice`:                        "~",
		`D:\data\big\deep\er`:                   "D:/data/big",
		``:                                      "(unknown)",
	} {
		if got := m.Name(cwd); got != want {
			t.Errorf("%q is %q, want %q", cwd, got, want)
		}
	}
}

func TestNameOfAUnixDirectory(t *testing.T) {
	m, err := NewForHome("/Users/alice", nil)
	if err != nil {
		t.Fatal(err)
	}
	for cwd, want := range map[string]string{
		"/Users/alice/worktrees/repo/ws1/": "ws1",
		"/opt/a/b/c":                       "/opt/a/b",
		`/Users/alice/odd\name`:            `~/odd\name`,
	} {
		if got := m.Name(cwd); got != want {
			t.Errorf("%q is %q, want %q", cwd, got, want)
		}
	}
}

package main

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/c-bata/go-prompt"
	"github.com/mattn/go-runewidth"

	"github.com/yeqown/memcached"
)

func newHistoryREPL(t *testing.T) *replCommander {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	cm, err := newContextManager()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cm.historyManager.close() })
	r, err := newREPLCommander(cm, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	r.windowSize = func() (int, int) { return 80, 24 }
	return r
}

func replOutput(t *testing.T, r *replCommander, line string) string {
	t.Helper()
	out, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	stdout := os.Stdout
	os.Stdout = out
	defer func() { os.Stdout = stdout }()
	r.commandExecutor(line)
	data, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestREPLHistory(t *testing.T) {
	r := newHistoryREPL(t)
	ts := time.Date(2026, 1, 1, 12, 0, 0, 0, time.Local).Unix()
	_, err := fmt.Fprintf(r.cm.historyManager.file, "%d get first\n%d set foo bar\n%d get next\n%d get last\n", ts-1, ts, ts+1, ts+1)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		line, want, exclude string
	}{
		{"history -k get -n 1", "get  last", "get  next"},
		{"history foo", "set  foo bar", "get "},
		{"history get first", "get  first", "get  last"},
		{`history --keyword "foo bar"`, "set  foo bar", "get "},
		{`history --since "2026-01-01 12:00:00" --until '2026-01-01 12:00:00'`, "set  foo bar", "get "},
		{"history --keyword missing", "No history found.", "get "},
		{"history -n bad", "failed", "get "},
		{"history -p 0", "failed", "get "},
		{"history -p 999", "failed", "get "},
		{`history -k "unfinished`, "failed", "get "},
		{"history", "get  first", "failed"},
		{"history --help", "--limit", "failed"},
		{"help", "history", "failed"},
	} {
		out := replOutput(t, r, tc.line)
		if !strings.Contains(out, tc.want) || strings.Contains(out, tc.exclude) {
			t.Errorf("%q: expected %q without %q, got %q", tc.line, tc.want, tc.exclude, out)
		}
	}

	buf := prompt.NewBuffer()
	buf.InsertText("hist", false, true)
	if got := r.commandCompleter(*buf.Document()); len(got) != 1 || got[0].Text != "history" {
		t.Errorf("unexpected completions: %v", got)
	}
}

func TestREPLHistoryFitsTerminal(t *testing.T) {
	r := newHistoryREPL(t)
	r.windowSize = func() (int, int) { return 21, 6 }
	file := r.cm.historyManager.file
	if _, err := fmt.Fprintf(file, "1 get oldest\n2 get first\n3 get unrelated\n4 set first %s\n5 get first:二\n6 get first:三\n",
		strings.Repeat("宽", 30000)); err != nil {
		t.Fatal(err)
	}
	out := replOutput(t, r, "history first -n 99")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 4 || !strings.Contains(lines[0], "first:三") || !strings.Contains(lines[1], "first:二") ||
		!strings.Contains(lines[2], "…") || !strings.Contains(lines[3], "-p 2") {
		t.Fatalf("unexpected first page: %.200q", out)
	}
	for _, line := range lines {
		if runewidth.StringWidth(line) >= 21 {
			t.Fatalf("line would wrap: %.100q", line)
		}
	}
	out = replOutput(t, r, "history first -p 2")
	if !strings.HasPrefix(out, "get  first\n") || strings.Contains(out, "unrelated") {
		t.Fatalf("unexpected second page: %.200q", out)
	}
	r.windowSize = func() (int, int) { return 80, 24 }
	if got := replOutput(t, r, "history"); !strings.Contains(got, "oldest") {
		t.Fatal("expected all entries after enlarging the terminal")
	}
}

func TestREPLHistorySuggestions(t *testing.T) {
	r := newHistoryREPL(t)
	file := r.cm.historyManager.file
	// Include repeated keys, out-of-order and equal timestamps, and unrelated commands.
	if _, err := fmt.Fprint(file, "1 get abc0\n2 get abc1\n3 get abc2\n4 get abc3\n5 get abc4\n"+
		"9 get abc0\n8 get abc5\n9 get abc6\n10 set abc7 private\n11 get xyz\n12 gets abc8 abc9\n"); err != nil {
		t.Fatal(err)
	}
	check := func(line string, want ...string) {
		t.Helper()
		buf := prompt.NewBuffer()
		buf.InsertText(line, false, true)
		var got []string
		for _, s := range r.commandCompleter(*buf.Document()) {
			if strings.Contains(s.Description, "private") {
				t.Fatal("set value leaked into a suggestion")
			}
			got = append(got, s.Text)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%q: got %q, want %q", line, got, want)
		}
	}
	check("get abc", "abc6", "abc0", "abc5", "abc4", "abc3")
	check("get ", "xyz", "abc6", "abc0", "abc5", "abc4")
	check("get abc0", "abc0")
	check("get bc")
	check("get x", "xyz")
	check("get absent")
	check("set abc", "abc7")
	check("set abc7 pr")
	check("gets other abc", "abc9", "abc8")
	check("delete abc")
	r.windowSize = func() (int, int) { return 40, 4 }
	check("get abc", "abc6", "abc0")
	if _, err := fmt.Fprint(file, "13 get abc5\n"); err != nil {
		t.Fatal(err)
	}
	check("get abc", "abc5", "abc6")
	r.commandExecutor("history disable")
	check("get abc")
	r.commandExecutor("history enable")
	check("get abc", "abc5", "abc6")
	r.cm.currentClient = historyClient{}
	r.commandExecutor("set abc12 new-value")
	check("set abc", "abc12", "abc7")
	r.commandExecutor("history enable -m 1")
	check("set abc", "abc12")
	check("get abc")
}

type historyClient struct{ memcached.Client }

func (historyClient) MetaGet(_ context.Context, key []byte, _ ...memcached.MetaGetOption) (*memcached.MetaItem, error) {
	switch string(key) {
	case "hit":
		return &memcached.MetaItem{Key: key, Value: []byte("cached value")}, nil
	case "timeout":
		return nil, context.DeadlineExceeded
	default:
		return nil, fmt.Errorf("request failed: %w", memcached.ErrNotFound)
	}
}

func (historyClient) Set(context.Context, string, []byte, uint32, time.Duration) error {
	return nil
}

func (historyClient) Delete(context.Context, string) error {
	return memcached.ErrNotFound
}

func TestREPLNotFound(t *testing.T) {
	r := newHistoryREPL(t)
	r.cm.currentClient = historyClient{}
	for _, line := range []string{"get 123", "delete 123"} {
		if got := replOutput(t, r, line); got != "[NOT FOUND]\n" {
			t.Errorf("%q: got %q", line, got)
		}
	}
	if got := replOutput(t, r, "get timeout"); !strings.Contains(got, "context deadline exceeded") || strings.Contains(got, "[NOT FOUND]") {
		t.Errorf("unexpected timeout output: %q", got)
	}
	got := replOutput(t, r, "gets 123 hit")
	if !strings.Contains(got, "123 [NOT FOUND]\n") || !strings.Contains(got, "cached value") || strings.Contains(got, "request failed") {
		t.Errorf("unexpected mixed gets output: %q", got)
	}
}

func TestREPLHistoryRecording(t *testing.T) {
	r := newHistoryREPL(t)
	r.cm.addTemporaryContext("localhost:11211", "rendezvous")
	r.cm.currentClient = historyClient{}

	r.commandExecutor("set first value 30")
	r.commandExecutor("delete missing")
	r.commandExecutor("set invalid")
	r.commandExecutor("history disable")
	r.commandExecutor("set skipped value")
	if got := replOutput(t, r, "history"); !strings.Contains(got, "not available") {
		t.Fatalf("history while disabled: %q", got)
	}
	r.commandExecutor("history enable -m 42")
	r.commandExecutor("set second value")
	if got := replOutput(t, r, "history"); !strings.Contains(got, "second value") {
		t.Fatalf("history after re-enabling: %q", got)
	}

	cm, err := newContextManager()
	if err != nil {
		t.Fatal(err)
	}
	defer cm.historyManager.close()
	if !cm.historyEnabled || cm.historyMaxLines != 42 || cm.current != "" || len(cm.contexts) != 0 {
		t.Fatalf("unexpected saved settings: %+v", cm)
	}
	got := cm.getHistoryManager().search("", "", "", 0)
	if len(got) != 2 {
		t.Fatalf("expected only two successful sets, got %+v", got)
	}
	for _, args := range []string{"first value 30", "second value"} {
		if got := cm.getHistoryManager().search(args, "", "", 0); len(got) != 1 || got[0].Command != "set" {
			t.Errorf("missing set %q in history: %+v", args, got)
		}
	}
}

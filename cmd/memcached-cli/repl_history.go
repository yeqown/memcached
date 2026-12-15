package main

import (
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/c-bata/go-prompt"
	"github.com/google/shlex"
	"github.com/mattn/go-runewidth"
	"github.com/spf13/pflag"
	"golang.org/x/term"
)

func terminalSize() (cols, rows int) {
	cols, rows, err := term.GetSize(int(os.Stdout.Fd()))
	if err != nil || cols < 1 || rows < 1 {
		return 80, 24
	}
	return cols, rows
}

func (r *replCommander) suggestionLimit() int {
	_, rows := r.windowSize()
	return min(5, max(1, rows-2))
}

func (r *replCommander) handleHistory(line string) error {
	args, err := shlex.Split(line)
	if err != nil {
		return err
	}
	args = args[1:]
	flags := pflag.NewFlagSet("history", pflag.ContinueOnError)
	flags.SetOutput(io.Discard)
	if len(args) > 0 && (args[0] == "enable" || args[0] == "disable") {
		enabled := args[0] == "enable"
		maxLines := r.cm.historyMaxLines
		if enabled {
			flags.IntVarP(&maxLines, "max-lines", "m", 10000, "history size")
		}
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 || maxLines < 0 {
			return fmt.Errorf("usage: history enable [-m lines] | history disable")
		}
		if err := r.cm.configureHistory(enabled, maxLines); err != nil {
			return err
		}
		if enabled {
			fmt.Println("History enabled!")
		} else {
			fmt.Println("History disabled!")
		}
		return nil
	}

	keyword := flags.StringP("keyword", "k", "", "search text")
	page := flags.IntP("page", "p", 1, "page number")
	limit := flags.IntP("limit", "n", 0, "rows per page")
	since := flags.String("since", "", "start time")
	until := flags.String("until", "", "end time")
	help := flags.BoolP("help", "h", false, "show help")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *help {
		fmt.Println("history [text | -k keyword] [-p page] [-n rows]")
		fmt.Println("  --page, --limit     Page number and rows per page (fits the window)")
		fmt.Println("  --since, --until    Local time in quotes, e.g. \"2026-01-01 12:00:00\"")
		fmt.Println("history enable [-m lines] | history disable")
		fmt.Println("Type a command and key prefix, e.g. get user: then Tab to select a key.")
		return nil
	}
	if *page < 1 || *limit < 0 {
		return fmt.Errorf("page must be positive and limit cannot be negative")
	}
	if flags.NArg() > 0 {
		if flags.Changed("keyword") {
			return fmt.Errorf("use either history <text> or history -k <text>")
		}
		*keyword = strings.Join(flags.Args(), " ")
	}
	history := r.cm.getHistoryManager()
	if history == nil {
		fmt.Println("History is not available.")
		return nil
	}
	results := history.search(*keyword, *since, *until, 0)
	return r.showHistoryPage(results, *page, *limit)
}

func (r *replCommander) showHistoryPage(results []kvCommandHistory, page, limit int) error {
	cols, rows := r.windowSize()
	// Leave room for the command, navigation hint and next prompt. Avoid
	// writing the last column, which can wrap even a single record.
	width := max(1, cols-1)
	printLine := func(text string) {
		fmt.Println(runewidth.Truncate(text, width, "…"))
	}
	if len(results) == 0 {
		printLine("No history found.")
		return nil
	}
	size := max(1, rows-3)
	if limit > 0 {
		size = min(size, limit)
	}
	pages := 1 + (len(results)-1)/size
	if page > pages {
		return fmt.Errorf("only %d page(s) of history", pages)
	}
	start := (page - 1) * size
	for _, h := range results[start:min(start+size, len(results))] {
		line := h.Command + "  " + h.Args
		if cols >= 48 {
			line = time.Unix(h.Timestamp, 0).Format(historyTimeFormat) + "  " + line
		}
		printLine(strings.Map(func(c rune) rune {
			if unicode.IsControl(c) {
				return ' '
			}
			return c
		}, line))
	}
	if pages > 1 && rows >= 4 {
		hint := fmt.Sprintf("%d/%d", page, pages)
		if page < pages {
			hint += fmt.Sprintf("  next: -p %d", page+1)
		}
		printLine(hint)
	}
	return nil
}

type historyKey struct {
	command, key string
	timestamp    int64
}

type historyKeyIndex struct {
	offset  int64
	entries []historyKey
}

// Only read newly appended records as the user types. Keep keys, never set values.
func (hm *kvCommandHistoryManager) refreshKeys() error {
	info, err := hm.file.Stat()
	if err != nil {
		return err
	}
	idx := &hm.keys
	if info.Size() < idx.offset {
		*idx = historyKeyIndex{}
	}
	if info.Size() == idx.offset {
		return nil
	}
	previous := len(idx.entries)
	ordered := true
	err = hm.scanHistory(idx.offset, info.Size(), func(h kvCommandHistory) {
		if n := len(idx.entries); n > 0 && h.Timestamp < idx.entries[n-1].timestamp {
			ordered = false
		}
		for key := range strings.FieldsSeq(h.Args) {
			if strings.IndexFunc(key, unicode.IsControl) < 0 {
				idx.entries = append(idx.entries, historyKey{strings.Clone(h.Command), strings.Clone(key), h.Timestamp})
			}
			if h.Command != "gets" {
				break
			}
		}
	})
	if err != nil {
		idx.entries = idx.entries[:previous]
		return err
	}
	idx.offset = info.Size()
	if !ordered {
		sort.SliceStable(idx.entries, func(i, j int) bool {
			return idx.entries[i].timestamp < idx.entries[j].timestamp
		})
	}
	if hm.maxSize > 0 && len(idx.entries) > hm.maxSize {
		drop := len(idx.entries) - hm.maxSize
		clear(idx.entries[:drop])
		idx.entries = idx.entries[drop:]
		if drop > hm.maxSize {
			idx.entries = slices.Clone(idx.entries)
		}
	}
	return nil
}

func (r *replCommander) historySuggestions(before string) []prompt.Suggest {
	cmd, rest, _ := strings.Cut(before, " ")
	prefix := strings.TrimLeft(rest, " ")
	switch cmd {
	case "get", "set", "delete", "incr", "decr", "touch":
		if strings.Contains(prefix, " ") {
			return nil
		}
	case "gets":
		prefix = rest[strings.LastIndexByte(rest, ' ')+1:]
	default:
		return nil
	}
	hm := r.cm.getHistoryManager()
	if hm == nil || hm.refreshKeys() != nil {
		return nil
	}
	limit := r.suggestionLimit()
	seen := make(map[string]bool, limit)
	var suggestions []prompt.Suggest
	for i := len(hm.keys.entries) - 1; i >= 0; i-- {
		entry := hm.keys.entries[i]
		if entry.command != cmd || !strings.HasPrefix(entry.key, prefix) || seen[entry.key] {
			continue
		}
		seen[entry.key] = true
		suggestions = append(suggestions, prompt.Suggest{
			Text: entry.key, Description: time.Unix(entry.timestamp, 0).Format(historyTimeFormat),
		})
		if len(suggestions) == limit {
			break
		}
	}
	return suggestions
}

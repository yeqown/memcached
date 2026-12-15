package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

type kvCommandHistory struct {
	Timestamp int64
	Command   string
	Args      string
}

type kvCommandHistoryManager struct {
	path     string
	maxSize  int
	disabled bool
	file     *os.File // 保持文件句柄打开
	keys     historyKeyIndex
}

func newHistoryManager(enabled bool, maxLines int) (*kvCommandHistoryManager, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}

	path := filepath.Join(home, ".memcached-cli", ".history")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}

	// 以追加模式打开文件
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}

	hm := &kvCommandHistoryManager{
		path:     path,
		maxSize:  maxLines,
		disabled: !enabled,
		file:     file,
	}

	return hm, nil
}

func (hm *kvCommandHistoryManager) close() error {
	if hm == nil || hm.file == nil {
		return nil
	}

	return hm.file.Close()
}

func (hm *kvCommandHistoryManager) addRecord(cmd string, args []string) error {
	if hm == nil || hm.disabled || hm.file == nil {
		fmt.Println("History is not available.")
		return nil
	}

	history := kvCommandHistory{
		Timestamp: time.Now().Unix(),
		Command:   cmd,
		Args:      strings.Join(args, " "),
	}

	line := fmt.Sprintf("%d %s %s\n", history.Timestamp, history.Command, history.Args)
	_, err := hm.file.WriteString(line)
	if err != nil {
		return err
	}

	return hm.file.Sync()
}

// scanHistory reads a snapshot without moving the file offset used by other readers.
// A set value can exceed bufio.Scanner's default token size.
func (hm *kvCommandHistoryManager) scanHistory(start, end int64, visit func(kvCommandHistory)) error {
	reader := bufio.NewReader(io.NewSectionReader(hm.file, start, end-start))
	for {
		line, err := reader.ReadString('\n')
		if err != nil && err != io.EOF {
			return err
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			if ts, parseErr := strconv.ParseInt(fields[0], 10, 64); parseErr == nil {
				visit(kvCommandHistory{Timestamp: ts, Command: fields[1], Args: strings.Join(fields[2:], " ")})
			}
		}
		if err == io.EOF {
			return nil
		}
	}
}

func (hm *kvCommandHistoryManager) search(keyword, since, until string, limit int) []kvCommandHistory {
	if hm == nil || hm.disabled || hm.file == nil {
		fmt.Println("History is not available.")
		return []kvCommandHistory{}
	}

	now := time.Now()

	// 解析时间范围
	var startTime, endTime int64 = 0, now.Unix()
	if since != "" {
		if t, err := time.ParseInLocation(historyTimeFormat, since, time.Local); err == nil {
			startTime = t.Unix()
		}
	}
	if until != "" {
		if t, err := time.ParseInLocation(historyTimeFormat, until, time.Local); err == nil {
			endTime = t.Unix()
		}
	}

	info, err := hm.file.Stat()
	if err != nil {
		return nil
	}

	var results []kvCommandHistory
	err = hm.scanHistory(0, info.Size(), func(h kvCommandHistory) {
		if (since != "" && h.Timestamp < startTime) || (until != "" && h.Timestamp > endTime) {
			return
		}
		if keyword == "" || strings.Contains(h.Command+" "+h.Args, keyword) {
			results = append(results, h)
		}
	})
	if err != nil {
		logger.Warnf("failed to read history: %v", err)
		return nil
	}

	// Timestamps only have second precision. Keep later writes first for ties.
	slices.Reverse(results)
	sort.SliceStable(results, func(i, j int) bool {
		return results[i].Timestamp > results[j].Timestamp
	})

	// 限制返回条数
	if limit > 0 && len(results) > limit {
		results = results[:limit]
	}

	return results
}

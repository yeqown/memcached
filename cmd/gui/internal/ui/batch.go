package ui

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	f "github.com/wailsapp/wails/v3/pkg/fluidui"
	mc "github.com/yeqown/memcached"

	"memcached-gui/service"
)

// Blank lines separate keys. Never trim the keys themselves or split on
// punctuation, as those bytes can be significant to memcached.
func queryKeys(text string) []string {
	return strings.FieldsFunc(text, func(r rune) bool { return r == '\r' || r == '\n' })
}

func (a *state) lookupBatch(keys []string) {
	s := a.session
	requests, err := s.PlanBatch(keys, "gets", "")
	if err != nil {
		a.fail(err)
		a.redraw()
		return
	}
	query := a.key
	a.result, a.results = nil, nil
	a.batchQuery, a.search, a.offset = "", "", 0
	a.info(fmt.Sprintf(a.tr("正在查询 %d 个键…", "Reading %d keys…"), len(keys)))
	task(a, func(ctx context.Context) []service.Result { return s.Batch(ctx, requests) }, func(results []service.Result) {
		a.results, a.batchQuery = results, query
		hits, failed := 0, 0
		for _, v := range results {
			if v.Err == nil {
				hits++
			} else if !errors.Is(v.Err, mc.ErrNotFound) {
				failed++
			}
		}
		a.info(fmt.Sprintf("%d / %d  %s    ·    %d  %s", hits, len(results), a.tr("命中", "hits"), failed, a.tr("失败", "errors")))
		a.failed = failed > 0
	}, nil)
}

func (a *state) batchResults() element {
	t := a.tr
	rows := make([]f.DataGridRow, len(a.results))
	var failed []string
	for i, r := range a.results {
		result := t("未命中", "Miss")
		if r.Item != nil {
			result = fmt.Sprintf("%d B", r.Item.Size)
		} else if r.Err != nil && !errors.Is(r.Err, mc.ErrNotFound) {
			result = r.Err.Error()
			failed = append(failed, r.Key)
		}
		rows[i] = f.DataGridRow{ID: strconv.Itoa(i), Cells: []string{r.Key, result, r.Node, r.Elapsed.Round(time.Microsecond).String()}}
	}
	var details *f.TextView
	var table *f.DataGrid
	selected := -1
	text := ""
	selectRow := func(id string) {
		i, err := strconv.Atoi(id)
		if err != nil || i < 0 || i >= len(a.results) {
			return
		}
		selected = i
		r := a.results[i]
		text = strings.Join(rows[i].Cells, "    ")
		if r.Item != nil {
			if r.HasCAS {
				text += fmt.Sprintf("    CAS %d", r.Item.CAS)
			}
			if binary(r.Item.Value) {
				text += "\n" + hex.Dump(r.Item.Value)
			} else {
				text += "\n" + string(r.Item.Value)
			}
			if !r.HasValue {
				text += "   …  (1024 B)"
			}
		}
		if details != nil {
			_ = details.SetText(text)
		}
	}
	open := func(id string) {
		i, err := strconv.Atoi(id)
		if err == nil && i >= 0 && i < len(a.results) && !a.busy {
			a.lookupAt(a.results[i].Key, a.results[i].Node)
		}
	}
	columns := []f.DataGridColumn{{ID: "key", Title: t("键", "Key"), Width: 156}, {ID: "result", Title: t("结果", "Result"), Width: 93}, {ID: "node", Title: t("节点", "Node"), Width: 185}, {ID: "time", Title: t("耗时", "Time"), Width: 75, Right: true}}
	selectRow("0")
	grid := resultGrid(columns, rows, selectRow, open, "").ID("query-results").Into(&table)
	first := true
	grid = grid.WithBeforeLayout(func(_ *f.UI, _ *f.Widget) {
		if first {
			table.Select("0")
			first = false
		}
	})
	result := col(row(title(t("结果", "Results")), space(),
		tool(t("复制选中行", "Copy selection"), "copy", func() {
			if selected >= 0 {
				a.copy(text)
			}
		}),
		btn(t("筛出失败项", "Failed keys"), "filter", func() { a.key = strings.Join(failed, "\n"); a.focus = "key"; a.redraw() }).Disabled(len(failed) == 0)),
		grid, label(t("选中查看预览，双击重新读取完整值", "Select for preview. Double-click to fetch the full value.")),
		f.NewTextView(f.TextViewOptions{Text: text}).Fluid().Into(&details).Height(f.Px(113)).Grow(0)).Grow(1)
	return result.Padding(16, 20)
}

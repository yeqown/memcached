package ui

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	f "github.com/wailsapp/wails/v3/pkg/fluidui"
	mc "github.com/yeqown/memcached"

	"memcached-gui/service"
)

func (a *state) lookup(key string) { a.lookupAt(key, "") }
func (a *state) lookupAt(key, node string) {
	if a.session == nil || a.busy {
		return
	}
	keys := queryKeys(key)
	a.key = strings.Join(keys, "\n")
	if len(keys) > 1 {
		a.lookupBatch(keys)
		return
	}
	key = a.key
	if err := service.CheckKey(key); err != nil {
		a.fail(err)
		a.redraw()
		return
	}
	a.result = nil
	a.results, a.batchQuery = nil, ""
	a.search = ""
	a.offset = 0
	s := a.session
	a.info(a.tr("查询中…", "Reading…"))
	task(a, func(ctx context.Context) service.Result {
		return s.Execute(ctx, service.Request{Op: "inspect", Key: key, Node: node})
	}, func(r service.Result) {
		a.result = &r
		if r.Err != nil {
			if errors.Is(r.Err, mc.ErrNotFound) {
				a.info(a.tr("未命中", "Cache miss"))
			} else {
				a.fail(r.Err)
			}
		} else {
			a.info(fmt.Sprintf("%s    ·    %.2f ms", r.At.Format("15:04:05"), float64(r.Elapsed.Microseconds())/1000))
			a.mode = "Text"
			if binary(r.Item.Value) {
				a.mode = "Hex"
			} else if len(r.Item.Value) <= previewSize && json.Valid(r.Item.Value) {
				a.mode = "JSON"
			}
		}
		if !a.cfg.NoHistory {
			id := s.Profile.ID
			history := append([]string{key}, slices.DeleteFunc(a.history[id], func(k string) bool { return k == key })...)
			a.history[id] = history[:min(100, len(history))]
		}
	}, nil)
}
func binary(v []byte) bool { return !utf8.Valid(v) || bytes.IndexByte(v, 0) >= 0 }

func (a *state) data() element {
	t := a.tr
	suggestions := f.NewProperty(a.suggestions(a.key))
	last := a.batchQuery
	if a.result != nil {
		last = a.result.Key
	}
	previous := f.NewProperty(last != "" && last != a.key)
	single := f.NewProperty(!strings.Contains(a.key, "\n"))
	// A single-line input strips pasted newlines, merging distinct keys.
	search := f.NewTextarea(f.InputProps{Value: a.key, Placeholder: t("输入键，多个键每行一个", "Enter one key per line"),
		OnChange: func(key string) {
			a.key = key
			single.Set(!strings.Contains(key, "\n"))
			suggestions.Set(a.suggestions(key))
			previous.Set(last != "" && last != key)
		},
	}).ID("key").Fluid().Grow(1).Basis(f.Px(0)).FontSize(14).Padding(7, 12).AccessibleName("Key").Disabled(a.busy)
	search.Widget.OnKey = func(k f.Key, mods f.Modifiers) bool {
		if k != f.KeyEnter || mods.Shift {
			return false
		}
		a.lookup(a.key)
		return true
	}
	search = search.WithBeforeLayout(func(ui *f.UI, w *f.Widget) {
		// FluidUI text areas use 1.5 times the font size per line.
		lines := min(5, 1+strings.Count(w.Text, "\n"))
		w.Flex.Height = f.Px(14 + 21*ui.TextScale()*float64(lines))
	})
	matches := f.NewDropdownMenu(t("补全", "Suggest"), f.DropdownMenuProps{Variant: f.Ghost, OnAction: func(k string) {
		a.key = k
		a.focus = "key"
		a.redraw()
	}}).BindOptions(suggestions).BindEnabled(single).Disabled(a.busy)
	header := row(symbol("search", 17), search, matches,
		action(t("查询", "Get"), "", func() { a.lookup(a.key) }).Disabled(a.busy),
		btn(t("新建", "New"), "plus", func() { a.startEdit("add") }).Disabled(a.session.Profile.ReadOnly || a.busy),
	).Padding(15, 19).NoShrink()
	r := a.result
	body := f.FlexColumn(symbol("key-round", 34), title(t("按键查询", "Look up keys")),
		label(t("回车查询，Shift + 回车换行。也可以直接粘贴多行键。", "Press Enter to query. Use Shift + Enter for another key or paste multiple lines.")),
		btn(t("浏览键", "Browse keys"), "list", func() { a.navigate("browse") })).Gap(15).Center()
	switch {
	case a.busy:
		body = f.FlexColumn(label(a.status)).Center()
	case len(a.results) > 0:
		body = a.batchResults()
	case r != nil && r.Err != nil:
		message := r.Err.Error()
		if errors.Is(r.Err, mc.ErrNotFound) {
			message = t("未命中", "Cache miss")
		}
		item := []element{title(r.Key), txt(message)}
		if errors.Is(r.Err, mc.ErrNotFound) {
			item = append(item, btn(t("以此键新建", "Create this key"), "plus", func() { a.key = r.Key; a.startEdit("add") }).Disabled(a.session.Profile.ReadOnly))
		}
		body = f.FlexColumn(item...).Gap(14).Center()
	case r != nil && r.Item != nil:
		pin := t("固定", "Pin")
		pinIcon := "pin"
		if slices.Contains(a.pins(), r.Key) {
			pin = t("取消固定", "Unpin")
			pinIcon = "pin-off"
		}
		caption := row(col(row(title(r.Key).WithTooltip(r.Key).MaxWidth(f.Px(330)), tool(pin, pinIcon, func() { a.pin(r.Key) }), txt(t("命中", "Hit")).Color(f.RGB(0x138969))).Gap(6),
			label(fmt.Sprintf("%s     /     %s     /     %.2f ms", r.Node, r.Op, float64(r.Elapsed.Microseconds())/1000))).Gap(5).Grow(1),
			a.editActions(r)).Padding(12, 19).NoShrink()
		panel := a.preview(*r)
		if !a.hideDetails && !a.narrow {
			panel = f.NewResizable(f.ResizableProps{Options: f.ResizableOptions{Panels: map[string]f.ResizablePanelOptions{"details": {Size: 26, MinSize: 22, MaxSize: 43}}}}, panel.ID("preview"), a.inspector(*r).ID("details"))
		} else if a.narrow && !a.hideDetails {
			panel = col(row(label("TTL"), mono(r.Expiration()), label("CAS"), mono(fmt.Sprint(r.Item.CAS)), label("Flags"), mono(fmt.Sprint(r.Item.Flags))).Padding(0, 18), panel.Grow(1))
		}
		body = f.FlexColumn(caption, rule(), panel.Grow(1))
	}
	stale := label(t("上次结果 · 查询框中的键尚未读取", "Previous result · the entered key has not been read")).BindVisible(previous).Margin(4, 18)
	return f.FlexColumn(header, rule(), stale, body.Grow(1))
}

func (a *state) editActions(r *service.Result) element {
	readOnly := a.session.Profile.ReadOnly
	edit := btn(a.tr("编辑", "Edit"), "pencil", func() { a.startEdit("cas") }).
		ID("edit-cas").Disabled(readOnly || !r.HasCAS || r.Item.CAS == 0)
	var options []f.SelectOption
	for _, op := range []string{"set", "replace", "append", "prepend", "touch", "incr", "decr", "gat", "gats"} {
		options = append(options, f.SelectOption{Value: op, Label: op})
	}
	options = append(options, f.SelectOption{Value: "delete", Label: "delete", Variant: f.Destructive})
	name := a.tr("更多操作", "More actions")
	more := f.NewDropdownMenu("", f.DropdownMenuProps{Variant: f.Outline, Options: options, Disabled: readOnly, OnAction: a.startEdit}).
		ID("edit-more").Icon("chevron-down").AccessibleName(name).WithTooltip(name).Size(34, 33)
	return f.NewButtonGroup(f.ButtonGroupOptions{}, edit, more).ID("edit-actions").NoShrink()
}

func (a *state) suggestions(prefix string) []f.SelectOption {
	seen := map[string]bool{}
	var items []f.SelectOption
	for _, list := range [][]string{a.pins(), a.history[a.session.Profile.ID]} {
		for _, key := range list {
			if seen[key] || !strings.HasPrefix(key, prefix) {
				continue
			}
			seen[key] = true
			items = append(items, f.SelectOption{Value: key, Label: key})
			if len(items) >= 12 {
				return items
			}
		}
	}
	if len(items) == 0 {
		return []f.SelectOption{{Label: a.tr("本地没有匹配项", "No local matches"), Disabled: true, Value: "empty"}}
	}
	return items
}

func (a *state) inspector(r service.Result) element {
	t := a.tr
	it := r.Item
	ttl, expiry, access, hit := "—", "", "—", "—"
	if r.HasTTL {
		if it.TTL < 0 {
			ttl = t("永不过期", "Never expires")
		} else {
			ttl = (time.Duration(it.TTL) * time.Second).String()
			expiry = r.Expiration()
		}
	}
	if r.HasAccess {
		access = (time.Duration(it.LastAccessedTime) * time.Second).String()
		hit = strconv.FormatBool(it.HitBefore)
	}
	rows := []element{title(t("键详情", "Inspector")), rule(), label(t("读取时剩余时间", "TTL at read")), row(title(ttl), space(), btn(t("续期", "Touch"), "", func() { a.startEdit("touch") }).Disabled(a.session.Profile.ReadOnly)), label(expiry).WithTooltip(expiry), rule()}
	for _, v := range [][2]string{{t("大小", "Size"), fmt.Sprint(it.Size) + " B"}, {"Flags", fmt.Sprint(it.Flags)}, {"CAS", fmt.Sprint(it.CAS)}, {t("上次访问", "Last access"), access}, {t("曾被读取", "Hit before"), hit}} {
		rows = append(rows, row(label(v[0]), space(), mono(v[1]).WithTooltip(v[1]), tool("Copy", "copy", func() { a.copy(v[1]) })).Gap(4))
	}
	stats := button(t("查看服务器监控", "View monitor"), "arrow-right", f.Link, func() { a.navigate("nodes") })
	rows = append(rows, rule(), label(t("响应节点", "Source")), mono(r.Node).WithTooltip(r.Node), inlineButton(stats))
	return col(scroll(rows...)).Padding(15, 10).Background(f.Solid(f.ColorMuted))
}
func (a *state) preview(r service.Result) element {
	v := r.Item.Value
	mode := a.mode
	const chunk = previewSize
	validJSON := len(v) <= chunk && json.Valid(v)
	var nodes []f.TreeNode
	if validJSON {
		nodes, _ = jsonTree(v)
	}
	start := min(a.offset, len(v))
	end := min(start+chunk, len(v))
	raw := v[start:end]
	shown := strings.ToValidUTF8(string(raw), "�")
	switch mode {
	case "JSON":
		var buf bytes.Buffer
		if nodes != nil && json.Indent(&buf, raw, "", "  ") == nil {
			shown = buf.String()
		}
	case "Hex":
		shown = hex.Dump(raw)
	}
	filter := f.NewInput(f.InputProps{Value: a.search, Placeholder: a.tr("查找", "Find"), OnChange: func(s string) { a.search = s }, OnCommit: func(string) { a.redraw() }}).ID("search").Width(f.Px(115))
	bar := row()
	for _, m := range []string{"Text", "JSON", "Tree", "Hex"} {
		bar = bar.WithChildren(tab(m, "", m == mode, func() { a.mode = m; a.redraw() }).Disabled(m == "JSON" && !validJSON || m == "Tree" && nodes == nil))
	}
	bar = bar.WithChildren(space(), filter.Disabled(mode == "Tree"), tool("Copy", "copy", func() { a.copy(shown) }), tool("Export", "download", func() { a.export(v) })).Padding(9, 14)
	if a.search != "" && mode != "Tree" {
		var lines []string
		for _, l := range strings.Split(shown, "\n") {
			if strings.Contains(strings.ToLower(l), strings.ToLower(a.search)) {
				lines = append(lines, l)
			}
		}
		shown = strings.Join(lines, "\n")
	}
	foot := row(label(fmt.Sprintf("%d – %d   /   %d B", start, end, len(v))), space(), label(a.tr("只读预览", "Read-only preview")))
	if len(v) > chunk {
		foot = foot.WithChildren(tool("Previous", "chevron-left", func() { a.offset = max(0, start-chunk); a.redraw() }).Disabled(start == 0), tool("Next", "chevron-right", func() { a.offset = end; a.redraw() }).Disabled(end == len(v)))
	}
	var body element
	if mode == "Tree" && nodes != nil {
		body = f.NewTreeView(f.TreeViewOptions{Nodes: nodes, Expanded: []string{"1"}, Guides: true, RowTooltip: func(id string) string {
			i, _ := strconv.Atoi(id)
			if i < 1 || i > len(nodes) {
				return ""
			}
			n := nodes[i-1]
			return n.Text + " " + n.Detail
		}}).Grow(1).Fluid()
	} else {
		body = document(shown, mode == "JSON")
	}
	return f.FlexColumn(bar, rule(), body, rule(), foot.Padding(5, 16))
}
func (a *state) export(v []byte) {
	task(a, func(ctx context.Context) error {
		path, err := a.app.Dialog.SaveFile().SetFilename("value.bin").PromptForSingleSelection()
		if err != nil || path == "" || ctx.Err() != nil {
			return err
		}
		return os.WriteFile(path, v, 0600)
	}, func(err error) {
		if err != nil {
			a.fail(err)
		}
	}, nil)
}

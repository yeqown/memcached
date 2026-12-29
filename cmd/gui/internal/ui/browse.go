package ui

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	f "github.com/wailsapp/wails/v3/pkg/fluidui"

	"memcached-gui/service"
)

const (
	metadump = "lru_crawler metadump"
	mgdump   = "lru_crawler mgdump"
)

type keyBrowser struct {
	node, filter string
	namesOnly    bool
	scanned      bool
	keys         []dumpKey
}

type dumpKey struct {
	key, size, expiry, access, fetched, slab, cas, flags string
}

// metadump percent-escapes keys, while mgdump uses protocol keys verbatim.
// A binary mgdump entry has a trailing " b" and cannot be queried as text.
func parseDumpKey(line string) (dumpKey, bool) {
	var k dumpKey
	if name, ok := strings.CutPrefix(line, "mg "); ok {
		k.key = name
	} else if strings.HasPrefix(line, "key=") {
		fields := strings.Split(line, " ")
		name, err := url.PathUnescape(fields[0][4:])
		if err != nil {
			return k, false
		}
		k.key = name
		for _, f := range fields[1:] {
			field, value, _ := strings.Cut(f, "=")
			switch field {
			case "exp":
				k.expiry = value
			case "la":
				k.access = value
			case "size":
				k.size = value
			case "fetch":
				k.fetched = value
			case "cls":
				k.slab = value
			case "cas":
				k.cas = value
			case "flags":
				k.flags = value
			}
		}
	}
	return k, !binary([]byte(k.key)) && service.CheckKey(k.key) == nil
}

func (a *state) scanKeys() {
	if a.busy || a.session == nil || a.session.Profile.UDP || a.session.Profile.Auth == "SASL" {
		return
	}
	s, b := a.session, &a.browser
	var target service.Member
	for _, m := range s.Members() {
		if m.Address == b.node {
			target = m
			break
		}
	}
	if target.Address == "" {
		a.fail(service.ErrRouteChanged)
		a.redraw()
		return
	}
	command := metadump
	if b.namesOnly {
		command = mgdump
	}
	b.keys, b.scanned = nil, false
	a.info(a.tr("正在扫描键…", "Scanning keys…"))
	type scanResult struct {
		keys []dumpKey
		err  error
	}
	task(a, func(ctx context.Context) scanResult {
		var result scanResult
		seen := make(map[string]bool)
		result.err = s.Admin(ctx, []service.Member{target}, false, command, "all", func(line string) {
			if k, ok := parseDumpKey(line); ok && !seen[k.key] {
				seen[k.key] = true
				result.keys = append(result.keys, k)
			}
		})
		return result
	}, func(result scanResult) {
		b.keys, b.scanned = result.keys, true
		if result.err != nil {
			a.fail(result.err)
			if len(b.keys) > 0 {
				a.status = a.tr("部分结果", "Partial results") + "   ·   " + a.status
			}
			return
		}
		a.info(fmt.Sprintf(a.tr("扫描完成，共 %d 个键", "Scan complete, %d keys"), len(b.keys)))
	}, nil)
}

func dumpTime(s string) string {
	if unix, err := strconv.ParseInt(s, 10, 64); err == nil && unix > 0 {
		return time.Unix(unix, 0).Format("2006-01-02 15:04:05")
	}
	return "—"
}

func (a *state) browseKeys() element {
	t, b := a.tr, &a.browser
	if a.session.Profile.UDP || a.session.Profile.Auth == "SASL" {
		return col(label(t("键浏览需要 TCP 或 Unix 套接字和文本协议。", "Browsing requires TCP or Unix sockets with text protocol."))).Padding(18, 20)
	}
	var nodes []string
	for _, m := range a.session.Members() {
		nodes = append(nodes, m.Address)
	}
	if b.node == "" && len(nodes) > 0 {
		b.node = nodes[0]
	}
	commands := []string{metadump, mgdump}
	command := commands[0]
	if b.namesOnly {
		command = commands[1]
	}
	head := row(label(t("节点", "Node")), choice("Node", b.node, nodes, func(node string) {
		*b = keyBrowser{node: node, namesOnly: b.namesOnly}
		a.redraw()
	}).Grow(1).Basis(f.Px(0)).Disabled(a.busy),
		choice("Crawler", command, commands, func(cmd string) {
			*b = keyBrowser{node: b.node, namesOnly: cmd == commands[1]}
			a.redraw()
		}).ID("scan-mode").Width(f.Px(210)).Disabled(a.busy),
		action(t("扫描", "Scan"), "scan-search", a.scanKeys).ID("scan-keys").Disabled(a.busy || len(nodes) == 0))
	hint := t("按需扫描当前节点，最多读取 10,000 行。扫描期间键可能变化。", "Scan up to 10,000 rows on this node. Keys can change during a scan.")
	columns := []f.DataGridColumn{{ID: "key", Title: t("键", "Key"), Width: 180, Grow: 3}}
	if !b.namesOnly {
		columns = append(columns, f.DataGridColumn{ID: "size", Title: t("占用 B", "Bytes"), Width: 70, Right: true},
			f.DataGridColumn{ID: "expiry", Title: t("过期时间", "Expires"), Width: 148},
			f.DataGridColumn{ID: "access", Title: t("上次访问", "Last access"), Width: 148},
			f.DataGridColumn{ID: "fetched", Title: t("已读取", "Read"), Width: 75},
			f.DataGridColumn{ID: "slab", Title: "Slab", Width: 50, Right: true})
	}
	rows := make([]f.DataGridRow, 0, len(b.keys))
	keys := make(map[string]int, len(b.keys))
	fetchLabels := map[string]string{"yes": t("是", "Yes"), "no": t("否", "No")}
	for i, k := range b.keys {
		keys[k.key] = i
		cells := []string{k.key}
		if !b.namesOnly {
			expires := dumpTime(k.expiry)
			if k.expiry == "-1" {
				expires = t("永不过期", "Never")
			}
			fetched := fetchLabels[k.fetched]
			cells = append(cells, k.size, expires, dumpTime(k.access), fetched, k.slab)
		}
		rows = append(rows, f.DataGridRow{ID: k.key, Cells: cells})
	}
	empty := t("点击扫描加载键", "Scan to load keys")
	if b.scanned {
		empty = t("没有匹配的键", "No matching keys")
	} else if a.busy {
		empty = a.status
	}
	message := t("选择一行查看详情，双击读取值", "Select a key for details or double-click to read it")
	detail := f.NewProperty(message)
	enabled := f.NewProperty(false)
	selectKey := func(id string) {
		i, ok := keys[id]
		enabled.Set(ok)
		if !ok {
			detail.Set(message)
		} else if b.namesOnly {
			detail.Set(id)
		} else {
			k := b.keys[i]
			detail.Set(fmt.Sprintf("CAS  %s     ·     Flags  %s     ·     %s", k.cas, k.flags, id))
		}
	}
	open := func(id string) {
		if _, ok := keys[id]; ok && !a.busy {
			a.page = "data"
			a.lookupAt(id, b.node)
		}
	}
	var grid *f.DataGrid
	table := resultGrid(columns, rows, selectKey, open, empty).ID("key-table").Into(&grid)
	filter := f.NewInput(f.InputProps{Placeholder: t("筛选结果", "Filter results"), Value: b.filter, OnChange: func(q string) {
		b.filter = q
		grid.SetFilter(q)
		selectKey(grid.Selected())
	}}).AccessibleName("Filter").ID("key-filter").Fluid().Width(f.Px(200))
	if b.filter != "" {
		table = table.WithBeforeLayout(func(_ *f.UI, _ *f.Widget) {
			if grid.State().Filter != strings.ToLower(strings.TrimSpace(b.filter)) {
				grid.SetFilter(b.filter)
			}
		})
	}
	foot := row(label("").BindText(detail).Grow(1).Basis(f.Px(0)), tool(t("复制键", "Copy key"), "copy", func() {
		if key := grid.Selected(); key != "" {
			a.copy(key)
		}
	}).BindEnabled(enabled), btn(t("读取值", "Read value"), "arrow-right", func() { open(grid.Selected()) }).ID("read-dump-key").BindEnabled(enabled))
	return col(head, row(label(hint).Grow(1).Basis(f.Px(0)), filter), table, foot).Padding(18, 20)
}

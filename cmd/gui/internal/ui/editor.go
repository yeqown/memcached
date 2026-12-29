package ui

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	f "github.com/wailsapp/wails/v3/pkg/fluidui"
	mc "github.com/yeqown/memcached"

	"memcached-gui/service"
)

type draft struct {
	key, value, op, ttl, flags, delta, node string
	cas                                     uint64
	binary, conflict                        bool
	latest                                  *service.Result
	diff                                    *f.TextDiff
}

func (a *state) startEdit(op string) {
	if a.session == nil || a.busy {
		return
	}
	if a.session.Profile.ReadOnly {
		a.fail(service.ErrReadOnly)
		a.redraw()
		return
	}
	d := draft{op: op, key: a.key, ttl: "0", flags: "0", delta: "1"}
	if op == "add" && strings.ContainsAny(d.key, "\r\n") {
		d.key = ""
	}
	r := a.result
	if op != "add" && r != nil && r.Item != nil {
		d.node = r.Node
		d.key = r.Key
		if op == "cas" || op == "set" || op == "replace" {
			d.ttl = r.Expiration()
			d.flags = strconv.FormatUint(uint64(r.Item.Flags), 10)
			d.binary = binary(r.Item.Value)
			d.value = string(r.Item.Value)
			if d.binary {
				d.value = hex.EncodeToString(r.Item.Value)
			}
			if op == "cas" {
				d.cas = r.Item.CAS
			}
		}
		if op == "touch" || op == "gat" || op == "gats" {
			d.ttl = "300"
		}
	}
	a.draft = d
	a.page = "edit"
	if d.node != "" {
		a.focus = "edit-value"
	} else {
		a.focus = "edit-key"
	}
	a.redraw()
}
func (d draft) request() (service.Request, error) {
	req := service.Request{Op: d.op, Key: d.key, OriginalNode: d.node, CAS: d.cas, TTL: d.ttl}
	if err := service.CheckKey(d.key); err != nil {
		return req, err
	}
	var err error
	switch d.op {
	case "set", "cas", "add", "replace":
		if d.ttl == "" {
			return req, errors.New("TTL required (0 = no expiry)")
		}
		v, e := strconv.ParseUint(d.flags, 10, 32)
		if e != nil {
			return req, e
		}
		req.Flags = uint32(v)
		fallthrough
	case "append", "prepend":
		req.Value = []byte(d.value)
		if d.binary {
			req.Value, err = hex.DecodeString(strings.Join(strings.Fields(d.value), ""))
		}
	case "incr", "decr":
		req.Delta, err = strconv.ParseUint(d.delta, 10, 64)
	}
	return req, err
}

func (a *state) saveDraft() {
	if a.busy {
		return
	}
	q, err := a.draft.request()
	if err != nil {
		a.fail(err)
		a.redraw()
		return
	}
	if _, err = service.Expiry(q.TTL, time.Now()); err != nil {
		a.fail(err)
		a.redraw()
		return
	}
	s := a.session
	node, err := s.Route(q.Key)
	if err != nil {
		a.fail(err)
		a.redraw()
		return
	}
	if q.OriginalNode != "" && node != q.OriginalNode {
		if q.Op == "cas" || q.Op == "set" || q.Op == "replace" {
			a.reloadDraft()
		} else {
			a.fail(service.ErrRouteChanged)
			a.redraw()
		}
		return
	}
	if q.OriginalNode == "" {
		q.OriginalNode = node
	}
	body := fmt.Sprintf("%s   ·   %s\n%s   %s", s.Profile.Title(), node, q.Op, q.Key)
	if q.Value != nil {
		body += fmt.Sprintf("\n%d B", len(q.Value))
		if q.Op != "append" && q.Op != "prepend" {
			body += fmt.Sprintf("    Flags %d", q.Flags)
		}
	}
	if q.CAS != 0 {
		body += fmt.Sprintf("    CAS %d", q.CAS)
	}
	switch q.Op {
	case "incr", "decr":
		body += fmt.Sprintf("    Δ %d", q.Delta)
	case "add", "set", "cas", "replace", "touch", "gat", "gats":
		body += "    TTL " + q.TTL
	}
	a.ask(a.tr("确认执行", "Confirm operation"), body, "", func() {
		task(a, func(ctx context.Context) saveResult {
			return writeDraft(ctx, s, q)
		}, func(v saveResult) { a.finishSave(q, v) }, nil)
	})
}

type saveResult struct {
	r      service.Result
	latest *service.Result
}

func writeDraft(ctx context.Context, s *service.Session, q service.Request) saveResult {
	r := s.Execute(ctx, q)
	v := saveResult{r, nil}
	conflict := q.Op == "cas" && (errors.Is(r.Err, mc.ErrExists) || errors.Is(r.Err, mc.ErrNotFound))
	if r.Err == nil && q.Op != "delete" || conflict || q.Op == "add" && errors.Is(r.Err, mc.ErrNotStored) {
		latest := s.Execute(ctx, service.Request{Op: "inspect", Key: q.Key, OriginalNode: q.OriginalNode})
		v.latest = &latest
	}
	return v
}

func (a *state) finishSave(q service.Request, v saveResult) {
	r := v.r
	if r.Err != nil {
		switch {
		case v.latest != nil:
			a.dirty.Store(true)
			a.draft.conflict = true
			a.draft.latest = v.latest
			a.info(a.tr("保存冲突，草稿已保留", "Conflict. Draft preserved."))
			a.failed = true
		case service.Unconfirmed(r.Err):
			a.fail(fmt.Errorf("write outcome unknown: %w", r.Err))
		default:
			a.fail(r.Err)
		}
		return
	}
	a.dirty.Store(false)
	a.draft = draft{}
	a.results, a.batchQuery = nil, ""
	a.result = v.latest
	a.key = q.Key
	a.page = "data"
	a.mode = "Text"
	a.offset = 0
	a.search = ""
	if v.latest != nil && v.latest.Item != nil && binary(v.latest.Item.Value) {
		a.mode = "Hex"
	}
	a.info(q.Op + "   OK   " + r.Message)
}

func (a *state) editor() element {
	t := a.tr
	d := &a.draft
	if a.busy {
		return f.FlexColumn(label(t("正在处理，可按 Esc 取消等待。", "Working. Press Esc to stop waiting."))).Center()
	}
	if d.conflict {
		return a.conflict()
	}
	dirty := func() { a.dirty.Store(true) }
	makeField := func(name string, p *string) element {
		return f.NewInput(f.InputProps{Value: *p, OnChange: func(v string) { *p = v; dirty() }}).Fluid().AccessibleName(name)
	}
	header := row(title(strings.ToUpper(d.op)).NoShrink(), makeField("Key", &d.key).ID("edit-key").Disabled(d.node != "").Grow(1).Basis(f.Px(0)), label(d.node).MaxWidth(f.Px(225)))
	fields := []element{header, rule()}
	switch d.op {
	case "incr", "decr":
		fields = append(fields, line("Delta", makeField("Delta", &d.delta)))
	case "delete":
		fields = append(fields, txt(t("删除此键后将无法恢复。", "Deleting this key cannot be undone.")))
	default:
		if d.op != "append" && d.op != "prepend" {
			fields = append(fields, line("TTL", makeField("TTL", &d.ttl)), label(t("0 永不过期，可输入秒数、2h30m 或带时区的 RFC3339 时间。", "Use 0 for no expiry, seconds, 2h30m, or an RFC3339 timestamp.")))
		}
		if d.op != "touch" && d.op != "gat" && d.op != "gats" {
			if d.op != "append" && d.op != "prepend" {
				fields = append(fields, row(label("Flags"), makeField("Flags", &d.flags).Width(f.Px(145)), space(), label(fmt.Sprintf("CAS  %d", d.cas))))
			}
			format := "UTF-8"
			if d.binary {
				format = "Hex"
			}
			fields = append(fields, row(title(format), space(), btn(t("导入文件", "Import file"), "upload", a.importFile), tool("Copy", "copy", func() { a.copy(d.value) })),
				f.NewTextarea(f.InputProps{Value: d.value, LineNumbers: true, OnChange: func(v string) { d.value = v; dirty() }}).WithFontFamily(f.MonospaceFont).AccessibleName("Value").ID("edit-value").Fluid().Grow(1))
		}
	}
	fields = append(fields, row(btn(t("重新读取", "Read latest"), "refresh-cw", a.reloadDraft).Disabled(d.key == "" || d.op != "cas" && d.op != "add" && d.op != "set" && d.op != "replace"), space(), btn(t("取消", "Cancel"), "", func() { a.navigate("data") }), action(t("检查并执行", "Review & run"), "check", a.saveDraft)))
	return col(fields...).Padding(22).Gap(13)
}
func (a *state) importFile() {
	type file struct {
		data []byte
		err  error
	}
	task(a, func(ctx context.Context) file {
		path, err := a.app.Dialog.OpenFile().PromptForSingleSelection()
		if err != nil || path == "" || ctx.Err() != nil {
			return file{nil, err}
		}
		info, err := os.Stat(path)
		if err != nil {
			return file{nil, err}
		}
		if !info.Mode().IsRegular() || info.Size() > 64<<20 {
			return file{nil, errors.New("select a regular file up to 64 MiB")}
		}
		data, err := os.ReadFile(path)
		return file{data, err}
	}, func(v file) {
		if v.err != nil {
			a.fail(v.err)
			return
		}
		if v.data == nil {
			return
		}
		a.draft.binary = binary(v.data)
		a.draft.value = string(v.data)
		if a.draft.binary {
			a.draft.value = hex.EncodeToString(v.data)
		}
		a.dirty.Store(true)
	}, nil)
}

// Re-reading never retries the mutation. Accepting a different node or
// version only updates the draft base. A separate save is still required.
func (a *state) reloadDraft() {
	s, key := a.session, a.draft.key
	if err := service.CheckKey(key); err != nil {
		a.fail(err)
		a.redraw()
		return
	}
	task(a, func(ctx context.Context) service.Result {
		return s.Execute(ctx, service.Request{Key: key, Op: "inspect"})
	}, func(r service.Result) {
		a.draft.latest = &r
		a.draft.conflict = true
		a.draft.diff = nil
		a.dirty.Store(true)
		if r.Err != nil {
			a.fail(r.Err)
		} else {
			a.info(r.Node)
		}
	}, nil)
}

func (a *state) compareDraft() {
	d := &a.draft
	if d.diff != nil {
		d.diff = nil
		a.redraw()
		return
	}
	q, err := d.request()
	if err != nil {
		a.fail(err)
		a.redraw()
		return
	}
	before, after, isHex := d.latest.Item.Value, q.Value, d.binary
	type comparison struct {
		diff f.TextDiff
		err  error
	}
	task(a, func(ctx context.Context) comparison {
		left, right := string(before), string(after)
		if binary(before) || binary(after) || isHex {
			left, right = hex.Dump(before), hex.Dump(after)
		}
		diff, err := f.CompareText(ctx, left, right)
		return comparison{diff, err}
	}, func(c comparison) {
		if c.err != nil {
			a.fail(c.err)
			return
		}
		d.diff = &c.diff
	}, nil)
}

func (a *state) conflict() element {
	t := a.tr
	d := &a.draft
	r := d.latest
	missing := errors.Is(r.Err, mc.ErrNotFound)
	mergeLabel := t("基于最新值合并", "Merge with latest")
	help := t("请核对最新值和草稿。合并后仍需确认保存。", "Review the server value and your draft. Save separately after merging.")
	if r.Node != "" && d.node != "" && r.Node != d.node {
		help = t("路由已改变，请核对新节点。", "Routing changed. Check the new node.") + "  " + d.node + " → " + r.Node
	}
	latest := ""
	if r.Err != nil {
		latest = r.Err.Error()
		if missing {
			mergeLabel = t("以草稿新建", "Create from draft")
		}
	} else if r.Item != nil {
		latest = string(r.Item.Value)
		if d.binary || binary(r.Item.Value) {
			latest = hex.EncodeToString(r.Item.Value)
		}
	}
	merge := func() {
		d.node = r.Node
		if missing {
			d.op = "add"
			d.cas = 0
			if _, err := service.Expiry(d.ttl, time.Now()); err != nil {
				d.ttl = ""
			}
		} else if r.Item != nil {
			d.op = "cas"
			d.cas = r.Item.CAS
			d.ttl = r.Expiration()
			d.flags = fmt.Sprint(r.Item.Flags)
		}
		d.conflict = false
		d.diff = nil
		a.dirty.Store(true)
		a.redraw()
	}
	toggle := t("逐行对比", "Show diff")
	var body element
	if d.diff != nil {
		toggle = t("返回编辑", "Edit draft")
		body = f.NewDiffView(f.DiffViewOptions{Diff: *d.diff}).Grow(1).Fluid()
	} else {
		left := col(title(t("服务器最新值", "Server")), document(latest, false)).Grow(1).Basis(f.Px(0))
		right := col(title(t("我的草稿", "Draft")), area("Draft", &d.value)).Grow(1).Basis(f.Px(0))
		body = f.FlexRow(left, right)
		if a.narrow {
			body = f.FlexColumn(left, right)
		}
		body = body.Gap(12).Grow(1)
	}
	canDiff := r.Item != nil && len(r.Item.Value)+len(d.value) <= 2<<20
	return col(row(title(d.key).Grow(1), tool(t("重新读取", "Read latest"), "refresh-cw", a.reloadDraft), btn(toggle, "git-compare", a.compareDraft).Disabled(!canDiff)),
		row(symbol("triangle-alert", 22), txt(help)).Padding(14).Background(f.Solid(f.ColorMuted)), body,
		row(btn(t("复制草稿", "Copy draft"), "copy", func() { a.copy(d.value) }), tool(t("导出草稿", "Export draft"), "download", func() {
			q, err := d.request()
			if err != nil {
				a.fail(err)
				a.redraw()
				return
			}
			a.export(bytes.Clone(q.Value))
		}), space(), btn(t("放弃草稿", "Discard"), "", func() { a.navigate("data") }),
			action(mergeLabel, "git-merge", merge).Disabled(!missing && (r.Item == nil || r.Item.CAS == 0)))).Padding(20)
}

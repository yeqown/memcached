package ui

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	f "github.com/wailsapp/wails/v3/pkg/fluidui"

	"memcached-gui/service"
)

func (a *state) connectionMenu() element {
	name := a.tr("选择连接", "Select connection")
	active := ""
	if a.session != nil {
		name = a.session.Profile.Title()
		active = a.session.Profile.ID
	}
	var options []f.SelectOption
	for _, p := range a.cfg.Profiles {
		glyph := "database"
		if p.ID == active {
			glyph = "check"
		}
		options = append(options, f.SelectOption{
			Value: "profile:" + p.ID, Label: p.Title(), Icons: f.IconSlots{Leading: icon(glyph)},
		})
	}
	if len(options) > 0 {
		options = append(options, f.SelectOption{Kind: f.MenuSeparator})
	}
	options = append(options, f.SelectOption{Value: "new", Label: a.tr("新增连接", "New connection"), Icons: f.IconSlots{Leading: icon("plus")}})
	menu := f.NewDropdownMenu(name, f.DropdownMenuProps{Variant: f.Outline, Options: options, OnAction: a.selectConnection})
	menu.Widget.Icons = f.IconSlots{Leading: icon("chevrons-up-down")}
	return listButton(menu).ID("connections").Height(f.Px(35)).NoShrink().WithTooltip(name)
}

func (a *state) selectConnection(value string) {
	if value == "new" {
		a.newProfile()
		return
	}
	id, ok := strings.CutPrefix(value, "profile:")
	if !ok || a.session != nil && a.session.Profile.ID == id {
		return
	}
	for _, p := range a.cfg.Profiles {
		if p.ID != id {
			continue
		}
		a.leave(func() {
			a.editProfile(p)
			// Saved profiles never contain a password. Keep the current
			// session alive until the new connection has succeeded.
			if p.Auth != "" && p.Auth != "None" {
				a.page, a.advanced, a.focus = "settings", true, "password"
				a.info(a.tr("请输入连接密码", "Enter the connection password"))
				a.redraw()
				return
			}
			if a.page == "edit" {
				a.page = "data"
			}
			a.connect(false)
		})
		return
	}
}

func (a *state) editProfile(p service.Profile) {
	p.Pins = slices.Clone(p.Pins)
	a.profile = p
	a.fields = make(map[string]string)
	for i, n := range a.numeric() {
		a.fields[i] = strconv.Itoa(*n)
	}
	a.fields["Seed"] = strconv.FormatUint(p.Seed, 10)
}
func (a *state) numeric() map[string]*int {
	p := &a.profile
	return map[string]*int{"Dial": &p.Dial, "Read": &p.Read, "Write": &p.Write, "Max conns": &p.MaxConns, "Max idle": &p.MaxIdle, "Lifetime": &p.Lifetime, "Idle time": &p.Idle, "Refresh": &p.Refresh, "Health": &p.Probe, "Failures": &p.Failures, "Threshold": &p.Threshold, "Level": &p.Level}
}
func (a *state) newProfile() {
	a.leave(func() {
		a.editProfile(service.DefaultProfile())
		a.page, a.advanced, a.focus = "settings", false, "name"
		a.redraw()
	})
}
func (a *state) resetSession(s *service.Session) {
	a.cancel()
	if a.session != nil {
		old := a.session
		go old.Close()
	}
	a.session = s
	a.key = ""
	a.result = nil
	a.results = nil
	a.batchQuery = ""
	a.browser = keyBrowser{}
	a.samples = nil
	a.series = map[string][]service.Sample{}
	a.search = ""
	a.offset = 0
}
func (a *state) connect(test bool) {
	p := &a.profile
	for name, dst := range a.numeric() {
		v, err := strconv.Atoi(a.fields[name])
		if err != nil {
			a.fail(fmt.Errorf("%s: %w", name, err))
			a.redraw()
			return
		}
		*dst = v
	}
	seed, err := strconv.ParseUint(a.fields["Seed"], 10, 64)
	if err != nil {
		a.fail(err)
		a.redraw()
		return
	}
	p.Seed = seed
	p.Target = strings.Join(strings.FieldsFunc(p.Target, func(r rune) bool { return r == ' ' || r == '\n' || r == '\r' || r == ',' }), ",")
	p.Name = strings.TrimSpace(p.Name)
	if p.Name == "" {
		p.Name = p.Target
	}
	snapshot := *p
	type reply struct {
		s   *service.Session
		err error
	}
	discard := func(r reply) {
		if r.s != nil {
			r.s.Close()
		}
	}
	if test {
		a.info(a.tr("正在测试连接…", "Testing connection…"))
	} else {
		a.info(a.tr("正在连接 ", "Connecting to ") + snapshot.Title())
	}
	task(a, func(ctx context.Context) reply { s, err := service.Open(ctx, snapshot); return reply{s, err} }, func(r reply) {
		if r.err != nil {
			a.fail(r.err)
			return
		}
		if test {
			discard(r)
			a.info(a.tr("连接测试通过，至少一个节点可达", "Test passed. At least one node reachable."))
			return
		}
		a.resetSession(r.s)
		snapshot.Password = ""
		snapshot.Pins = slices.Clone(snapshot.Pins)
		a.profile.Password = ""
		i := slices.IndexFunc(a.cfg.Profiles, func(v service.Profile) bool { return v.ID == snapshot.ID })
		if i == -1 {
			a.cfg.Profiles = append(a.cfg.Profiles, snapshot)
		} else {
			a.cfg.Profiles[i] = snapshot
		}
		a.cfg.Active = snapshot.ID
		a.page = "data"
		a.focus = "key"
		a.info(a.tr("已连接至 ", "Connected to ") + snapshot.Title())
		a.save()
	}, discard)
}
func (a *state) profiles() element {
	t := a.tr
	p := &a.profile
	if a.busy {
		return f.FlexColumn(label(a.status)).Center()
	}
	if a.loadErr != nil {
		return col(title(t("无法读取连接配置", "Cannot load settings")), txt(a.loadErr.Error()), txt(a.dir), txt(t("为保护原文件，已暂停保存。请恢复配置后重试。", "Saving suspended to protect the original. Restore settings and retry.")), btn(t("重试", "Retry"), "refresh-cw", func() {
			a.cfg, a.loadErr = service.Load(a.dir)
			if a.loadErr == nil {
				a.info("OK")
				if len(a.cfg.Profiles) > 0 {
					a.editProfile(a.cfg.Profiles[0])
				}
			}
			a.redraw()
		})).Padding(28)
	}
	var list []element
	for _, item := range a.cfg.Profiles {
		entry := tab(item.Title(), "database", p.ID == item.ID, func() { a.editProfile(item); a.redraw() })
		list = append(list, listButton(entry).WithTooltip(item.Target))
	}
	list = append(list, listButton(btn(t("新增连接", "New connection"), "plus", a.newProfile)))
	picker := col(title(t("已保存", "Saved")).Margin(0, listInset), scrollList(list...)).Width(f.Px(204)).Background(f.Solid(f.ColorMuted)).Padding(16, 10)
	heading := t("新增连接", "New connection")
	saved := slices.ContainsFunc(a.cfg.Profiles, func(v service.Profile) bool { return p.ID == v.ID })
	if saved {
		heading = t("编辑连接", "Edit connection")
	}
	form := []element{row(symbol("database", 24), title(heading), space(), tool(t("复制配置", "Duplicate"), "copy", func() { p.ID = uuid.NewString(); p.Name += " copy"; a.redraw() }),
		tool(t("删除配置", "Remove"), "trash", func() {
			a.ask(t("从本机移除连接？", "Remove saved profile?"), p.Title(), "", func() {
				a.cfg.Profiles = slices.DeleteFunc(a.cfg.Profiles, func(q service.Profile) bool { return q.ID == p.ID })
				if a.session != nil && a.session.Profile.ID == p.ID {
					a.resetSession(nil)
				}
				a.editProfile(service.DefaultProfile())
				a.save()
			})
		}).Disabled(!saved)),
		label(t("支持多个地址，用逗号分隔。也可填写 Unix socket 地址。", "Separate endpoints with commas. Unix socket URLs are supported.")),
		line(t("连接名称", "Name"), field("Name", "Local", &p.Name).ID("name")),
		line(t("服务器", "Servers"), field("Servers", "localhost:11211", &p.Target)),
		line(t("环境", "Environment"), choice("Environment", p.Environment, []string{"Local", "Dev", "Staging", "Production"}, func(v string) {
			p.Environment = v
			if v == "Production" {
				p.ReadOnly = true
				p.Probe = 30
				p.Lifetime = 1800
				p.Idle = 300
				a.editProfile(*p)
			}
			a.redraw()
		})),
		line(t("访问", "Access"), row(check(t("只读", "Read only"), p.ReadOnly, func(v bool) { p.ReadOnly = v }), check(t("自动发现", "Discovery"), p.Discovery, func(v bool) { p.Discovery = v }), check("UDP", p.UDP, func(v bool) { p.UDP = v }))),
		rule(), line(t("路由", "Routing"), choice("Hash", p.Hash, []string{"CRC32", "Murmur3", "Rendezvous"}, func(v string) { p.Hash = v })),
		line(t("压缩", "Compression"), choice("Compression", p.Compression, []string{"none", "Zstd", "Deflate", "Snappy", "LZ4"}, func(v string) { p.Compression = v })),
		inlineButton(button(t("高级设置", "Advanced"), "sliders-horizontal", f.Ghost, func() { a.advanced = !a.advanced; a.redraw() })),
	}
	if a.advanced {
		form = append(form, a.advancedProfileFields()...)
	}
	commands := row(space(), btn(t("测试连接", "Test"), "activity", func() { a.connect(true) }), action(t("保存并连接", "Save & connect"), "arrow-right", func() { a.connect(false) }))
	if a.session != nil {
		commands = commands.WithChildren(btn(t("断开", "Disconnect"), "unplug", func() { a.resetSession(nil); a.info(t("已断开", "Disconnected")); a.redraw() }))
	}
	pane := col(scroll(form...), rule(), commands).Grow(1).Padding(22).Gap(14)
	if len(a.cfg.Profiles) == 0 {
		return pane
	}
	return f.FlexRow(picker, pane)
}

func (a *state) advancedProfileFields() []element {
	t, p := a.tr, &a.profile
	var form []element
	auth := p.Auth
	if auth == "" {
		auth = "None"
	}
	form = append(form, line("TLS", check(t("校验证书与服务器名称", "Verify certificate and server name"), p.TLS, func(v bool) { p.TLS = v; a.redraw() })), line(t("认证", "Authentication"), choice("Auth", auth, []string{"None", "Text", "SASL"}, func(v string) { p.Auth = v; p.Password = ""; a.redraw() })))
	if auth != "None" {
		password := field("Password", t("仅当前会话", "Session only"), &p.Password).ID("password")
		password.Widget.Password = true
		form = append(form, line(t("用户名", "Username"), field("Username", "", &p.User)), line(t("密码", "Password"), password))
		if !p.TLS {
			form = append(form, txt(t("未启用 TLS，凭据将通过明文连接发送。", "TLS is off. Credentials will travel over an unencrypted connection.")))
		}
		if auth == "SASL" {
			form = append(form, txt(t("旧版 SASL 需要兼容的二进制认证服务器。", "Legacy SASL requires a compatible binary authentication server.")))
		}
	}

	form = append(form, label(t("时间单位为秒。Health 设为 0 关闭探测，Threshold 单位为字节。", "Times in seconds. Health 0 disables probing. Threshold in bytes.")))
	for _, names := range [][]string{{"Dial", "Read", "Write"}, {"Max conns", "Max idle", "Lifetime"}, {"Idle time", "Refresh", "Health"}, {"Failures", "Threshold", "Level"}, {"Seed"}} {
		var cells []element
		for _, name := range names {
			cells = append(cells, col(label(name), f.NewInput(f.InputProps{Value: a.fields[name], OnChange: func(s string) { a.fields[name] = s }}).AccessibleName(name).Fluid()).Gap(3).Grow(1).Basis(f.Px(0)))
		}
		form = append(form, row(cells...))
	}
	return form
}

func (a *state) general() element {
	t := a.tr
	mode := a.cfg.Theme
	if mode == "" {
		mode = "system"
	}
	language := "简体中文"
	if a.cfg.Language == "en" {
		language = "English"
	}
	return col(title(t("外观与隐私", "Appearance & privacy")), rule(),
		line(t("外观", "Appearance"), choice("Theme", mode, []string{"system", "light", "dark"}, func(m string) {
			a.cfg.Theme = m
			family := theme(m)
			a.view.FollowSystemTheme(family.Light, family.Dark)
			a.save()
			a.redraw()
		})),
		line(t("语言", "Language"), choice("Language", language, []string{"简体中文", "English"}, func(l string) {
			a.cfg.Language = "zh"
			if l == "English" {
				a.cfg.Language = "en"
			}
			a.installMenu()
			a.save()
			a.redraw()
		})),
		line(t("查询补全", "Suggestions"), check(t("使用本次会话查询过的键", "Use keys from this session"), !a.cfg.NoHistory, func(v bool) {
			a.cfg.NoHistory = !v
			if !v {
				a.history = map[string][]string{}
			}
			a.save()
			a.redraw()
		})),
		row(btn(t("清除历史", "Clear history"), "trash", func() { a.history = map[string][]string{}; a.redraw() }), btn(t("重置布局", "Reset layout"), "panels-top-left", func() { a.cfg.Sidebar = 19; a.hideDetails = false; a.hideSide = false; a.redraw() })),
		rule(), label(t("配置目录", "Configuration directory")), mono(a.dir), row(label("Wails 3.2.0   ·   FluidUI   ·   Memcached"), space(),
			btn(t("字体许可", "Font license"), "file-text", func() { a.navigate("font-license") }))).Padding(28).Gap(18)
}

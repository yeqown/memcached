package ui

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"log"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
	f "github.com/wailsapp/wails/v3/pkg/fluidui"
	"github.com/wailsapp/wails/v3/pkg/fluidui/window"

	"memcached-gui/service"
)

//go:embed fonts/NotoSansSC-UI.ttf
var interfaceFont []byte

//go:embed fonts/OFL.txt
var fontLicense string

type state struct {
	app                                           *application.App
	ui                                            *f.UI
	view                                          *window.View
	logo                                          *f.Bitmap
	dir                                           string
	cfg                                           service.Config
	loadErr                                       error
	session                                       *service.Session
	profile                                       service.Profile
	fields                                        map[string]string
	page, status, key                             string
	failed, busy, advanced, hideSide, hideDetails bool
	job                                           context.CancelFunc
	generation                                    uint64
	redrawPending                                 bool
	focus                                         string
	history                                       map[string][]string
	result                                        *service.Result
	mode, search                                  string
	offset                                        int
	draft                                         draft
	dirty                                         atomic.Bool
	confirm                                       *confirmation
	input                                         string
	batchQuery                                    string
	results                                       []service.Result
	samples                                       []service.Sample
	series                                        map[string][]service.Sample
	paused                                        bool
	metric                                        int
	period                                        string
	browser                                       keyBrowser
	narrow                                        bool
}
type confirmation struct {
	title, body, token string
	proceed            func()
	canSave, mismatch  bool
}

func newState(dir string) *state {
	a := &state{dir: dir, page: "settings", mode: "Text", history: map[string][]string{}, series: map[string][]service.Sample{}, period: "5 min", metric: 2}
	a.cfg, a.loadErr = service.Load(dir)
	if a.cfg.Language == "" && strings.HasPrefix(os.Getenv("LANG"), "en") {
		a.cfg.Language = "en"
	}
	if len(a.cfg.Profiles) > 0 {
		p := a.cfg.Profiles[0]
		for _, v := range a.cfg.Profiles {
			if v.ID == a.cfg.Active {
				p = v
			}
		}
		a.profile = p
	} else {
		a.profile = service.DefaultProfile()
	}
	a.editProfile(a.profile)
	a.status = a.tr("选择或新建连接", "Choose or create a connection")
	if a.loadErr != nil {
		a.fail(a.loadErr)
	}
	return a
}
func (a *state) tr(zh, en string) string {
	if a.cfg.Language == "en" {
		return en
	}
	return zh
}
func Run(appIcon []byte) error {
	dir, err := service.ConfigDir()
	if err != nil {
		return err
	}
	a := newState(dir)
	a.logo, err = f.DecodeBitmap(bytes.NewReader(appIcon))
	if err != nil {
		return err
	}
	ready := make(chan struct{})
	allowClose := func() bool {
		if !a.dirty.Load() {
			return true
		}
		a.ui.Post(func() { a.leave(func() { a.app.Quit() }) })
		return false
	}
	app := application.New(application.Options{Name: "Memcached", Icon: appIcon, Mac: application.MacOptions{ApplicationShouldTerminateAfterLastWindowClosed: true}, ShouldQuit: allowClose})
	a.app = app
	a.installMenu()
	var opts = []window.Option{window.Theme(theme(a.cfg.Theme)), window.WithView(func(v *window.View) {
		// WithView runs after the native view is registered and before the
		// first renderer is created. The same font is reused on DPI changes.
		prepareNativeView()
		v.FontData = interfaceFont
		a.ui = v.UI
		a.view = v
		if a.page == "settings" {
			a.focus = "name"
		}
		a.restoreFocus()
		close(ready)
		v.Layout = a.layout
	})}

	shortcuts := map[string]func(application.Window){}
	for _, key := range []string{"CmdOrCtrl+L", "CmdOrCtrl+S", "CmdOrCtrl+F", "CmdOrCtrl+R", "Escape"} {
		shortcuts[key] = func(application.Window) { a.ui.Post(func() { a.shortcut(key) }) }
	}
	w, h := a.cfg.Width, a.cfg.Height
	if w < 900 || h < 620 {
		w, h = 1280, 800
	}
	win := app.Window.NewFluidUIWindow(application.FluidUIWindowOptions{
		Title: "Memcached", Width: w, Height: h, MinWidth: 900, MinHeight: 620,
		Mac:         application.MacWindow{WindowLevel: application.MacWindowLevelNormal},
		KeyBindings: shortcuts, Content: window.Content(a.root, opts...),
	})
	// Reapply the normal window level if a native host raised it during use.
	win.OnWindowEvent(events.Common.WindowLostFocus, func(*application.WindowEvent) {
		win.SetAlwaysOnTop(false)
	})
	win.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		if !allowClose() {
			e.Cancel()
		}
	})
	ctx, stop := context.WithCancel(context.Background())
	app.OnShutdown(func() {
		stop()
		a.cancel()
		if a.session != nil {
			a.session.Close()
		}
		if a.loadErr == nil {
			if err := a.cfg.Save(a.dir); err != nil {
				log.Print(err)
			}
		}
	})
	go a.sampleLoop(ctx, ready, win)
	return app.Run()
}

func (a *state) layout(w, h int) error {
	collapsed := (w < 1000) != (a.cfg.Width > 0 && a.cfg.Width < 1000)
	a.cfg.Width, a.cfg.Height = w, h
	if collapsed || (w < 1000 && !a.narrow) {
		a.hideSide = w < 1000
	}
	if collapsed || (w < 1080) != a.narrow {
		a.narrow = w < 1080
		a.redraw()
	}
	return nil
}

func (a *state) sampleLoop(ctx context.Context, ready <-chan struct{}, win application.Window) {
	select {
	case <-ready:
	case <-ctx.Done():
		return
	}
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if win.IsVisible() && !win.IsMinimised() {
				a.ui.Post(func() {
					if a.page == "nodes" && !a.paused && !a.busy && a.confirm == nil {
						a.sample()
					}
				})
			}
		}
	}
}

func (a *state) shortcut(key string) {
	if key == "Escape" {
		switch {
		case a.confirm != nil:
			a.confirm = nil
			a.redraw()
		case a.busy:
			a.cancel()
			a.redraw()
		case a.page == "browse":
			a.navigate("nodes")
		case a.page == "font-license":
			a.navigate("general")
		case a.page == "edit":
			a.navigate("data")
		}
		return
	}
	if a.confirm != nil || a.busy {
		return
	}
	switch key {
	case "CmdOrCtrl+L":
		a.navigate("data")
	case "CmdOrCtrl+F":
		switch a.page {
		case "data":
			a.focus = "search"
		case "browse":
			a.focus = "key-filter"
		default:
			return
		}
		a.restoreFocus()
	case "CmdOrCtrl+S":
		if a.page == "edit" && !a.draft.conflict {
			a.saveDraft()
		}
	case "CmdOrCtrl+R":
		a.refresh()
	}
}
func (a *state) root() element { return f.FlexColumn(a.screen()).ID("root").Fill() }

// Restore explicit keyboard targets after rebuilding the tree. Leave the
// native view focused otherwise so it doesn't show a spurious sidebar tooltip.
func (a *state) restoreFocus() {
	id := a.focus
	a.focus = ""
	if id != "" && a.ui.Focus(id) == nil {
		return
	}
	if a.confirm != nil && a.ui.Focused() == "" {
		_ = a.ui.Focus("cancel")
	}
}

func (a *state) redraw() {
	if a.ui == nil || a.redrawPending {
		return
	}
	a.redrawPending = true
	a.ui.Post(func() {
		a.redrawPending = false
		if a.focus == "" {
			switch id := a.ui.Focused(); id {
			case "key", "name", "password", "search", "edit-value", "key-filter":
				a.focus = id
			}
		}
		if err := a.ui.RemoveTree("screen"); err != nil {
			a.ui.ReportError("screen", err)
			return
		}
		if err := a.ui.AddChildTree("root", a.screen()); err != nil {
			a.ui.ReportError("layout", err)
			return
		}
		a.restoreFocus()
	})
}
func (a *state) save() {
	if a.loadErr != nil {
		return
	}
	if err := a.cfg.Save(a.dir); err != nil {
		a.fail(err)
	}
}
func (a *state) info(s string) { a.status = s; a.failed = false }
func (a *state) fail(err error) {
	a.status = err.Error()
	a.failed = true
	if errors.Is(err, service.ErrReadOnly) {
		a.status = a.tr("当前连接为只读", "Read-only connection")
	}
}
func (a *state) cancel() {
	if a.job != nil {
		a.job()
		a.job = nil
	}
	if a.busy {
		if a.page == "edit" {
			a.info(a.tr("已取消等待，已发出的写操作可能生效", "Stopped waiting. Sent writes may still apply."))
		} else {
			a.info(a.tr("已取消等待", "Stopped waiting"))
		}
	}
	a.busy = false
	a.generation++
}

// All state mutations run on the view thread. The worker owns only its
// request snapshot, and a generation protects against late replies.
func task[T any](a *state, run func(context.Context) T, finish func(T), discard func(T)) {
	if a.busy {
		return
	}
	a.busy = true
	a.generation++
	id := a.generation
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	a.job = cancel
	a.redraw()
	go func() {
		defer cancel()
		result := run(ctx)
		if !a.ui.Post(func() {
			if id != a.generation {
				if discard != nil {
					discard(result)
				}
				return
			}
			a.busy = false
			a.job = nil
			finish(result)
			a.redraw()
		}) && discard != nil {
			discard(result)
		}
	}()
}
func (a *state) ask(title, body, token string, proceed func()) {
	a.input = ""
	a.confirm = &confirmation{title: title, body: body, token: token, proceed: proceed}
	a.focus = "cancel"
	a.redraw()
}
func (a *state) leave(fn func()) {
	goNext := func() { a.cancel(); a.dirty.Store(false); a.draft = draft{}; fn() }
	if a.dirty.Load() {
		a.ask(a.tr("放弃未保存的修改？", "Discard unsaved edits?"), a.draft.key, "", goNext)
		a.confirm.canSave = !a.draft.conflict && !a.busy
		return
	}
	goNext()
}
func (a *state) navigate(page string) {
	a.leave(func() {
		if a.session == nil && page != "general" && page != "font-license" {
			page = "settings"
		}
		a.page = page
		if page == "nodes" {
			a.sample()
		}
		if page == "data" {
			a.focus = "key"
		}
		a.redraw()
	})
}
func (a *state) refresh() {
	switch a.page {
	case "nodes":
		a.sample()
	case "browse":
		a.scanKeys()
	case "data":
		a.lookup(a.key)
	default:
		a.redraw()
	}
}
func (a *state) copy(s string) {
	if a.app.Clipboard.SetText(s) {
		a.info(a.tr("已复制", "Copied"))
	} else {
		a.fail(errors.New("clipboard unavailable"))
	}
	a.redraw()
}

// The session and its connection options are immutable to workers.
func (a *state) pins() []string {
	for _, p := range a.cfg.Profiles {
		if p.ID == a.session.Profile.ID {
			return p.Pins
		}
	}
	return nil
}
func (a *state) pin(key string) {
	for i := range a.cfg.Profiles {
		p := &a.cfg.Profiles[i]
		if p.ID != a.session.Profile.ID {
			continue
		}
		if j := slices.Index(p.Pins, key); j >= 0 {
			p.Pins = slices.Delete(p.Pins, j, j+1)
		} else {
			p.Pins = append([]string{key}, p.Pins...)
		}
		if a.profile.ID == p.ID {
			a.profile.Pins = slices.Clone(p.Pins)
		}
		a.save()
		a.redraw()
		return
	}
}

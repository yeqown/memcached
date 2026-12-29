package ui

import (
	"fmt"
	"image/color"
	"math"
	"time"

	f "github.com/wailsapp/wails/v3/pkg/fluidui"

	"memcached-gui/service"
)

func (a *state) sample() {
	if a.session == nil || a.busy {
		return
	}
	task(a, a.session.Sample, func(samples []service.Sample) {
		a.samples = samples
		active := make(map[string][]service.Sample, len(samples))
		for _, x := range samples {
			h := append(a.series[x.Address], x)
			active[x.Address] = h[max(0, len(h)-721):]
		}
		a.series = active
		status := a.tr("每 5 秒采样", "5 second samples")
		if a.paused {
			status = a.tr("采样已暂停", "Sampling paused")
		}
		a.info(time.Now().Format("15:04:05") + "    ·    " + status)
	}, nil)
}

func measure(history []service.Sample, metric int) (float64, bool) {
	if len(history) == 0 {
		return 0, false
	}
	x := history[len(history)-1]
	v := x.Stats
	if v == nil || x.Err != nil {
		return 0, false
	}
	switch metric {
	case 2:
		return float64(v.Bytes) / (1 << 20), true
	case 3:
		return float64(v.CurrItems), true
	}
	if len(history) < 2 {
		return 0, false
	}
	last := history[len(history)-2]
	p := last.Stats
	elapsed := x.At.Sub(last.At).Seconds()
	if p == nil || last.Err != nil || elapsed <= 0 || elapsed > 15 || v.PID != p.PID || v.Uptime < p.Uptime {
		return 0, false
	}
	hits, misses := v.GetHits-p.GetHits, v.GetMisses-p.GetMisses
	if hits < 0 || misses < 0 {
		return 0, false
	}
	switch metric {
	case 0:
		if hits+misses > 0 {
			return 100 * float64(hits) / float64(hits+misses), true
		}
	case 1:
		return float64(hits+misses) / elapsed, true
	case 4:
		if v.Evictions >= p.Evictions {
			return float64(v.Evictions-p.Evictions) / elapsed, true
		}
	}
	return 0, false
}

func seriesColor(i int) color.NRGBA {
	colors := [...]uint32{0x3282ed, 0x0aa57f, 0xe89028, 0x9462e3, 0xe35274, 0x23a4ca, 0x989e32, 0xbf69ac}
	return f.RGB(colors[i%len(colors)])
}

func metricValue(v float64, metric int) string {
	switch metric {
	case 0:
		return fmt.Sprintf("%.1f%%", v)
	case 3:
		return fmt.Sprintf("%.0f", v)
	case 2:
		if v > 0 && v < 0.01 {
			return "<0.01"
		}
	}
	return fmt.Sprintf("%.2f", v)
}

// The table doubles as the legend. Its heading and rows share column widths.
func memberRow(node element, metrics ...element) element {
	cells := []element{node.Width(f.Percent(32))}
	for _, metric := range metrics {
		cells = append(cells, metric.Grow(1).Basis(f.Px(0)))
	}
	return row(cells...).Padding(0, 6)
}

func (a *state) nodes() element {
	t := a.tr
	names := []string{t("命中率", "Hit rate"), t("读取 / 秒", "Reads / s"), t("内存 MiB", "Memory MiB"), t("缓存条目", "Items"), t("驱逐 / 秒", "Evictions / s")}
	var headings, rows []element
	tabs := row().Gap(4)
	for i, name := range names {
		headings = append(headings, label(name))
		tabs = tabs.WithChildren(tab(name, "", a.metric == i, func() { a.metric = i; a.redraw() }))
	}
	for i, m := range a.samples {
		dot := f.FlexColumn().Size(10, 10).Radius(5).NoShrink().Background(f.Solid(seriesColor(i)))
		detail := t("无法连接", "Unavailable")
		if m.Stats != nil {
			detail = fmt.Sprintf("%s   ·   %.2f ms   ·   %d %s", m.Stats.Version, m.Duration.Seconds()*1000, m.Stats.CurrConnections, t("连接", "clients"))
		}
		if m.Excluded {
			detail = t("已隔离", "Excluded") + "   ·   " + detail
		}
		node := row(dot, col(mono(m.Address).WithTooltip(m.Address), label(detail).WithTooltip(detail)).Gap(2).Grow(1).Basis(f.Px(0)))
		var values []element
		if m.Err != nil {
			values = append(values, label(m.Err.Error()).WithTooltip(m.Err.Error()).Color(f.RGB(0xde6243)))
		} else {
			for j := range names {
				text := "—"
				if v, ok := measure(a.series[m.Address], j); ok {
					text = metricValue(v, j)
				}
				values = append(values, mono(text).WithTooltip(text))
			}
		}
		rows = append(rows, memberRow(node, values...).Height(f.Px(52)).NoShrink())
	}
	pause := t("暂停采样", "Pause")
	if a.paused {
		pause = t("继续采样", "Resume")
	}
	head := row(title(t("集群成员", "Cluster members")), label(fmt.Sprint(len(rows))), space(),
		choice("Range", a.period, []string{"5 min", "15 min", "1 h"}, func(s string) { a.period = s; a.redraw() }).Width(f.Px(108)),
		btn(pause, "timer", func() {
			a.paused = !a.paused
			if !a.paused {
				a.sample()
			} else {
				a.info(t("采样已暂停", "Sampling paused"))
			}
			a.redraw()
		}))
	table := scrollColumn(f.FlexColumn(rows...)).Height(f.Px(float64(52 * min(4, max(1, len(rows)))))).Grow(0).NoShrink()
	return col(head, memberRow(label(t("节点", "Node")), headings...), table, rule(), tabs, a.chart(names[a.metric])).Padding(18, 20)
}

type plotPoint struct {
	at    time.Time
	value float64
}

type plotLine struct {
	color  color.NRGBA
	points []plotPoint
}

// Stats are sampled concurrently, with separate timestamps. Keep gaps local
// to each node so an outage or idle interval never becomes a zero reading.
func (a *state) plot() (lines []plotLine, start, end time.Time, peak float64) {
	for _, m := range a.samples {
		if m.At.After(end) {
			end = m.At
		}
	}
	duration := map[string]time.Duration{"5 min": 5 * time.Minute, "15 min": 15 * time.Minute, "1 h": time.Hour}[a.period]
	start = end.Add(-30 * time.Second)
	for n, m := range a.samples {
		h := a.series[m.Address]
		var line *plotLine
		for i, s := range h {
			if end.Sub(s.At) > duration {
				continue
			}
			if s.At.Before(start) {
				start = s.At
			}
			v, ok := measure(h[:i+1], a.metric)
			if !ok {
				line = nil
				continue
			}
			if line == nil || s.At.Sub(h[i-1].At) > 15*time.Second || s.Stats.PID != h[i-1].Stats.PID || s.Stats.Uptime < h[i-1].Stats.Uptime {
				lines = append(lines, plotLine{color: seriesColor(n)})
				line = &lines[len(lines)-1]
			}
			line.points = append(line.points, plotPoint{s.At, v})
			peak = max(peak, v)
		}
	}
	return
}

func (a *state) chart(name string) element {
	lines, start, end, peak := a.plot()
	if len(lines) == 0 {
		msg := a.tr("等待有效采样", "Waiting for samples")
		if a.metric == 0 {
			msg = a.tr("有读取请求后显示命中率", "Hit rate appears after reads")
		}
		return f.FlexColumn(label(msg)).Center().Grow(1)
	}
	if a.metric == 0 {
		peak = 100
	} else if peak == 0 {
		peak = 1
	} else {
		step := math.Pow10(int(math.Floor(math.Log10(peak / 4))))
		if a.metric == 3 {
			step = max(step, 1)
		}
		peak = math.Ceil(peak/(4*step)) * 4 * step
	}
	return f.NewCustom(func(r *f.Renderer, b f.Rect) {
		x, y, w, h := b.X+66, b.Y+14, b.W-99, b.H-44
		if w <= 0 || h <= 0 {
			return
		}
		for i := 0; i <= 4; i++ {
			frac := float64(i) / 4
			gy := y + h*(1-frac)
			r.Fill(f.Rect{X: x, Y: gy, W: w, H: 1}, 0, r.Theme.Border)
			value := fmt.Sprintf("%.4g", peak*frac)
			if a.metric == 0 {
				value += "%"
			}
			r.Text(f.Rect{X: b.X, Y: gy - 10, W: 64, H: 20}, value, 12, 400, r.Theme.MutedForeground, false)
			at := start.Add(end.Sub(start) * time.Duration(i) / 4)
			r.Text(f.Rect{X: x + w*frac - 32, Y: y + h + 8, W: 64, H: 20}, at.Format("15:04:05"), 12, 400, r.Theme.MutedForeground, true)
		}
		for _, line := range lines {
			points := make([][2]float64, len(line.points))
			for i, p := range line.points {
				points[i] = [2]float64{x + w*p.at.Sub(start).Seconds()/end.Sub(start).Seconds(), y + h*(1-p.value/peak)}
			}
			if len(points) > 1 {
				r.Stroke(points, 2, line.color)
			}
			last := points[len(points)-1]
			r.Fill(f.Rect{X: last[0] - 3, Y: last[1] - 3, W: 6, H: 6}, 3, line.color)
		}
	}).AccessibleName(name).ID("node-chart").Grow(1).Fluid()
}

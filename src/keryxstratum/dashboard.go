package keryxstratum

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.uber.org/zap/zapcore"
)

type rgb struct{ r, g, b uint8 }

// Same palette as the official miner's terminal UI.
var (
	colBg     = rgb{0x07, 0x0a, 0x08}
	colPanel  = rgb{0x0d, 0x11, 0x0d}
	colAccent = rgb{0x23, 0xd6, 0x58}
	colText   = rgb{0x6f, 0xd5, 0x83}
	colMuted  = rgb{0x35, 0x44, 0x3a}
	colOK     = rgb{0x2e, 0xe3, 0x58}
	colDim    = rgb{0x4f, 0x9a, 0x60}
	colBright = rgb{0x30, 0xff, 0x67}
	colWarn   = rgb{0xff, 0xbf, 0x3f}
	colErr    = rgb{0xe0, 0x52, 0x52}
)

var truecolor = func() bool {
	c := strings.ToLower(os.Getenv("COLORTERM"))
	return c == "truecolor" || c == "24bit"
}()

func (c rgb) fg() string {
	if truecolor {
		return fmt.Sprintf("\x1b[38;2;%d;%d;%dm", c.r, c.g, c.b)
	}
	return fmt.Sprintf("\x1b[38;5;%dm", ansi256(c))
}

func (c rgb) bgc() string {
	if truecolor {
		return fmt.Sprintf("\x1b[48;2;%d;%d;%dm", c.r, c.g, c.b)
	}
	return fmt.Sprintf("\x1b[48;5;%dm", ansi256(c))
}

func ansi256(c rgb) int {
	q := func(v uint8) int { return (int(v)*5 + 127) / 255 }
	return 16 + 36*q(c.r) + 6*q(c.g) + q(c.b)
}

type seg struct {
	text string
	col  rgb
}

// logRing keeps the most recent console log lines for the dashboard.
type logRing struct {
	mu    sync.Mutex
	lines []logLine
	max   int
}

type logLine struct {
	text string
	col  rgb
}

func newLogRing(max int) *logRing { return &logRing{max: max} }

func (r *logRing) add(text string, col rgb) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, l := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		r.lines = append(r.lines, logLine{l, col})
	}
	if len(r.lines) > r.max {
		r.lines = r.lines[len(r.lines)-r.max:]
	}
}

func (r *logRing) tail(n int) []logLine {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n > len(r.lines) {
		n = len(r.lines)
	}
	return append([]logLine(nil), r.lines[len(r.lines)-n:]...)
}

// Write lets the standard library logger feed the ring.
func (r *logRing) Write(p []byte) (int, error) {
	r.add(time.Now().Format("15:04:05")+" "+strings.TrimSpace(string(p)), colDim)
	return len(p), nil
}

// ringCore is a zap core that renders compact log lines into a logRing.
type ringCore struct {
	zapcore.LevelEnabler
	ring   *logRing
	fields []zapcore.Field
}

var hiddenLogFields = map[string]bool{"component": true, "address": true, "client": true, "client_id": true, "context": true, "server": true}

func (c *ringCore) With(fields []zapcore.Field) zapcore.Core {
	return &ringCore{LevelEnabler: c.LevelEnabler, ring: c.ring, fields: append(append([]zapcore.Field(nil), c.fields...), fields...)}
}

func (c *ringCore) Check(e zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if c.Enabled(e.Level) {
		return ce.AddCore(e, c)
	}
	return ce
}

func (c *ringCore) Write(e zapcore.Entry, fields []zapcore.Field) error {
	enc := zapcore.NewMapObjectEncoder()
	for _, f := range append(append([]zapcore.Field(nil), c.fields...), fields...) {
		f.AddTo(enc)
	}
	keys := make([]string, 0, len(enc.Fields))
	for k := range enc.Fields {
		if !hiddenLogFields[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(e.Time.Format("15:04:05"))
	b.WriteString(" ")
	b.WriteString(fmt.Sprintf("%-5s", strings.ToUpper(e.Level.String())))
	b.WriteString(" ")
	b.WriteString(e.Message)
	for _, k := range keys {
		b.WriteString("  ")
		b.WriteString(k)
		b.WriteString("=")
		b.WriteString(shortValue(enc.Fields[k]))
	}
	col := colText
	switch {
	case e.Level >= zapcore.ErrorLevel:
		col = colErr
	case e.Level == zapcore.WarnLevel:
		col = colWarn
	case strings.Contains(e.Message, "block accepted"):
		col = colBright
	}
	c.ring.add(b.String(), col)
	return nil
}

func (c *ringCore) Sync() error { return nil }

// shortValue shortens hashes and keys to their first 8 hex characters.
func shortValue(v any) string {
	s := fmt.Sprint(v)
	if len(s) >= 40 && isHex(s) {
		return s[:8] + "…"
	}
	if d, ok := v.(time.Duration); ok {
		if d < time.Second {
			return d.Round(time.Millisecond).String()
		}
		return d.Round(100 * time.Millisecond).String()
	}
	return s
}

func isHex(s string) bool {
	for _, r := range s {
		if !strings.ContainsRune("0123456789abcdefABCDEF", r) {
			return false
		}
	}
	return true
}

// inferenceView is the dashboard's copy of the relay state.
type inferenceView struct {
	daa        uint64
	requests   int
	responses  int
	openings   int
	audits     int
	ready      bool
	err        string
	lastID     string
	observed   time.Time
	sent       time.Time
	answered   time.Time
	answeredOK bool
	escrow     escrowView
}

func (s *serviceRelay) view() (inferenceView, bool) {
	if !s.mu.TryLock() {
		return inferenceView{}, false
	}
	defer s.mu.Unlock()
	v := inferenceView{daa: s.daa, requests: len(s.state.Tasks), err: s.err}
	v.ready = !s.lastGood.IsZero() && time.Since(s.lastGood) < 30*time.Second && s.err == ""
	for _, t := range s.state.Tasks {
		if t.Draw != nil {
			v.audits++
		}
	}
	for _, p := range s.state.Pending {
		if p.Kind == "response" {
			v.responses++
		} else {
			v.openings++
		}
	}
	v.escrow = s.escrowViewLocked()
	v.lastID = s.lastRequest
	v.observed, v.sent, v.answered = s.seenAt[s.lastRequest], s.sentAt[s.lastRequest], s.answeredAt[s.lastRequest]
	return v, true
}

type dashboard struct {
	cfg     BridgeConfig
	sh      *shareHandler
	service *serviceRelay
	strikes *strikeMonitor
	ring    *logRing
	start   time.Time
	synced  func() bool
	// netHash returns the network hashrate in GH/s, or 0 when unknown.
	netHash func() float64
	last    inferenceView
	stop    chan struct{}
	done    chan struct{}
}

func newDashboard(cfg BridgeConfig, ring *logRing) *dashboard {
	return &dashboard{cfg: cfg, ring: ring, start: time.Now(), stop: make(chan struct{}), done: make(chan struct{})}
}

func (d *dashboard) Start() {
	enableVirtualTerminal()
	fmt.Fprint(os.Stdout, "\x1b[?1049h\x1b[?25l")
	go func() {
		defer close(d.done)
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			d.draw()
			select {
			case <-d.stop:
				return
			case <-t.C:
			}
		}
	}()
}

// Stop restores the terminal.
func (d *dashboard) Stop() {
	close(d.stop)
	<-d.done
	fmt.Fprint(os.Stdout, "\x1b[0m\x1b[?25h\x1b[?1049l")
}

func formatHashrate(ghs float64) string {
	switch {
	case ghs >= 1000:
		return fmt.Sprintf("%.2f TH/s", ghs/1000)
	case ghs >= 1:
		return fmt.Sprintf("%.2f GH/s", ghs)
	case ghs >= 0.001:
		return fmt.Sprintf("%.2f MH/s", ghs*1000)
	default:
		return fmt.Sprintf("%.2f KH/s", ghs*1e6)
	}
}

func formatAge(d time.Duration) string {
	d = d.Round(time.Second)
	h, m, s := int(d.Hours()), int(d.Minutes())%60, int(d.Seconds())%60
	if h > 0 {
		return fmt.Sprintf("%dh%02dm%02ds", h, m, s)
	}
	if m > 0 {
		return fmt.Sprintf("%dm%02ds", m, s)
	}
	return fmt.Sprintf("%ds", s)
}

func truncateMiddle(s string, max int) string {
	if utf8.RuneCountInString(s) <= max || max < 5 {
		return s
	}
	r := []rune(s)
	keep := (max - 1) / 2
	return string(r[:keep]) + "…" + string(r[len(r)-(max-1-keep):])
}

type workerRow struct {
	name                 string
	rate                 float64
	acc, stale, inv, blk int64
	last, up             time.Duration
}

func (d *dashboard) workers() ([]workerRow, workerRow) {
	d.sh.statsLock.Lock()
	defer d.sh.statsLock.Unlock()
	var rows []workerRow
	total := workerRow{name: "total"}
	for _, v := range d.sh.stats {
		r := workerRow{name: v.WorkerName, rate: GetAverageHashrateGHs(v), acc: v.SharesFound.Load(), stale: v.StaleShares.Load(), inv: v.InvalidShares.Load(), blk: v.BlocksFound.Load(), up: time.Since(v.StartTime)}
		if !v.LastShare.IsZero() {
			r.last = time.Since(v.LastShare)
		}
		total.rate += r.rate
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].name < rows[j].name })
	total.acc, total.stale, total.inv, total.blk = d.sh.overall.SharesFound.Load(), d.sh.overall.StaleShares.Load(), d.sh.overall.InvalidShares.Load(), d.sh.overall.BlocksFound.Load()
	return rows, total
}

// frame accumulates fixed-width colored rows.
type frame struct {
	w    int
	rows []string
}

func (f *frame) line(bg rgb, segs ...seg) {
	var b strings.Builder
	b.WriteString(bg.bgc())
	n := 0
	for _, s := range segs {
		r := []rune(s.text)
		if n+len(r) > f.w {
			r = r[:max(0, f.w-n)]
		}
		b.WriteString(s.col.fg())
		b.WriteString(string(r))
		n += len(r)
	}
	if n < f.w {
		b.WriteString(strings.Repeat(" ", f.w-n))
	}
	f.rows = append(f.rows, b.String())
}

func pad(s string, n int) string {
	if c := utf8.RuneCountInString(s); c < n {
		return s + strings.Repeat(" ", n-c)
	}
	return string([]rune(s)[:n])
}

func metric(label string, value string, col rgb, width int) []seg {
	return []seg{{"  " + pad(label, 18), colDim}, {pad(value, max(0, width-20)), col}}
}

func (d *dashboard) draw() {
	w, h := terminalSize()
	if w < 60 || h < 16 {
		return
	}
	if v, ok := d.service.view(); ok {
		d.last = v
	}
	inf := d.last
	rows, total := d.workers()
	standing := d.strikes.snapshot()
	synced := d.synced == nil || d.synced()
	var network float64
	if d.netHash != nil {
		network = d.netHash()
	}
	netText, shareText := "--", "--"
	if network > 0 {
		netText = formatHashrate(network)
		shareText = fmt.Sprintf("%.3f %%", 100*total.rate/network)
	}

	f := &frame{w: w}
	nodeText, nodeCol := "Synced", colOK
	if !synced {
		nodeText, nodeCol = "Not Synced", colWarn
	}
	strikeText, strikeCol := "--", colMuted
	if standing.Available {
		strikeText, strikeCol = fmt.Sprintf("%d/%d", standing.ConsecutiveMisses, standing.LifetimeStrikes), colOK
		if standing.ConsecutiveMisses > 0 {
			strikeCol = colWarn
		}
		if standing.SuspendedUntilDAA > inf.daa {
			strikeText, strikeCol = "SUSPENDED", colErr
		}
	}
	serviceText, serviceCol := "Ready", colOK
	if !inf.ready {
		serviceText, serviceCol = "Waiting", colWarn
	}
	right := fmt.Sprintf("Stratum %s  │  %s ", d.cfg.StratumPort, time.Now().Format("15:04:05"))
	left := []seg{
		{" Keryx Stratum Bridge " + version + " ", colAccent},
		{"│ ", colMuted}, {formatHashrate(total.rate) + "  ", colOK},
		{"│ Net ", colMuted}, {netText + "  ", colText},
		{"│ Node ", colMuted}, {nodeText + "  ", nodeCol},
		{"│ AI ", colMuted}, {serviceText + "  ", serviceCol},
		{"│ Strike ", colMuted}, {strikeText + "  ", strikeCol},
		{"│ ", colMuted}, {d.cfg.Network, colText},
	}
	used := 0
	for _, s := range left {
		used += utf8.RuneCountInString(s.text)
	}
	if gap := w - used - utf8.RuneCountInString(right); gap > 0 {
		left = append(left, seg{strings.Repeat(" ", gap), colMuted}, seg{right, colMuted})
	}
	f.line(colPanel, left...)
	f.line(colBg)

	leftW := (w - 1) * 43 / 100
	rightW := w - leftW - 1
	var lcol, rcol [][]seg
	header := func(title string, width int) []seg {
		return []seg{{" " + title + " ", colAccent}, {strings.Repeat("─", max(0, width-utf8.RuneCountInString(title)-2)), colMuted}}
	}
	lcol = append(lcol, header("BRIDGE", leftW))
	lcol = append(lcol, metric("Hashrate", formatHashrate(total.rate), colOK, leftW))
	lcol = append(lcol, metric("Network hashrate", netText, colText, leftW))
	lcol = append(lcol, metric("Network share", shareText, colText, leftW))
	lcol = append(lcol, metric("Shares A/S/I", fmt.Sprintf("%d / %d / %d", total.acc, total.stale, total.inv), colText, leftW))
	lcol = append(lcol, metric("Blocks", fmt.Sprint(total.blk), colBright, leftW))
	lcol = append(lcol, metric("Uptime", formatAge(time.Since(d.start)), colText, leftW))
	lcol = append(lcol, metric("Virtual DAA", fmt.Sprint(inf.daa), colText, leftW))
	lcol = append(lcol, metric("Payout", truncateMiddle(d.cfg.PayoutAddress, max(10, leftW-22)), colText, leftW))
	lcol = append(lcol, metric("Escrow key", truncateMiddle(standing.EscrowKey, 19), colText, leftW))
	lcol = append(lcol, []seg{})
	lcol = append(lcol, header("SERVICE", leftW))
	burnCol := colText
	if standing.PendingBurns > 0 {
		burnCol = colWarn
	}
	if standing.Available {
		lcol = append(lcol, metric("Strikes", fmt.Sprintf("%d consecutive / %d lifetime", standing.ConsecutiveMisses, standing.LifetimeStrikes), strikeCol, leftW))
		lcol = append(lcol, metric("Pending burns", fmt.Sprintf("%d (%s sompi)", standing.PendingBurns, standing.BurnedSompi), burnCol, leftW))
	} else {
		lcol = append(lcol, metric("Strikes", "unavailable", colWarn, leftW))
	}
	lcol = append(lcol, metric("Escrow locked", fmt.Sprintf("%.2f KRX (%d outputs, %d mature)", float64(inf.escrow.lockedSompi)/1e8, inf.escrow.tracked, inf.escrow.mature), colText, leftW))
	lcol = append(lcol, metric("Escrow claimed", fmt.Sprintf("%.2f KRX (%d in flight)", float64(inf.escrow.claimedSompi)/1e8, inf.escrow.inFlight), colText, leftW))
	lcol = append(lcol, metric("Requests kept", fmt.Sprint(inf.requests), colText, leftW))
	lcol = append(lcol, metric("Audits open", fmt.Sprint(inf.audits), colText, leftW))
	lcol = append(lcol, metric("Unconfirmed tx", fmt.Sprintf("%d answers / %d openings", inf.responses, inf.openings), colText, leftW))
	if inf.lastID != "" {
		lcol = append(lcol, metric("Last request", inf.lastID[:min(8, len(inf.lastID))]+"…", colText, leftW))
		timing := "waiting for a worker"
		col := colWarn
		if !inf.sent.IsZero() {
			timing = fmt.Sprintf("sent +%.1fs", inf.sent.Sub(inf.observed).Seconds())
			if !inf.answered.IsZero() {
				timing += fmt.Sprintf(" · answered +%.1fs", inf.answered.Sub(inf.observed).Seconds())
				col = colOK
			}
		}
		lcol = append(lcol, metric("  timing", timing, col, leftW))
	}
	if inf.err != "" {
		lcol = append(lcol, metric("Service error", inf.err, colErr, leftW))
	}

	rcol = append(rcol, header("WORKERS", rightW))
	rcol = append(rcol, []seg{{"  " + pad("Worker", 14) + pad("Hashrate", 13) + pad("A/S/I", 14) + pad("Blocks", 8) + pad("Last", 8) + "Uptime", colDim}})
	if len(rows) == 0 {
		rcol = append(rcol, []seg{{"  no worker has submitted a share yet", colMuted}})
	}
	for _, r := range rows {
		last := "--"
		lastCol := colMuted
		if r.last > 0 {
			last, lastCol = formatAge(r.last), colText
			if r.last > 2*time.Minute {
				lastCol = colWarn
			}
		}
		rcol = append(rcol, []seg{
			{"  " + pad(r.name, 14), colText},
			{pad(formatHashrate(r.rate), 13), colOK},
			{pad(fmt.Sprintf("%d/%d/%d", r.acc, r.stale, r.inv), 14), colText},
			{pad(fmt.Sprint(r.blk), 8), colBright},
			{pad(last, 8), lastCol},
			{formatAge(r.up), colText},
		})
	}

	body := max(len(lcol), len(rcol))
	logRows := h - 2 - body - 2
	if logRows < 4 {
		body = max(0, h-2-2-4)
		logRows = 4
	}
	for i := 0; i < body; i++ {
		var segs []seg
		var l, r []seg
		if i < len(lcol) {
			l = lcol[i]
		}
		if i < len(rcol) {
			r = rcol[i]
		}
		n := 0
		for _, s := range l {
			t := []rune(s.text)
			if n+len(t) > leftW {
				t = t[:max(0, leftW-n)]
			}
			segs = append(segs, seg{string(t), s.col})
			n += len(t)
		}
		segs = append(segs, seg{strings.Repeat(" ", max(0, leftW-n)), colBg}, seg{"│", colMuted})
		segs = append(segs, r...)
		f.line(colBg, segs...)
	}
	f.line(colBg, header("LOGS", w)...)
	lines := d.ring.tail(logRows)
	for i := 0; i < logRows; i++ {
		if i < len(lines) {
			f.line(colBg, seg{" " + lines[i].text, lines[i].col})
		} else {
			f.line(colBg)
		}
	}
	var out strings.Builder
	out.WriteString("\x1b[H")
	for i, r := range f.rows {
		if i >= h {
			break
		}
		out.WriteString(r)
		if i < len(f.rows)-1 && i < h-1 {
			out.WriteString("\r\n")
		}
	}
	out.WriteString("\x1b[0m")
	os.Stdout.WriteString(out.String())
}

package main

import (
	"context"
	_ "embed"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

// thread 是一条 Codex 线程的状态快照。
type thread struct {
	ID         string  `json:"thread_id"`
	Title      string  `json:"title"`
	Cwd        string  `json:"cwd"`
	Status     string  `json:"status"`
	Reason     string  `json:"reason"`
	ErrorCode  string  `json:"error_code"`
	ErrorMsg   string  `json:"error_msg"`
	Mtime      float64 `json:"mtime"`
	UpdatedAt  string  `json:"updated_at"`
	WriterBusy bool    `json:"writer_busy"`
	Resumable  bool    `json:"resumable"`
	RetryAt    string  `json:"retry_at"`
	Enabled    bool    `json:"enabled"`
}

type snapshot struct {
	Threads     []thread `json:"threads"`
	LastRun     string   `json:"last_run"`
	GeneratedAt string   `json:"generated_at"`
}

// app 是窗口的状态：线程快照、正在 resume 的线程、巡检间隔选择、最后一条操作提示。
type app struct {
	snap     *ui.Async[snapshot]
	resuming *ui.Signal[string]
	notice   *ui.Signal[string]
	interval *ui.Signal[string] // 巡检间隔，值是下拉框里的标签
	options  []string

	openAtLogin      *ui.Signal[bool]
	background       *ui.Signal[bool]
	openAtLoginSaved bool
	backgroundSaved  bool
	loginBusy        bool
	threadOn         map[string]*ui.Signal[bool]
	threadSaved      map[string]bool
	win              *mygo.Window
	tray             *mygo.Tray
	quitting         bool

	outputOpen *ui.Signal[bool]
	output     *ui.Signal[outputState]
	outputSeq  int
	outputBusy bool
}

const outputAutoRefreshInterval = 3 * time.Second

// outputState 是「查看输出」弹窗的内容。
type outputState struct {
	Title   string
	Loading bool
	Err     string
	threadOutput
}

//go:embed resources/tray.png
var trayIcon []byte

// 巡检间隔预设（分钟）。
var intervalPresets = []float64{5, 10, 15, 30, 60, 120}

func intervalLabel(minutes float64) string {
	switch minutes {
	case 60:
		return "1 小时"
	case 120:
		return "2 小时"
	}
	if minutes == float64(int(minutes)) {
		return fmt.Sprintf("%d 分钟", int(minutes))
	}
	return fmt.Sprintf("%.1f 分钟", minutes)
}

func labelMinutes(label string) (float64, bool) {
	label = strings.TrimSpace(label)
	var v float64
	switch {
	case strings.HasSuffix(label, "小时"):
		if _, err := fmt.Sscanf(label, "%g", &v); err != nil {
			return 0, false
		}
		return v * 60, true
	case strings.HasSuffix(label, "分钟"):
		if _, err := fmt.Sscanf(label, "%g", &v); err != nil {
			return 0, false
		}
		return v, true
	}
	return 0, false
}

func newApp() *app {
	cfg := loadConfig()
	cur := cfg.IntervalMinutes
	labels := make([]string, 0, len(intervalPresets)+1)
	seen := false
	for _, m := range intervalPresets {
		if m == cur {
			seen = true
		}
		labels = append(labels, intervalLabel(m))
	}
	if !seen && cur > 0 {
		labels = append(labels, intervalLabel(cur))
	}
	return &app{
		resuming:         ui.NewSignal(""),
		notice:           ui.NewSignal(""),
		interval:         ui.NewSignal(intervalLabel(cur)),
		options:          labels,
		openAtLogin:      ui.NewSignal(cfg.OpenAtLogin),
		background:       ui.NewSignal(cfg.RunInBackground),
		openAtLoginSaved: cfg.OpenAtLogin,
		backgroundSaved:  cfg.RunInBackground,
		threadOn:         map[string]*ui.Signal[bool]{},
		threadSaved:      map[string]bool{},
		outputOpen:       ui.NewSignal(false),
		output:           ui.NewSignalFunc(outputState{}, nil),
	}
}

// threadEnabledSignal 返回某个线程的「自动守护」开关；同一线程跨快照刷新复用同一个信号。
func (a *app) threadEnabledSignal(id string, initial bool) *ui.Signal[bool] {
	if sig, ok := a.threadOn[id]; ok {
		return sig
	}
	sig := ui.NewSignal(initial)
	a.threadOn[id] = sig
	a.threadSaved[id] = initial
	return sig
}

var (
	page   = s.Of(s.Width(s.Fill), s.Height(s.Fill), s.Padding(16), s.Gap(12))
	header = s.Of(s.Width(s.Fill), s.Align(s.Center), s.Gap(8))
	title  = s.Of(s.FontSize(20), s.FontWeight(s.Bold))
	muted  = s.TextColor(s.Palette.TextMuted)
	card   = s.Of(
		s.Width(s.Fill), s.Padding(12), s.Gap(6),
		s.Radius(10), s.Background(s.Palette.Surface),
		s.BorderWidth(1), s.BorderColor(s.Palette.Border),
	)
)

func codexBin() string {
	if p := os.Getenv("CODEX_BIN"); p != "" {
		return p
	}
	if p, err := exec.LookPath("codex"); err == nil {
		return p
	}
	for _, c := range []string{"/opt/homebrew/bin/codex", "/usr/local/bin/codex"} {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	return "codex"
}

func statusLabel(t thread) string {
	switch t.Status {
	case "ok":
		return "正常"
	case "failed":
		return "任务失败"
	case "incomplete":
		return "流处理失败"
	case "aborted":
		return "中断"
	case "running":
		return "运行中"
	default:
		return t.Status
	}
}

func statusColor(t thread) s.Color {
	switch t.Status {
	case "failed", "aborted":
		return s.Palette.Danger
	case "incomplete":
		return s.Palette.Warning
	case "running":
		return s.Palette.Accent
	default:
		return s.Palette.Success
	}
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func titleOf(t thread) string {
	if t.Title != "" {
		return t.Title
	}
	return "(未命名线程)"
}

func orDash(v string) string {
	if v == "" {
		return "—"
	}
	return v
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) == 0 {
		return ""
	}
	return lines[len(lines)-1]
}

// isNumberLike 判断一行是不是纯数字（如 codex 结尾打印的 token 数 "804,988"）。
func isNumberLike(s string) bool {
	digits := 0
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			digits++
		case r == ',' || r == '.' || r == '_' || r == ' ':
		default:
			return false
		}
	}
	return digits > 0
}

// friendlyError 把 codex 的英文报错说成人话。
func friendlyError(detail string) string {
	low := strings.ToLower(detail)
	switch {
	case strings.Contains(low, "usage limit"):
		if i := strings.Index(low, "try again at "); i >= 0 {
			rest := strings.TrimSuffix(strings.TrimSpace(detail[i+len("try again at "):]), ".")
			return "用量上限已用尽，需等到 " + rest + " 之后再试"
		}
		return "用量上限已用尽"
	case strings.Contains(low, "already has an active writer"):
		return "线程正被 Codex 客户端占用，关掉那个会话后再试"
	case strings.Contains(low, "response_stream_disconnected"), strings.Contains(low, "stream disconnected"):
		return "响应流中断"
	}
	return detail
}

// resumeErrorDetail 从 `codex exec resume` 的输出里挑出真正的报错，
// 而不是最后一行 —— 最后一行常是 token 统计（比如 "804,988"）。
func resumeErrorDetail(out string) string {
	lines := strings.Split(out, "\n")
	detail := ""
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if t == "" {
			continue
		}
		if strings.HasPrefix(strings.ToLower(t), "error:") {
			detail = strings.TrimSpace(t[len("error:"):])
		}
	}
	if detail == "" {
		for i := len(lines) - 1; i >= 0; i-- {
			t := strings.TrimSpace(lines[i])
			if t == "" || isNumberLike(t) {
				continue
			}
			detail = t
			break
		}
	}
	if detail == "" {
		return ""
	}
	return friendlyError(detail)
}

// retryLabelText 把 state 里的 retry_at（2026-12-27T01:20）显示成 "12-27 01:20"。
func retryLabelText(iso string) string {
	if iso == "" {
		return ""
	}
	t, err := time.Parse("2006-01-02T15:04", iso)
	if err != nil {
		return iso
	}
	return t.Format("01-02 15:04")
}

// threadReason 是卡片上显示的失败原因：已知错误码换成中文描述，其他保持原样。
func threadReason(t thread) string {
	if t.ErrorMsg != "" {
		if f := friendlyError(t.ErrorMsg); f != t.ErrorMsg {
			return f
		}
	}
	return t.Reason
}

// threadCard 是一条线程的卡片：标题、状态、失败原因，失败时给一个「继续」按钮。
func threadCard(t thread, a *app) {
	c := ui.Current()
	enabled := a.threadEnabledSignal(t.ID, t.Enabled)
	ui.Watch(enabled.Get, func(v, _ bool) { a.changeThreadEnabled(c, t.ID, enabled, v) })
	ui.Column().Style(card).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Text(titleOf(t)).Style(s.FontSize(14), s.FontWeight(s.Bold), s.Grow(1))
			ui.Text(statusLabel(t)).Style(s.FontSize(12), s.FontWeight(s.Bold), s.TextColor(statusColor(t)))
		})
		ui.Text(t.ID).Style(s.FontSize(11), muted)
		ui.Text(func() string {
			parts := []string{}
			if t.UpdatedAt != "" {
				parts = append(parts, "更新于 "+t.UpdatedAt)
			}
			if t.Cwd != "" {
				parts = append(parts, t.Cwd)
			}
			return strings.Join(parts, " · ")
		}).Style(s.FontSize(11), muted)
		if reason := threadReason(t); reason != "" {
			ui.Text(reason).Style(s.FontSize(12), muted)
		}
		if when := retryLabelText(t.RetryAt); when != "" {
			ui.Show(func() bool { return enabled.Get() }, func() {
				ui.Text("已按报错提示排定 "+when+" 自动重试").Style(s.FontSize(11), s.TextColor(s.Palette.Accent))
			})
		}
		ui.Show(func() bool { return !enabled.Get() }, func() {
			ui.Text("自动守护已关闭：daemon 不会自动处理这个会话").Style(s.FontSize(11), muted)
		})
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Switch(enabled, "自动守护")
			ui.Button("查看输出").OnClick(func() { a.showOutput(t) })
			if t.Resumable {
				ui.PrimaryButton(func() string {
					if a.resuming.Get() == t.ID {
						return "继续中…"
					}
					return "继续"
				}).Disabled(func() bool { return t.WriterBusy || a.resuming.Get() != "" }).
					OnClick(func() { a.resume(t) })
			}
			if hint := lockHint(t); hint != "" {
				ui.Text(hint).Style(s.FontSize(11), s.TextColor(s.Palette.Warning))
			} else if t.Resumable {
				ui.Text("会执行 codex exec resume "+shortID(t.ID)+" \"继续\"").
					Style(s.FontSize(11), muted)
			}
		})
	})
}

// lockHint 是 writer lock 的提示文字。只在「线程没在跑、但被 Codex 客户端占着」时才有意义：
// 我们自己的 resume 进程（codex exec resume）也会持有这把锁，那时线程状态是「运行中」，
// 属于正常情况，不该提示占用。
func lockHint(t thread) string {
	if !t.WriterBusy || t.Status == "running" {
		return ""
	}
	return "线程被 Codex 客户端占着（writer lock），关掉那个会话后才能 resume"
}

// resume 在后台跑一次 resume，完成后刷新快照。
func (a *app) resume(t thread) {
	if a.resuming.Peek() != "" {
		return
	}
	c := ui.Current()
	a.resuming.Set(t.ID)
	a.notice.Set("正在向 " + shortID(t.ID) + " 发送「继续」…")
	go func() {
		rc, out := runResume(t, loadConfig())
		c.Post(func() {
			a.resuming.Set("")
			var msg string
			if rc != 0 {
				detail := resumeErrorDetail(out)
				if detail == "" {
					detail = fmt.Sprintf("退出码 %d", rc)
				}
				msg = "继续 " + shortID(t.ID) + " 失败：" + detail
			} else {
				msg = "已向 " + shortID(t.ID) + " 发送「继续」"
			}
			a.notice.Set(msg)
			c.Toast(msg)
			if a.snap != nil {
				ui.Refresh(a.snap)
			}
		})
	}()
}

// showOutput 打开「查看输出」弹窗，在后台读 rollout 文件。
func (a *app) showOutput(t thread) {
	c := ui.Current()
	title := titleOf(t)
	a.outputSeq++
	a.outputBusy = true
	a.output.Set(outputState{
		Title:        title,
		Loading:      true,
		threadOutput: threadOutput{ThreadID: t.ID},
	})
	a.outputOpen.Set(true)
	a.loadOutputAsync(c, t.ID, title, a.outputSeq, true)
}

// loadOutputAsync 在后台读 rollout；initial 为 false 时静默刷新，失败也保留已有内容。
func (a *app) loadOutputAsync(c *ui.Context, id, title string, seq int, initial bool) {
	prev := a.output.Peek()
	go func() {
		out, err := loadThreadOutput(id, outputLimit)
		c.Post(func() {
			if seq != a.outputSeq {
				return
			}
			a.outputBusy = false
			if err != nil {
				if !initial && len(prev.Entries) > 0 {
					st := prev
					st.Loading = false
					st.Err = "刷新失败: " + err.Error()
					a.output.Set(st)
					return
				}
				a.output.Set(outputState{Title: title, Err: "读取会话输出失败: " + err.Error(), threadOutput: out})
				return
			}
			a.output.Set(outputState{Title: title, threadOutput: out})
		})
	}()
}

// reloadOutput 重新读取当前弹窗里显示的会话。
func (a *app) reloadOutput(c *ui.Context) {
	st := a.output.Peek()
	if st.ThreadID == "" {
		return
	}
	a.outputSeq++
	a.outputBusy = true
	a.loadOutputAsync(c, st.ThreadID, st.Title, a.outputSeq, false)
}

// outputRefreshLoop 弹窗打开时每 3 秒静默刷新一次会话输出。
func (a *app) outputRefreshLoop(c *ui.Context) {
	var tick func()
	tick = func() {
		c.After(outputAutoRefreshInterval, func() {
			if a.outputOpen.Peek() && !a.outputBusy {
				a.reloadOutput(c)
			}
			tick()
		})
	}
	tick()
}

// outputDialog 是「查看输出」弹窗：最近的消息、回合事件，文本可选中复制。
func outputDialog(a *app) {
	c := ui.Current()
	a.outputRefreshLoop(c)
	ui.Dialog(a.outputOpen, func(panel ui.Element) {
		panel.Label("会话输出")
		panel.Style(s.Width(760), s.MaxWidth(760), s.Height(560), s.MaxHeight(560))
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Text(func() string {
				st := a.output.Get()
				if st.Title != "" {
					return "会话输出 · " + st.Title
				}
				return "会话输出"
			}).Style(s.FontSize(16), s.FontWeight(s.Bold), s.Grow(1))
			ui.Button("刷新").OnClick(func() { a.reloadOutput(c) })
			ui.PrimaryButton("关闭").OnClick(func() { a.outputOpen.Set(false) })
		})
		ui.Text(func() string {
			st := a.output.Get()
			if st.Loading {
				return "正在读取会话输出…"
			}
			if st.Err != "" {
				return st.Err
			}
			parts := []string{}
			if st.Path != "" {
				parts = append(parts, "来源: "+st.Path)
			}
			if st.Total > len(st.Entries) {
				parts = append(parts, fmt.Sprintf("显示最近 %d 条（共 %d 条）", len(st.Entries), st.Total))
			}
			parts = append(parts, fmt.Sprintf("每 %d 秒自动刷新", int(outputAutoRefreshInterval/time.Second)))
			return strings.Join(parts, " · ")
		}).Style(s.FontSize(11), muted)
		ui.Show(func() bool {
			st := a.output.Get()
			return !st.Loading && st.Err == "" && len(st.Entries) == 0
		}, func() {
			ui.Text("这个会话还没有可显示的消息").Style(muted)
		})
		ui.ScrollView().Style(s.Grow(1), s.Width(s.Fill)).Children(func() {
			ui.Column().Selectable().Style(s.Width(s.Fill), s.Gap(12)).Children(func() {
				ui.For(func() []outputEntry { return a.output.Get().Entries },
					func(e outputEntry) string { return e.Key },
					func(e outputEntry) { outputEntryView(e) })
			})
		})
	})
}

func outputEntryView(e outputEntry) {
	if e.Kind == "command" {
		commandEntryView(e)
		return
	}
	roleColor := s.Palette.TextMuted
	switch e.Kind {
	case "assistant":
		roleColor = s.Palette.Accent
	case "command":
		roleColor = s.Palette.Success
	case "event":
		roleColor = s.Palette.Warning
	}
	ui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			ui.Text(e.Role).Style(s.FontSize(12), s.FontWeight(s.Bold), s.TextColor(roleColor)).Unselectable()
			if e.Time != "" {
				ui.Text(e.Time).Style(s.FontSize(11), muted).Unselectable()
			}
		})
		ui.Text(e.Text).Style(s.FontSize(13), s.LineHeight(1.45), s.BreakAll(true))
	})
}

// commandSummaryLabel 是折叠状态下显示的一行摘要，类似 Codex 客户端的「已运行 …」。
func commandSummaryLabel(e outputEntry) string {
	cmd := strings.Join(strings.Fields(e.Command), " ")
	switch e.Status {
	case "已完成":
		return "已运行 " + cmd
	case "失败":
		return "运行失败 " + cmd
	case "进行中":
		return "正在运行 " + cmd
	default:
		return "执行 " + cmd
	}
}

// commandEntryView 把执行记录做成默认折叠的 disclosure，展开后显示命令、状态、用时和输出。
func commandEntryView(e outputEntry) {
	open := ui.NewSignal(false)
	ui.Collapsible(commandSummaryLabel(e), open, func() {
		ui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
			meta := e.Meta
			if e.Time != "" {
				if meta != "" {
					meta += " · "
				}
				meta += e.Time
			}
			if meta != "" {
				color := s.Palette.TextMuted
				if e.Status == "失败" {
					color = s.Palette.Danger
				}
				ui.Text(meta).Style(s.FontSize(11), s.TextColor(color)).Unselectable()
			}
			ui.Text("$ "+e.Command).Style(s.FontSize(12), s.LineHeight(1.4), s.BreakAll(true))
			if e.Output != "" {
				ui.Text(e.Output).Style(s.FontSize(12), s.LineHeight(1.4), s.BreakAll(true), s.TextColor(s.Palette.TextMuted))
			} else {
				ui.Text("(无输出)").Style(s.FontSize(11), muted).Unselectable()
			}
		})
	})
}

// changeThreadEnabled 切换某个线程的自动守护开关：写进 config.json，daemon 下一轮生效。
func (a *app) changeThreadEnabled(c *ui.Context, id string, sig *ui.Signal[bool], enabled bool) {
	if enabled == a.threadSaved[id] {
		return
	}
	if err := setThreadEnabled(id, enabled); err != nil {
		sig.Set(a.threadSaved[id])
		msg := "切换自动守护失败: " + err.Error()
		a.notice.Set(msg)
		c.Toast(msg)
		return
	}
	a.threadSaved[id] = enabled
	msg := "已开启 " + shortID(id) + " 的自动守护"
	if !enabled {
		msg = "已关闭 " + shortID(id) + " 的自动守护"
	}
	a.notice.Set(msg)
	c.Toast(msg)
	if a.snap != nil {
		ui.Refresh(a.snap)
	}
}

// changeOpenAtLogin 切换开机自启：先向系统注册/注销登录项，成功后再写配置。
func (a *app) changeOpenAtLogin(c *ui.Context, enabled bool) {
	if enabled == a.openAtLoginSaved {
		return
	}
	if a.loginBusy {
		a.openAtLogin.Set(a.openAtLoginSaved)
		return
	}
	a.loginBusy = true
	prev := a.openAtLoginSaved
	go func() {
		err := mygo.App.SetOpenAtLogin(enabled)
		if err == nil {
			err = setOpenAtLogin(enabled)
		}
		c.Post(func() {
			a.loginBusy = false
			if err != nil {
				a.openAtLogin.Set(prev)
				msg := "设置开机自启失败: " + err.Error()
				a.notice.Set(msg)
				c.Toast(msg)
				return
			}
			a.openAtLoginSaved = enabled
			msg := "已开启开机自启"
			if !enabled {
				msg = "已关闭开机自启"
			}
			a.notice.Set(msg)
			c.Toast(msg)
		})
	}()
}

// changeBackground 切换后台执行：写配置并立即创建/移除托盘图标。
func (a *app) changeBackground(c *ui.Context, enabled bool) {
	if enabled == a.backgroundSaved {
		return
	}
	if err := setRunInBackground(enabled); err != nil {
		a.background.Set(a.backgroundSaved)
		msg := "改后台执行设置失败: " + err.Error()
		a.notice.Set(msg)
		c.Toast(msg)
		return
	}
	a.backgroundSaved = enabled
	a.applyBackgroundMode(enabled)
	msg := "已开启后台执行：关闭窗口后仍在后台运行"
	if !enabled {
		msg = "已关闭后台执行：关闭窗口会退出程序"
	}
	a.notice.Set(msg)
	c.Toast(msg)
}

// applyBackgroundMode 按设置创建/移除托盘图标。只在主线程调用。
func (a *app) applyBackgroundMode(on bool) {
	if a.win == nil {
		return
	}
	if !on {
		if a.tray != nil {
			a.tray.Destroy()
			a.tray = nil
		}
		return
	}
	a.ensureTray()
}

// ensureTray 创建托盘图标：显示主窗口 / 退出。只在主线程调用。
func (a *app) ensureTray() {
	if a.tray != nil || a.win == nil {
		return
	}
	tray, err := mygo.NewTray(mygo.TrayOptions{
		ID:             "codex-watchdog",
		Icon:           trayIcon,
		IconIsTemplate: true,
		ToolTip:        "Codex 守护",
		Menu: mygo.NewMenu([]*mygo.MenuItem{
			{Label: "显示主窗口", Click: func(*mygo.MenuItem, *mygo.Window) { a.showWindow() }},
			{Label: "退出", Click: func(*mygo.MenuItem, *mygo.Window) { mygo.App.Quit() }},
		}),
	})
	if err != nil {
		log.Printf("创建托盘图标失败: %v", err)
		return
	}
	a.tray = tray
}

// showWindow 显示并聚焦主窗口。只在主线程调用。
func (a *app) showWindow() {
	if a.win == nil {
		return
	}
	a.win.Show()
	a.win.Focus()
}

// changeInterval 用户在下拉框里换了巡检间隔：写配置并刷新。
func (a *app) changeInterval(c *ui.Context, label string) {
	minutes, ok := labelMinutes(label)
	if !ok {
		return
	}
	a.notice.Set("正在把巡检间隔改成 " + label + "…")
	go func() {
		err := setInterval(minutes)
		c.Post(func() {
			var msg string
			if err != nil {
				msg = "改巡检间隔失败: " + err.Error()
			} else {
				msg = "巡检间隔已改为 " + label
			}
			a.notice.Set(msg)
			c.Toast(msg)
			if a.snap != nil {
				ui.Refresh(a.snap)
			}
		})
	}()
}

// settingsRow 是全局选项：开机自启、后台执行。
func settingsRow(a *app) {
	c := ui.Current()
	// 开关的第一次 apply 与已保存状态相同，会被 handler 跳过。
	ui.Watch(a.openAtLogin.Get, func(v, _ bool) { a.changeOpenAtLogin(c, v) })
	ui.Watch(a.background.Get, func(v, _ bool) { a.changeBackground(c, v) })
	ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(12)).Children(func() {
		ui.Checkbox(a.openAtLogin, "开机自启")
		ui.Checkbox(a.background, "后台执行")
		ui.Text("后台执行：关闭窗口后继续运行，菜单栏图标可重新打开或退出").Style(s.FontSize(11), muted)
	})
}

func (a *app) view() {
	c := ui.Current()
	a.snap = ui.NewAsync[struct{}, snapshot](nil, func(_ context.Context, _ struct{}) (snapshot, error) {
		return buildSnapshot(listLimit), nil
	})
	a.snapRefreshLoop(c)

	// 用户改了巡检间隔（下拉框第一次 apply 时 prev 为空，跳过）。
	ui.Watch(a.interval.Get, func(label, prev string) {
		if prev == "" || label == prev {
			return
		}
		a.changeInterval(c, label)
	})
	ui.Column().Style(page).Children(func() {
		ui.Row().Style(header).Children(func() {
			ui.Text("Codex 守护").Style(title)
			ui.Spacer()
			ui.Text("巡检间隔").Style(s.FontSize(12), muted)
			ui.Select(a.interval, a.options).Label("巡检间隔")
			ui.Text(func() string {
				if v := a.notice.Get(); v != "" {
					return v
				}
				return "每 15 秒自动刷新"
			}).Style(s.FontSize(12), muted)
			ui.Button("刷新").OnClick(func() { ui.Refresh(a.snap) })
		})

		settingsRow(a)

		ui.Errored(func(err error, reset func()) {
			ui.Row().Style(s.Align(s.Center), s.Gap(8)).Children(func() {
				ui.Text("读取失败: " + err.Error()).Style(s.TextColor(s.Palette.Danger))
				ui.Button("重试").OnClick(reset)
			})
		}, func() {
			ui.Loading(func() {
				ui.Text("正在读取最近的线程…").Style(muted)
			}, func() {
				ui.Text(func() string {
					snap := a.snap.Get()
					return fmt.Sprintf("最近线程 %d 个 · 上次巡检 %s · 快照 %s",
						len(snap.Threads), orDash(snap.LastRun), orDash(snap.GeneratedAt))
				}).Style(s.FontSize(12), muted)
				ui.Show(func() bool { return len(a.snap.Get().Threads) == 0 }, func() {
					ui.Text("还没有线程记录").Style(muted)
				})
				ui.ScrollView().Style(s.Grow(1), s.Width(s.Fill)).Children(func() {
					ui.Column().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
						ui.For(func() []thread { return a.snap.Get().Threads },
							func(t thread) string { return t.ID },
							func(t thread) { threadCard(t, a) })
					})
				})
			})
		})
	})
	outputDialog(a)
}

// snapRefreshLoop 定时静默刷新快照：平时 15 秒一次，有失败线程被客户端占锁时 5 秒一次，
// 这样在 Codex 客户端里关掉会话后界面很快就能解锁。
func (a *app) snapRefreshLoop(c *ui.Context) {
	var tick func()
	tick = func() {
		delay := 15 * time.Second
		if a.snap != nil {
			for _, t := range a.snap.Peek().Threads {
				if t.WriterBusy && t.Resumable {
					delay = 5 * time.Second
					break
				}
			}
		}
		c.After(delay, func() {
			if a.snap != nil {
				ui.Refresh(a.snap)
			}
			tick()
		})
	}
	tick()
}

func main() {
	if !mygo.App.RequestSingleInstanceLock() {
		return
	}
	a := newApp()
	go eng.loop(make(chan struct{}))
	mygo.App.OnSecondInstance(func([]string, string) { a.showWindow() })
	mygo.App.OnBeforeQuit(func(*mygo.QuitEvent) { a.quitting = true })
	mygo.App.OnQuitCanceled(func() { a.quitting = false })
	mygo.App.OnActivate(func(hasVisibleWindows bool) {
		if !hasVisibleWindows {
			a.showWindow()
		}
	})
	mygo.App.WhenReady(func() {
		// 以系统登录项的真实状态为准（用户可能在系统设置里关掉过）。
		if actual := mygo.App.OpenAtLogin(); actual != a.openAtLoginSaved {
			a.openAtLoginSaved = actual
			a.openAtLogin.Set(actual)
			_ = setOpenAtLogin(actual)
		}
		// 后台执行 + 开机自启拉起时，不弹窗口，直接驻留后台。
		hidden := a.backgroundSaved && mygo.App.WasOpenedAtLogin()
		w := mygo.NewWindow(mygo.WindowOptions{
			Title:     "Codex 守护",
			Width:     820,
			Height:    600,
			MinWidth:  560,
			MinHeight: 400,
			StateKey:  "main",
			Hidden:    hidden,
			Content:   ui.View(a.view),
		})
		a.win = w
		w.OnClose(func(e *mygo.CloseEvent) {
			if a.quitting || !a.background.Peek() {
				return
			}
			e.PreventDefault()
			w.Hide()
		})
		a.applyBackgroundMode(a.background.Peek())
	})
	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}

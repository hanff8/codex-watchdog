package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

func TestStatusLabel(t *testing.T) {
	cases := map[string]string{
		"ok":         "正常",
		"failed":     "任务失败",
		"incomplete": "流处理失败",
		"aborted":    "中断",
		"running":    "运行中",
		"weird":      "weird",
	}
	for status, want := range cases {
		if got := statusLabel(thread{Status: status}); got != want {
			t.Errorf("statusLabel(%q) = %q, want %q", status, got, want)
		}
	}
}

func TestShortID(t *testing.T) {
	if got := shortID("01a2b135-9be3-75a1-a336-7fb088f71a58"); got != "01a2b135" {
		t.Errorf("shortID = %q", got)
	}
	if got := shortID("abc"); got != "abc" {
		t.Errorf("shortID short = %q", got)
	}
}

func TestLastLine(t *testing.T) {
	if got := lastLine("a\nb\n\n"); got != "b" {
		t.Errorf("lastLine = %q", got)
	}
}

func TestResumeErrorDetail(t *testing.T) {
	usageLimit := "warning: clamping SessionEnd hook timeout to 3s\n" +
		"      ERROR: You’ve hit your usage limit. Upgrade to Pro (https://chatgpt.com/explore/pro), " +
		"visit https://chatgpt.com/settings/usage to purchase more credits or try again at Dec 27th, 2026 1:20 AM.\n" +
		"      tokens used\n" +
		"      804,988\n"
	if got, want := resumeErrorDetail(usageLimit), "用量上限已用尽，需等到 Dec 27th, 2026 1:20 AM 之后再试"; got != want {
		t.Errorf("resumeErrorDetail(usage limit) = %q, want %q", got, want)
	}

	writer := "Error: thread/resume: thread/resume failed: thread 01a2b135 already has an active writer (code -32600)\n"
	if got, want := resumeErrorDetail(writer), "线程正被 Codex 客户端占用，关掉那个会话后再试"; got != want {
		t.Errorf("resumeErrorDetail(writer) = %q, want %q", got, want)
	}

	if got := resumeErrorDetail("ERROR: something odd happened\n12345\n"); got != "something odd happened" {
		t.Errorf("resumeErrorDetail(generic) = %q", got)
	}
	// 没有 ERROR 行时，跳过结尾的数字行。
	if got := resumeErrorDetail("boom\n42,000\n"); got != "boom" {
		t.Errorf("resumeErrorDetail(fallback) = %q", got)
	}
}

func TestThreadReason(t *testing.T) {
	th := thread{
		Status:   "failed",
		Reason:   "任务失败: You’ve hit your usage limit. ... try again at Dec 27th, 2026 1:20 AM.",
		ErrorMsg: "You’ve hit your usage limit. Upgrade to Pro ... try again at Dec 27th, 2026 1:20 AM.",
	}
	if got := threadReason(th); got != "用量上限已用尽，需等到 Dec 27th, 2026 1:20 AM 之后再试" {
		t.Errorf("threadReason = %q", got)
	}
	other := thread{Status: "failed", Reason: "任务失败: 未知错误", ErrorMsg: "unknown failure"}
	if got := threadReason(other); got != "任务失败: 未知错误" {
		t.Errorf("threadReason(other) = %q", got)
	}
}

func TestRetryLabelText(t *testing.T) {
	if got := retryLabelText("2026-12-27T01:20"); got != "12-27 01:20" {
		t.Errorf("retryLabelText = %q", got)
	}
	if got := retryLabelText(""); got != "" {
		t.Errorf("retryLabelText(empty) = %q", got)
	}
}

func TestLockHint(t *testing.T) {
	// 我们自己的 resume 进程也在写这个线程，状态是 running，不该提示占用。
	if got := lockHint(thread{Status: "running", WriterBusy: true}); got != "" {
		t.Errorf("lockHint(running) = %q, want empty", got)
	}
	if got := lockHint(thread{Status: "failed", WriterBusy: true}); got == "" {
		t.Errorf("lockHint(failed+busy) 应该有提示")
	}
	if got := lockHint(thread{Status: "failed", WriterBusy: false}); got != "" {
		t.Errorf("lockHint(failed+free) = %q, want empty", got)
	}
}

func TestIntervalLabels(t *testing.T) {
	for _, m := range []float64{5, 10, 15, 30, 60, 120} {
		label := intervalLabel(m)
		got, ok := labelMinutes(label)
		if !ok || got != m {
			t.Errorf("labelMinutes(%q) = %v, %v; want %v", label, got, ok, m)
		}
	}
	if got := intervalLabel(60); got != "1 小时" {
		t.Errorf("intervalLabel(60) = %q", got)
	}
	if _, ok := labelMinutes("abc"); ok {
		t.Errorf("labelMinutes(abc) 应该失败")
	}
}

func TestParseRetryTime(t *testing.T) {
	when, ok := parseRetryTime("You’ve hit your usage limit. ... try again at Dec 27th, 2026 1:20 AM.")
	if !ok {
		t.Fatal("没解析出 Dec 27th 的重试时间")
	}
	// 额度重置时间点后延一分钟执行
	want := time.Date(2026, 12, 27, 1, 21, 0, 0, time.Local)
	if !when.Equal(want) {
		t.Errorf("parseRetryTime = %v, want %v", when, want)
	}

	// 只有时间、没有日期：以报错时间为基准，重置时间后延一分钟
	ref := time.Date(2026, 12, 27, 18, 0, 0, 0, time.Local)
	when, ok = parseRetryTimeAt("try again at 6:42 PM.", ref)
	if !ok {
		t.Fatal("没解析出 6:42 PM")
	}
	if want := time.Date(2026, 12, 27, 18, 43, 0, 0, time.Local); !when.Equal(want) {
		t.Errorf("parseRetryTimeAt(6:42 PM) = %v, want %v", when, want)
	}

	// 重置时间刚过（报错在 06:20:06，提示 6:20 AM）：当天 06:21 再试
	ref = time.Date(2026, 12, 27, 6, 20, 6, 0, time.Local)
	when, ok = parseRetryTimeAt("try again at 6:20 AM.", ref)
	if !ok {
		t.Fatal("没解析出 6:20 AM")
	}
	if want := time.Date(2026, 12, 27, 6, 21, 0, 0, time.Local); !when.Equal(want) {
		t.Errorf("parseRetryTimeAt(6:20 AM, 06:20:06) = %v, want %v", when, want)
	}

	// 提示时间已经过去，下一次是明天同一时间后延一分钟
	ref = time.Date(2026, 12, 27, 18, 50, 0, 0, time.Local)
	when, ok = parseRetryTimeAt("try again at 6:42 PM.", ref)
	if !ok {
		t.Fatal("没解析出 6:42 PM")
	}
	if want := time.Date(2026, 12, 28, 18, 43, 0, 0, time.Local); !when.Equal(want) {
		t.Errorf("parseRetryTimeAt(6:42 PM, 18:50) = %v, want %v", when, want)
	}

	// 跨午夜：23:59:30 报错提示 12:00 AM，应排到次日 00:01
	ref = time.Date(2026, 12, 27, 23, 59, 30, 0, time.Local)
	when, ok = parseRetryTimeAt("try again at 12:00 AM.", ref)
	if !ok {
		t.Fatal("没解析出 12:00 AM")
	}
	if want := time.Date(2026, 12, 28, 0, 1, 0, 0, time.Local); !when.Equal(want) {
		t.Errorf("parseRetryTimeAt(12:00 AM, 23:59:30) = %v, want %v", when, want)
	}

	// 跨午夜：23:59:30 提示 11:59 PM，加一分钟应到次日 00:00
	when, ok = parseRetryTimeAt("try again at 11:59 PM.", ref)
	if !ok {
		t.Fatal("没解析出 11:59 PM")
	}
	if want := time.Date(2026, 12, 28, 0, 0, 0, 0, time.Local); !when.Equal(want) {
		t.Errorf("parseRetryTimeAt(11:59 PM, 23:59:30) = %v, want %v", when, want)
	}

	// 00:01:10 重试仍提示 12:00 AM：下一分钟再试（00:02），不要跳到明天
	ref = time.Date(2026, 12, 28, 0, 1, 10, 0, time.Local)
	when, ok = parseRetryTimeAt("try again at 12:00 AM.", ref)
	if !ok {
		t.Fatal("没解析出 12:00 AM")
	}
	if want := time.Date(2026, 12, 28, 0, 2, 0, 0, time.Local); !when.Equal(want) {
		t.Errorf("parseRetryTimeAt(12:00 AM, 00:01:10) = %v, want %v", when, want)
	}

	// 跨年：Dec 31st 23:59 PM 加一分钟到次年 1 月 1 日 00:00
	when, ok = parseRetryTimeAt("try again at Dec 31st, 2026 11:59 PM.", ref)
	if !ok {
		t.Fatal("没解析出 Dec 31st 11:59 PM")
	}
	if want := time.Date(2027, 1, 1, 0, 0, 0, 0, time.Local); !when.Equal(want) {
		t.Errorf("parseRetryTimeAt(Dec 31st 11:59 PM) = %v, want %v", when, want)
	}
	if _, ok := parseRetryTime("no hint here"); ok {
		t.Errorf("没有提示不该解析出时间")
	}
}

func writeRollout(t *testing.T, dir, name string, lines []map[string]any) string {
	t.Helper()
	p := filepath.Join(dir, name)
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range lines {
		b, _ := json.Marshal(l)
		f.Write(append(b, '\n'))
	}
	f.Close()
	return p
}

func TestAnalyzeRollout(t *testing.T) {
	dir := t.TempDir()
	id := "01a2b135-9be3-75a1-a336-7fb088f71a58"
	meta := map[string]any{"type": "session_meta", "payload": map[string]any{"id": id, "cwd": "/tmp"}}
	started := map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": "t1"}}
	failed := map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_complete", "turn_id": "t1",
		"error": map[string]any{"message": "You’ve hit your usage limit. try again at Dec 27th, 2026 1:20 AM.", "codex_error_info": "usage_limit_exceeded"}}}
	okc := map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_complete", "turn_id": "t1", "error": nil}}
	abort := map[string]any{"type": "event_msg", "payload": map[string]any{"type": "turn_aborted", "turn_id": "t1", "reason": "interrupted"}}

	p := writeRollout(t, dir, "rollout-x-"+id+".jsonl", []map[string]any{meta, started, failed})
	th := analyzeRollout(rolloutFile{path: p, mtime: time.Now(), size: 1})
	if th.Status != "failed" || th.ErrorCode != "usage_limit_exceeded" || th.Cwd != "/tmp" || !th.Resumable {
		t.Errorf("failed 分析不对: %+v", th)
	}

	p = writeRollout(t, dir, "rollout-y-"+id+".jsonl", []map[string]any{meta, started})
	th = analyzeRollout(rolloutFile{path: p, mtime: time.Now(), size: 1})
	if th.Status != "running" {
		t.Errorf("刚开始的回合应该是 running，得到 %q", th.Status)
	}
	th = analyzeRollout(rolloutFile{path: p, mtime: time.Now().Add(-10 * time.Minute), size: 1})
	if th.Status != "incomplete" || !th.Resumable {
		t.Errorf("长时间没写入应该是 incomplete，得到 %q", th.Status)
	}

	p = writeRollout(t, dir, "rollout-z-"+id+".jsonl", []map[string]any{meta, started, okc})
	if th = analyzeRollout(rolloutFile{path: p, mtime: time.Now(), size: 1}); th.Status != "ok" || th.Resumable {
		t.Errorf("正常完成应该是 ok: %+v", th)
	}

	p = writeRollout(t, dir, "rollout-w-"+id+".jsonl", []map[string]any{meta, started, abort})
	if th = analyzeRollout(rolloutFile{path: p, mtime: time.Now(), size: 1}); th.Status != "ok" || th.Resumable {
		t.Errorf("用户中断应该跳过: %+v", th)
	}
}

// TestRunOnceSchedulesRetry 用量上限的报错 → 记下 retry_at 并跳过本轮 resume。
func TestRunOnceSchedulesRetry(t *testing.T) {
	dir := t.TempDir()
	oldSessions, oldState, oldConfig, oldLog, oldDir, oldLock := sessionsDir, stateFile, configFile, logFile, watchdogDir, lockDir
	defer func() {
		sessionsDir, stateFile, configFile, logFile, watchdogDir, lockDir = oldSessions, oldState, oldConfig, oldLog, oldDir, oldLock
	}()
	watchdogDir = filepath.Join(dir, "watchdog")
	sessionsDir = filepath.Join(dir, "sessions")
	lockDir = filepath.Join(dir, "locks")
	stateFile = filepath.Join(watchdogDir, "state.json")
	configFile = filepath.Join(watchdogDir, "config.json")
	logFile = filepath.Join(watchdogDir, "watchdog.log")
	dayDir := filepath.Join(sessionsDir, "2026", "12", "26")
	os.MkdirAll(dayDir, 0o755)

	id := "01a2b135-9be3-75a1-a336-7fb088f71a58"
	meta := map[string]any{"type": "session_meta", "payload": map[string]any{"id": id, "cwd": "/tmp"}}
	started := map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": "t1"}}
	failed := map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_complete", "turn_id": "t1",
		"error": map[string]any{"message": "You’ve hit your usage limit. try again at Dec 27th, 2099 1:20 AM.", "codex_error_info": "usage_limit_exceeded"}}}
	writeRollout(t, dayDir, "rollout-2026-12-26T15-16-50-"+id+".jsonl", []map[string]any{meta, started, failed})

	e := &engine{}
	e.runOnce("", false)

	st := loadState()
	ts := st.Threads[id]
	if ts == nil || ts.RetryAt != "2099-12-27T01:21" {
		t.Fatalf("应该排定 2099-12-27T01:21 重试，得到 %+v", ts)
	}
	if ts.Attempts != 0 {
		t.Errorf("提示时间没到不该真的 resume，attempts=%d", ts.Attempts)
	}
}

func TestThreadStateForDayKeepsCooldownAndRetry(t *testing.T) {
	last := float64(time.Now().Add(-time.Minute).Unix())
	entry := &threadState{
		Date:        "2026-12-27",
		Attempts:    5,
		LastAttempt: last,
		RetryAt:     "2026-12-28T00:01",
	}
	got := threadStateForDay(entry, "2026-12-28")
	if got != entry {
		t.Fatal("应原地复用 state 条目")
	}
	if got.Date != "2026-12-28" || got.Attempts != 0 {
		t.Errorf("跨天后 date=%q attempts=%d, want 2026-12-28/0", got.Date, got.Attempts)
	}
	if got.LastAttempt != last {
		t.Errorf("跨天不应丢失 last_attempt（冷却用），得到 %v want %v", got.LastAttempt, last)
	}
	if got.RetryAt != "2026-12-28T00:01" {
		t.Errorf("跨天不应丢失排定的 retry_at，得到 %q", got.RetryAt)
	}

	fresh := threadStateForDay(nil, "2026-12-28")
	if fresh.Date != "2026-12-28" || fresh.Attempts != 0 {
		t.Errorf("新条目不对: %+v", fresh)
	}
	same := threadStateForDay(&threadState{Date: "2026-12-28", Attempts: 3}, "2026-12-28")
	if same.Attempts != 3 {
		t.Errorf("同一天不应清零 attempts，得到 %d", same.Attempts)
	}
}

func TestSetIntervalFollowsCooldown(t *testing.T) {
	dir := t.TempDir()
	oldDir, oldCfg := watchdogDir, configFile
	defer func() { watchdogDir, configFile = oldDir, oldCfg }()
	watchdogDir = dir
	configFile = filepath.Join(dir, "config.json")

	if err := setInterval(15); err != nil {
		t.Fatal(err)
	}
	cfg := loadConfig()
	if cfg.IntervalMinutes != 15 || cfg.CooldownMinutes != 15 {
		t.Errorf("interval=%v cooldown=%v, want 15/15", cfg.IntervalMinutes, cfg.CooldownMinutes)
	}
}

func TestSetThreadEnabledPersists(t *testing.T) {
	dir := t.TempDir()
	oldDir, oldCfg := watchdogDir, configFile
	defer func() { watchdogDir, configFile = oldDir, oldCfg }()
	watchdogDir = dir
	configFile = filepath.Join(dir, "config.json")

	id := "01a2b135-9be3-75a1-a336-7fb088f71a58"
	if err := setInterval(15); err != nil {
		t.Fatal(err)
	}
	if err := setThreadEnabled(id, false); err != nil {
		t.Fatal(err)
	}
	cfg := loadConfig()
	if cfg.threadEnabled(id) || !cfg.DisabledThreads[id] {
		t.Fatalf("关闭后应记录在 disabled_threads，得到 %+v", cfg.DisabledThreads)
	}
	if cfg.IntervalMinutes != 15 || cfg.CooldownMinutes != 15 {
		t.Errorf("改线程开关不该丢掉其他配置: interval=%v cooldown=%v", cfg.IntervalMinutes, cfg.CooldownMinutes)
	}
	if err := setThreadEnabled(id, true); err != nil {
		t.Fatal(err)
	}
	cfg = loadConfig()
	if !cfg.threadEnabled(id) || len(cfg.DisabledThreads) != 0 {
		t.Errorf("重新开启后应删掉记录，得到 %+v", cfg.DisabledThreads)
	}
	if err := setThreadEnabled(id, false); err != nil {
		t.Fatal(err)
	}
	if err := setThreadEnabled(id, true); err != nil {
		t.Fatal(err)
	}
	if err := setRunInBackground(true); err != nil {
		t.Fatal(err)
	}
	if err := setOpenAtLogin(true); err != nil {
		t.Fatal(err)
	}
	cfg = loadConfig()
	if !cfg.RunInBackground || !cfg.OpenAtLogin {
		t.Errorf("后台执行/开机自启应持久化，得到 background=%v login=%v", cfg.RunInBackground, cfg.OpenAtLogin)
	}
	if !cfg.threadEnabled(id) {
		t.Errorf("其他设置写入后线程开关不应被覆盖")
	}
}

func TestRunOnceSkipsDisabledThread(t *testing.T) {
	dir := t.TempDir()
	oldSessions, oldState, oldConfig, oldLog, oldDir, oldLock := sessionsDir, stateFile, configFile, logFile, watchdogDir, lockDir
	defer func() {
		sessionsDir, stateFile, configFile, logFile, watchdogDir, lockDir = oldSessions, oldState, oldConfig, oldLog, oldDir, oldLock
	}()
	watchdogDir = filepath.Join(dir, "watchdog")
	sessionsDir = filepath.Join(dir, "sessions")
	lockDir = filepath.Join(dir, "locks")
	stateFile = filepath.Join(watchdogDir, "state.json")
	configFile = filepath.Join(watchdogDir, "config.json")
	logFile = filepath.Join(watchdogDir, "watchdog.log")
	dayDir := filepath.Join(sessionsDir, "2026", "12", "26")
	os.MkdirAll(dayDir, 0o755)

	id := "01a2b135-9be3-75a1-a336-7fb088f71a58"
	meta := map[string]any{"type": "session_meta", "payload": map[string]any{"id": id, "cwd": "/tmp"}}
	started := map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": "t1"}}
	failed := map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_complete", "turn_id": "t1",
		"error": map[string]any{"message": "You’ve hit your usage limit. try again at Dec 27th, 2026 1:20 AM.", "codex_error_info": "usage_limit_exceeded"}}}
	writeRollout(t, dayDir, "rollout-2026-12-26T15-16-50-"+id+".jsonl", []map[string]any{meta, started, failed})

	if err := setThreadEnabled(id, false); err != nil {
		t.Fatal(err)
	}
	saveState(&watchdogState{Threads: map[string]*threadState{
		id: {Date: time.Now().Format("2006-01-02"), RetryAt: "2099-01-01T00:00"},
	}})

	e := &engine{}
	e.runOnce("", false)

	ts := loadState().Threads[id]
	if ts == nil {
		t.Fatal("状态记录不见了")
	}
	if ts.RetryAt != "" {
		t.Errorf("关闭自动守护后应清掉排定的重试，得到 retry_at=%q", ts.RetryAt)
	}
	if ts.Attempts != 0 {
		t.Errorf("关闭自动守护后不该 resume，attempts=%d", ts.Attempts)
	}
	if st := loadState(); st.LastActed != 0 {
		t.Errorf("LastActed=%d，关闭的线程不该被处理", st.LastActed)
	}
}

func TestNextWakeSkipsDisabledRetry(t *testing.T) {
	dir := t.TempDir()
	oldState, oldConfig, oldDir := stateFile, configFile, watchdogDir
	defer func() { stateFile, configFile, watchdogDir = oldState, oldConfig, oldDir }()
	watchdogDir = dir
	stateFile = filepath.Join(dir, "state.json")
	configFile = filepath.Join(dir, "config.json")

	if err := setInterval(30); err != nil {
		t.Fatal(err)
	}
	id := "01a2b135-9be3-75a1-a336-7fb088f71a58"
	retryAt := time.Now().Add(time.Minute).Format("2006-01-02T15:04")
	saveState(&watchdogState{Threads: map[string]*threadState{id: {Date: "2026-12-27", RetryAt: retryAt}}})

	e := &engine{lastRun: time.Now()}
	if err := setThreadEnabled(id, false); err != nil {
		t.Fatal(err)
	}
	wait, only := e.nextWake()
	if only != "" || wait < 10*time.Minute {
		t.Errorf("关闭的线程不该触发重试唤醒：wait=%v only=%q", wait, only)
	}
	if err := setThreadEnabled(id, true); err != nil {
		t.Fatal(err)
	}
	wait, only = e.nextWake()
	if only != id || wait > 2*time.Minute {
		t.Errorf("开启后应按 retry_at 唤醒：wait=%v only=%q", wait, only)
	}
}

func TestLoadThreadOutput(t *testing.T) {
	dir := t.TempDir()
	oldSessions := sessionsDir
	defer func() { sessionsDir = oldSessions }()
	sessionsDir = filepath.Join(dir, "sessions")
	dayDir := filepath.Join(sessionsDir, "2026", "12", "26")
	os.MkdirAll(dayDir, 0o755)

	id := "01a2b135-9be3-75a1-a336-7fb088f71a58"
	meta := map[string]any{"type": "session_meta", "payload": map[string]any{"id": id, "cwd": "/tmp"}}
	env := map[string]any{"timestamp": "2026-12-26T15:00:00.000Z", "type": "response_item", "payload": map[string]any{"type": "message", "role": "user", "content": []map[string]any{{"type": "input_text", "text": "<environment_context>\nfoo\n</environment_context>"}}}}
	user1 := map[string]any{"timestamp": "2026-12-26T15:01:00.000Z", "type": "response_item", "payload": map[string]any{"type": "message", "role": "user", "content": []map[string]any{{"type": "input_text", "text": "继续"}}}}
	start1 := map[string]any{"timestamp": "2026-12-26T15:01:01.000Z", "type": "event_msg", "payload": map[string]any{"type": "task_started"}}
	assistant1 := map[string]any{"timestamp": "2026-12-26T15:01:02.000Z", "type": "response_item", "payload": map[string]any{"type": "message", "role": "assistant", "content": []map[string]any{{"type": "output_text", "text": "处理中"}}}}
	failed := map[string]any{"timestamp": "2026-12-26T15:01:03.000Z", "type": "event_msg", "payload": map[string]any{"type": "task_complete", "error": map[string]any{"message": "boom", "codex_error_info": "response_stream_disconnected"}}}
	user2 := map[string]any{"timestamp": "2026-12-26T15:02:00.000Z", "type": "response_item", "payload": map[string]any{"type": "message", "role": "user", "content": []map[string]any{{"type": "input_text", "text": "继续"}}}}
	assistant2 := map[string]any{"timestamp": "2026-12-26T15:02:02.000Z", "type": "response_item", "payload": map[string]any{"type": "message", "role": "assistant", "content": []map[string]any{{"type": "output_text", "text": "最终回答"}}}}
	start2 := map[string]any{"timestamp": "2026-12-26T15:02:03.000Z", "type": "event_msg", "payload": map[string]any{"type": "task_started"}}
	abort := map[string]any{"timestamp": "2026-12-26T15:02:04.000Z", "type": "event_msg", "payload": map[string]any{"type": "turn_aborted", "reason": "interrupted"}}
	writeRollout(t, dayDir, "rollout-2026-12-26T15-00-00-"+id+".jsonl",
		[]map[string]any{meta, env, user1, start1, assistant1, failed, user2, assistant2, start2, abort})

	out, err := loadThreadOutput(id, 40)
	if err != nil {
		t.Fatal(err)
	}
	if out.Total != 8 || len(out.Entries) != 8 {
		t.Fatalf("total=%d entries=%d, want 8/8（environment_context 应被跳过）", out.Total, len(out.Entries))
	}
	// 新的在前
	if out.Entries[0].Kind != "event" || out.Entries[0].Text != "回合中断: interrupted" {
		t.Errorf("最新一条应是 turn_aborted，得到 %+v", out.Entries[0])
	}
	if out.Entries[2].Kind != "assistant" || out.Entries[2].Text != "最终回答" {
		t.Errorf("第三条应是助手最终回答，得到 %+v", out.Entries[2])
	}
	if out.Entries[4].Kind != "event" || out.Entries[4].Text != "回合失败: boom" {
		t.Errorf("应包含失败事件，得到 %+v", out.Entries[4])
	}
	if out.Entries[1].Time == "" {
		t.Errorf("时间戳应格式化，得到空")
	}

	limited, err := loadThreadOutput(id, 2)
	if err != nil {
		t.Fatal(err)
	}
	if limited.Total != 8 || len(limited.Entries) != 2 || limited.Entries[0].Text != "回合中断: interrupted" {
		t.Errorf("limit=2 不对: total=%d entries=%+v", limited.Total, limited.Entries)
	}
	if _, err := loadThreadOutput("00000000-0000-0000-0000-000000000000", 40); err == nil {
		t.Errorf("找不到 rollout 应报错")
	}

	// 追加新内容后增量读取：只解析新行，总数和最新一条都更新。
	path := filepath.Join(dayDir, "rollout-2026-12-26T15-00-00-"+id+".jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	assistant3 := map[string]any{"timestamp": "2026-12-26T15:03:00.000Z", "type": "response_item", "payload": map[string]any{"type": "message", "role": "assistant", "content": []map[string]any{{"type": "output_text", "text": "追加的回复"}}}}
	b, _ := json.Marshal(assistant3)
	f.Write(append(b, '\n'))
	f.Close()
	updated, err := loadThreadOutput(id, 40)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Total != 9 || len(updated.Entries) != 9 || updated.Entries[0].Text != "追加的回复" {
		t.Errorf("增量读取不对: total=%d entries=%+v", updated.Total, updated.Entries)
	}
}

func TestLoadThreadOutputCommand(t *testing.T) {
	dir := t.TempDir()
	oldSessions := sessionsDir
	defer func() { sessionsDir = oldSessions }()
	sessionsDir = filepath.Join(dir, "sessions")
	dayDir := filepath.Join(sessionsDir, "2026", "12", "26")
	os.MkdirAll(dayDir, 0o755)

	id := "01a2b135-9be3-75a1-a336-7fb088f71a58"
	meta := map[string]any{"type": "session_meta", "payload": map[string]any{"id": id, "cwd": "/tmp"}}
	cmdOK := map[string]any{"timestamp": "2026-12-26T15:01:00.000Z", "type": "event_msg", "payload": map[string]any{
		"type": "item_completed",
		"item": map[string]any{
			"type":              "CommandExecution",
			"command":           []string{"/bin/zsh", "-lc", "export PATH=\"$HOME/.cargo/bin:$PATH\"; ls dist"},
			"parsed_cmd":        []map[string]any{{"type": "unknown", "cmd": "export PATH=\"$HOME/.cargo/bin:$PATH\"; ls dist"}},
			"cwd":               "file:///tmp",
			"status":            "completed",
			"exit_code":         0,
			"duration":          map[string]any{"secs": 1, "nanos": 500000000},
			"aggregated_output": "rubox.zip\nOK\n",
		},
	}}
	cmdFail := map[string]any{"timestamp": "2026-12-26T15:02:00.000Z", "type": "event_msg", "payload": map[string]any{
		"type": "item_completed",
		"item": map[string]any{
			"type":              "CommandExecution",
			"command":           []string{"cargo", "test"},
			"status":            "failed",
			"exit_code":         1,
			"aggregated_output": "boom\n",
		},
	}}
	reasoning := map[string]any{"timestamp": "2026-12-26T15:02:30.000Z", "type": "event_msg", "payload": map[string]any{
		"type": "item_completed",
		"item": map[string]any{"type": "Reasoning", "id": "rs_1"},
	}}
	writeRollout(t, dayDir, "rollout-2026-12-26T15-00-00-"+id+".jsonl", []map[string]any{meta, cmdOK, cmdFail, reasoning})

	out, err := loadThreadOutput(id, 40)
	if err != nil {
		t.Fatal(err)
	}
	if out.Total != 2 || len(out.Entries) != 2 {
		t.Fatalf("total=%d entries=%+v, want 2 条命令", out.Total, out.Entries)
	}
	latest := out.Entries[0]
	if latest.Kind != "command" || latest.Role != "执行" {
		t.Errorf("最新一条应是执行记录，得到 %+v", latest)
	}
	if !strings.Contains(latest.Text, "$ cargo test") || !strings.Contains(latest.Text, "失败 · 退出码 1") || !strings.Contains(latest.Text, "boom") {
		t.Errorf("失败命令文本不对: %q", latest.Text)
	}
	earlier := out.Entries[1]
	if !strings.Contains(earlier.Text, "$ export PATH=\"$HOME/.cargo/bin:$PATH\"; ls dist") ||
		!strings.Contains(earlier.Text, "已完成 · 退出码 0 · 用时 1.5s") ||
		!strings.Contains(earlier.Text, "rubox.zip\nOK") {
		t.Errorf("成功命令文本不对: %q", earlier.Text)
	}
}

func TestOutputDialogCommandCollapsible(t *testing.T) {
	dir := t.TempDir()
	oldSessions, oldDir, oldCfg := sessionsDir, watchdogDir, configFile
	defer func() { sessionsDir, watchdogDir, configFile = oldSessions, oldDir, oldCfg }()
	sessionsDir = filepath.Join(dir, "sessions")
	watchdogDir = filepath.Join(dir, "watchdog")
	configFile = filepath.Join(watchdogDir, "config.json")
	dayDir := filepath.Join(sessionsDir, "2026", "12", "26")
	os.MkdirAll(dayDir, 0o755)

	id := "01a2b135-9be3-75a1-a336-7fb088f71a58"
	meta := map[string]any{"type": "session_meta", "payload": map[string]any{"id": id, "cwd": "/tmp"}}
	cmd := map[string]any{"timestamp": "2026-12-26T15:01:00.000Z", "type": "event_msg", "payload": map[string]any{
		"type": "item_completed",
		"item": map[string]any{
			"type":              "CommandExecution",
			"command":           []string{"echo hi"},
			"parsed_cmd":        []map[string]any{{"type": "unknown", "cmd": "echo hi"}},
			"status":            "completed",
			"exit_code":         0,
			"duration":          map[string]any{"secs": 0, "nanos": 200000000},
			"aggregated_output": "命令输出内容",
		},
	}}
	writeRollout(t, dayDir, "rollout-2026-12-26T15-00-00-"+id+".jsonl", []map[string]any{meta, cmd})

	a := newApp()
	th := thread{ID: id, Title: "命令会话", Status: "ok", Enabled: true}
	tt := ui.NewTester(func() {
		threadCard(th, a)
		outputDialog(a)
	}, 820, 600)
	if err := tt.Click("查看输出"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for !tt.HasText("已运行 echo hi") && time.Now().Before(deadline) {
		tt.Frame()
		time.Sleep(5 * time.Millisecond)
	}
	if !tt.HasText("已运行 echo hi") {
		t.Fatalf("没显示折叠的执行摘要，文本：%v", tt.Texts())
	}
	if tt.HasText("命令输出内容") {
		t.Errorf("执行记录默认应折叠，不该直接显示输出")
	}

	if err := tt.Click("已运行 echo hi"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(300 * time.Millisecond)
	if !tt.HasText("命令输出内容") || !tt.HasText("$ echo hi") || !tt.HasText("已完成 · 退出码 0") {
		t.Errorf("展开后应显示命令和输出，文本：%v", tt.Texts())
	}

	// 自动刷新来了新消息后，已展开的执行记录应保持展开（key 稳定）。
	path := filepath.Join(dayDir, "rollout-2026-12-26T15-00-00-"+id+".jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	more := map[string]any{"timestamp": "2026-12-26T15:02:00.000Z", "type": "response_item", "payload": map[string]any{"type": "message", "role": "assistant", "content": []map[string]any{{"type": "output_text", "text": "刷新后的助手消息"}}}}
	b, _ := json.Marshal(more)
	f.Write(append(b, '\n'))
	f.Close()
	tt.Advance(outputAutoRefreshInterval + 100*time.Millisecond)
	deadline = time.Now().Add(2 * time.Second)
	for !tt.HasText("刷新后的助手消息") && time.Now().Before(deadline) {
		tt.Frame()
		time.Sleep(5 * time.Millisecond)
	}
	if !tt.HasText("刷新后的助手消息") {
		t.Fatalf("定时刷新没显示新消息，文本：%v", tt.Texts())
	}
	if !tt.HasText("命令输出内容") {
		t.Errorf("自动刷新后已展开的执行记录不应被折叠回去")
	}

	if err := tt.Click("已运行 echo hi"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(300 * time.Millisecond)
	if tt.HasText("命令输出内容") {
		t.Errorf("再次点击后应折叠")
	}
	if got := tt.Untracked(); len(got) != 0 {
		t.Errorf("Untracked: %v", got)
	}
	if got := tt.StaticEffects(); len(got) != 0 {
		t.Errorf("StaticEffects: %v", got)
	}
}

func TestOutputDialog(t *testing.T) {
	dir := t.TempDir()
	oldSessions, oldDir, oldCfg := sessionsDir, watchdogDir, configFile
	defer func() { sessionsDir, watchdogDir, configFile = oldSessions, oldDir, oldCfg }()
	sessionsDir = filepath.Join(dir, "sessions")
	watchdogDir = filepath.Join(dir, "watchdog")
	configFile = filepath.Join(watchdogDir, "config.json")
	dayDir := filepath.Join(sessionsDir, "2026", "12", "26")
	os.MkdirAll(dayDir, 0o755)

	id := "01a2b135-9be3-75a1-a336-7fb088f71a58"
	meta := map[string]any{"type": "session_meta", "payload": map[string]any{"id": id, "cwd": "/tmp"}}
	assistant := map[string]any{"timestamp": "2026-12-26T15:02:02.000Z", "type": "response_item", "payload": map[string]any{"type": "message", "role": "assistant", "content": []map[string]any{{"type": "output_text", "text": "可见回复内容"}}}}
	writeRollout(t, dayDir, "rollout-2026-12-26T15-00-00-"+id+".jsonl", []map[string]any{meta, assistant})

	a := newApp()
	th := thread{ID: id, Title: "测试会话", Status: "ok", Enabled: true}
	tt := ui.NewTester(func() {
		threadCard(th, a)
		outputDialog(a)
	}, 820, 600)
	if err := tt.Click("查看输出"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for !tt.HasText("可见回复内容") && time.Now().Before(deadline) {
		tt.Frame()
		time.Sleep(5 * time.Millisecond)
	}
	if !tt.HasText("可见回复内容") {
		t.Fatalf("弹窗里没显示助手输出，文本：%v", tt.Texts())
	}
	if !tt.HasText("助手") {
		t.Errorf("应显示角色标签，文本：%v", tt.Texts())
	}
	if !tt.HasText("每 3 秒自动刷新") {
		t.Errorf("应显示自动刷新提示，文本：%v", tt.Texts())
	}

	// 往 rollout 追加一条，等定时器到点后自动出现在弹窗里。
	path := filepath.Join(dayDir, "rollout-2026-12-26T15-00-00-"+id+".jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	more := map[string]any{"timestamp": "2026-12-26T15:03:00.000Z", "type": "response_item", "payload": map[string]any{"type": "message", "role": "assistant", "content": []map[string]any{{"type": "output_text", "text": "自动刷新出来的内容"}}}}
	b, _ := json.Marshal(more)
	f.Write(append(b, '\n'))
	f.Close()
	tt.Advance(outputAutoRefreshInterval + 100*time.Millisecond)
	deadline = time.Now().Add(2 * time.Second)
	for !tt.HasText("自动刷新出来的内容") && time.Now().Before(deadline) {
		tt.Frame()
		time.Sleep(5 * time.Millisecond)
	}
	if !tt.HasText("自动刷新出来的内容") {
		t.Fatalf("定时刷新没显示新内容，文本：%v", tt.Texts())
	}

	if err := tt.Click("关闭"); err != nil {
		t.Fatal(err)
	}
	if tt.HasText("可见回复内容") {
		t.Errorf("关闭后弹窗内容应消失")
	}
	if got := tt.Untracked(); len(got) != 0 {
		t.Errorf("Untracked: %v", got)
	}
	if got := tt.StaticEffects(); len(got) != 0 {
		t.Errorf("StaticEffects: %v", got)
	}
}

func TestSettingsRowBackgroundToggle(t *testing.T) {
	dir := t.TempDir()
	oldDir, oldCfg := watchdogDir, configFile
	defer func() { watchdogDir, configFile = oldDir, oldCfg }()
	watchdogDir = dir
	configFile = filepath.Join(dir, "config.json")

	a := newApp()
	tt := ui.NewTester(func() { settingsRow(a) }, 720, 120)
	if err := tt.Click("后台执行"); err != nil {
		t.Fatal(err)
	}
	if !loadConfig().RunInBackground {
		t.Fatal("点击后应写入 run_in_background=true")
	}
	if err := tt.Click("后台执行"); err != nil {
		t.Fatal(err)
	}
	if loadConfig().RunInBackground {
		t.Fatal("再次点击后应写入 run_in_background=false")
	}
	if got := tt.Untracked(); len(got) != 0 {
		t.Errorf("Untracked: %v", got)
	}
	if got := tt.StaticEffects(); len(got) != 0 {
		t.Errorf("StaticEffects: %v", got)
	}
}

func TestThreadCardSwitch(t *testing.T) {
	dir := t.TempDir()
	oldDir, oldCfg := watchdogDir, configFile
	defer func() { watchdogDir, configFile = oldDir, oldCfg }()
	watchdogDir = dir
	configFile = filepath.Join(dir, "config.json")

	a := newApp()
	th := thread{
		ID:        "01a2b135-9be3-75a1-a336-7fb088f71a58",
		Status:    "failed",
		Reason:    "任务失败: 未知错误",
		Resumable: true,
		Enabled:   true,
	}
	tt := ui.NewTester(func() { threadCard(th, a) }, 720, 300)
	if err := tt.Click("自动守护"); err != nil {
		t.Fatal(err)
	}
	if loadConfig().threadEnabled(th.ID) {
		t.Fatal("点击开关后 daemon 应该跳过这个线程")
	}
	if !tt.HasText("自动守护已关闭：daemon 不会自动处理这个会话") {
		t.Errorf("关闭后卡片应显示提示，文本：%v", tt.Texts())
	}
	if err := tt.Click("自动守护"); err != nil {
		t.Fatal(err)
	}
	if !loadConfig().threadEnabled(th.ID) {
		t.Fatal("再次点击后应重新开启自动守护")
	}
	if got := tt.Untracked(); len(got) != 0 {
		t.Errorf("Untracked: %v", got)
	}
	if got := tt.StaticEffects(); len(got) != 0 {
		t.Errorf("StaticEffects: %v", got)
	}
}

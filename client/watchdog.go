package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 目录与文件（都放在 ~/.codex 下，可用 CODEX_HOME 覆盖）。
var (
	codexDir    = codexHomeDir()
	sessionsDir = filepath.Join(codexDir, "sessions")
	lockDir     = filepath.Join(codexDir, "thread-writer-locks")
	indexFile   = filepath.Join(codexDir, "session_index.jsonl")
	watchdogDir = filepath.Join(codexDir, "watchdog")
	configFile  = filepath.Join(watchdogDir, "config.json")
	stateFile   = filepath.Join(watchdogDir, "state.json")
	logFile     = filepath.Join(watchdogDir, "watchdog.log")
)

func codexHomeDir() string {
	if h := os.Getenv("CODEX_HOME"); h != "" {
		return h
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".codex"
	}
	return filepath.Join(home, ".codex")
}

const (
	activeGrace       = 180 * time.Second // rollout 文件这么久没写入才算「回合没结束」
	watchWindow       = 24 * time.Hour    // 自动巡检只看最近 24 小时更新过的线程
	logMaxBytes       = 10 * 1024 * 1024
	listLimit         = 30 // 客户端列表最多显示最近多少条
	maxLogLinesOnDisk = 1
)

// ---------- 配置 ----------

type config struct {
	IntervalMinutes      float64 `json:"interval_minutes"`
	CooldownMinutes      float64 `json:"cooldown_minutes,omitempty"`
	MaxAttemptsPerDay    int     `json:"max_attempts_per_day"`
	Prompt               string  `json:"prompt"`
	ResumeTimeoutMinutes float64 `json:"resume_timeout_minutes"`
	OpenAtLogin          bool    `json:"open_at_login,omitempty"`
	RunInBackground      bool    `json:"run_in_background,omitempty"`
	// DisabledThreads 里为 true 的线程，daemon 不会自动巡检/续跑（手动「继续」不受影响）。
	DisabledThreads map[string]bool `json:"disabled_threads,omitempty"`
}

func (cfg config) threadEnabled(id string) bool {
	return !cfg.DisabledThreads[id]
}

func defaultConfig() config {
	return config{IntervalMinutes: 30, MaxAttemptsPerDay: 24, Prompt: "继续", ResumeTimeoutMinutes: 20}
}

var configMu sync.Mutex

// readConfig 读原始配置（缺省字段用默认值），不改写 cooldown，方便写回时保留“跟随间隔”的语义。
func readConfig() config {
	cfg := defaultConfig()
	if b, err := os.ReadFile(configFile); err == nil {
		_ = json.Unmarshal(b, &cfg)
	}
	return cfg
}

func (cfg *config) normalize() {
	if cfg.IntervalMinutes < 1 {
		cfg.IntervalMinutes = 30
	}
	if cfg.CooldownMinutes <= 0 {
		cfg.CooldownMinutes = cfg.IntervalMinutes // 没单独设冷却 → 跟着间隔走
	}
	if cfg.MaxAttemptsPerDay < 1 {
		cfg.MaxAttemptsPerDay = 24
	}
	if cfg.ResumeTimeoutMinutes < 1 {
		cfg.ResumeTimeoutMinutes = 20
	}
	if strings.TrimSpace(cfg.Prompt) == "" {
		cfg.Prompt = "继续"
	}
}

func loadConfig() config {
	configMu.Lock()
	defer configMu.Unlock()
	cfg := readConfig()
	cfg.normalize()
	return cfg
}

func writeConfig(cfg config) error {
	if err := os.MkdirAll(watchdogDir, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := configFile + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, configFile)
}

func saveConfig(cfg config) error {
	configMu.Lock()
	defer configMu.Unlock()
	return writeConfig(cfg)
}

func updateConfig(fn func(*config)) error {
	configMu.Lock()
	defer configMu.Unlock()
	cfg := readConfig()
	fn(&cfg)
	return writeConfig(cfg)
}

// setInterval 改巡检间隔：写 config.json，冷却时间恢复成跟随间隔。
func setInterval(minutes float64) error {
	if minutes < 1 {
		return fmt.Errorf("间隔至少 1 分钟")
	}
	return updateConfig(func(cfg *config) {
		cfg.IntervalMinutes = minutes
		cfg.CooldownMinutes = 0
	})
}

// setThreadEnabled 开关某个线程的自动守护：关闭时写进 disabled_threads，开启时删掉。
func setThreadEnabled(id string, enabled bool) error {
	if id == "" {
		return fmt.Errorf("缺少线程 ID")
	}
	return updateConfig(func(cfg *config) {
		if enabled {
			delete(cfg.DisabledThreads, id)
			return
		}
		if cfg.DisabledThreads == nil {
			cfg.DisabledThreads = map[string]bool{}
		}
		cfg.DisabledThreads[id] = true
	})
}

func setRunInBackground(enabled bool) error {
	return updateConfig(func(cfg *config) { cfg.RunInBackground = enabled })
}

func setOpenAtLogin(enabled bool) error {
	return updateConfig(func(cfg *config) { cfg.OpenAtLogin = enabled })
}

// ---------- 状态 ----------

type threadState struct {
	Date        string  `json:"date"`
	Attempts    int     `json:"attempts"`
	LastAttempt float64 `json:"last_attempt"`
	LastRC      int     `json:"last_rc,omitempty"`
	LastStatus  string  `json:"last_status,omitempty"`
	LastReason  string  `json:"last_reason,omitempty"`
	RetryAt     string  `json:"retry_at,omitempty"` // "2006-01-02T15:04" 本地时间
}

type watchdogState struct {
	LastRun     string                  `json:"last_run"`
	LastChecked int                     `json:"last_checked"`
	LastActed   int                     `json:"last_acted"`
	Threads     map[string]*threadState `json:"threads"`
}

// threadStateForDay 跨天时只清零当日尝试次数；冷却用的 last_attempt 和已排定的 retry_at 要保留，
// 否则 23:59 刚试过的线程 00:00 会立刻再试，排到 00:01 的重试也可能丢失。
func threadStateForDay(entry *threadState, day string) *threadState {
	if entry == nil {
		return &threadState{Date: day}
	}
	if entry.Date != day {
		entry.Date = day
		entry.Attempts = 0
	}
	return entry
}

func loadState() *watchdogState {
	st := &watchdogState{Threads: map[string]*threadState{}}
	b, err := os.ReadFile(stateFile)
	if err != nil {
		return st
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(b, &raw) != nil {
		return st
	}
	if v, ok := raw["threads"]; ok {
		_ = json.Unmarshal(v, &st.Threads)
	} else {
		// 兼容旧格式：顶层就是 thread_id → 状态
		for k, v := range raw {
			if strings.HasPrefix(k, "_") || k == "last_run" || k == "last_checked" || k == "last_acted" {
				continue
			}
			var ts threadState
			if json.Unmarshal(v, &ts) == nil {
				st.Threads[k] = &ts
			}
		}
	}
	if st.Threads == nil {
		st.Threads = map[string]*threadState{}
	}
	if v, ok := raw["last_run"]; ok {
		_ = json.Unmarshal(v, &st.LastRun)
	}
	if v, ok := raw["last_checked"]; ok {
		_ = json.Unmarshal(v, &st.LastChecked)
	}
	if v, ok := raw["last_acted"]; ok {
		_ = json.Unmarshal(v, &st.LastActed)
	}
	return st
}

func saveState(st *watchdogState) {
	if err := os.MkdirAll(watchdogDir, 0o755); err != nil {
		return
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return
	}
	tmp := stateFile + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		_ = os.Rename(tmp, stateFile)
	}
}

func logLine(msg string) {
	line := fmt.Sprintf("[%s] %s", time.Now().Format("2006-01-02 15:04:05"), msg)
	fmt.Fprintln(os.Stderr, line)
	if err := os.MkdirAll(watchdogDir, 0o755); err != nil {
		return
	}
	if fi, err := os.Stat(logFile); err == nil && fi.Size() > logMaxBytes {
		_ = os.Rename(logFile, logFile+".1")
	}
	f, err := os.OpenFile(logFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintln(f, line)
}

// ---------- 线程扫描与判定 ----------

type rolloutFile struct {
	path  string
	mtime time.Time
	size  int64
}

func listRollouts(since time.Time, limit int) []rolloutFile {
	matches, _ := filepath.Glob(filepath.Join(sessionsDir, "*", "*", "*", "rollout-*.jsonl"))
	out := make([]rolloutFile, 0, len(matches))
	for _, p := range matches {
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		if !since.IsZero() && fi.ModTime().Before(since) {
			continue
		}
		out = append(out, rolloutFile{path: p, mtime: fi.ModTime(), size: fi.Size()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].mtime.After(out[j].mtime) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

var uuidRe = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// analyzeRollout 读一个 rollout 文件，看最后一个回合事件判断线程状态。
func analyzeRollout(rf rolloutFile) thread {
	t := thread{
		Mtime:     float64(rf.mtime.Unix()),
		UpdatedAt: rf.mtime.Format("2006-01-02 15:04"),
	}
	if m := uuidRe.FindString(filepath.Base(rf.path)); m != "" {
		t.ID = m
	}
	f, err := os.Open(rf.path)
	if err != nil {
		t.Status = "unreadable"
		t.Reason = err.Error()
		return t
	}
	defer f.Close()

	var lastEvent string
	var lastPayload map[string]any
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 32<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if !bytes.Contains(line, []byte(`"session_meta"`)) && !bytes.Contains(line, []byte(`"event_msg"`)) {
			continue
		}
		var obj struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		}
		if json.Unmarshal(line, &obj) != nil {
			continue
		}
		switch obj.Type {
		case "session_meta":
			var p struct {
				ID  string `json:"id"`
				Cwd string `json:"cwd"`
			}
			if json.Unmarshal(obj.Payload, &p) == nil {
				if p.ID != "" {
					t.ID = p.ID
				}
				if p.Cwd != "" {
					t.Cwd = p.Cwd
				}
			}
		case "event_msg":
			var p map[string]any
			if json.Unmarshal(obj.Payload, &p) != nil {
				continue
			}
			switch p["type"] {
			case "task_started", "task_complete", "turn_aborted":
				lastEvent, _ = p["type"].(string)
				lastPayload = p
			}
		}
	}

	t.Status = "ok"
	switch lastEvent {
	case "task_complete":
		if e, ok := lastPayload["error"].(map[string]any); ok && e != nil {
			t.Status = "failed"
			t.ErrorCode, _ = e["codex_error_info"].(string)
			if t.ErrorCode == "" {
				t.ErrorCode = "unknown"
			}
			t.ErrorMsg, _ = e["message"].(string)
			t.ErrorMsg = strings.TrimSpace(t.ErrorMsg)
			t.Reason = "任务失败: " + truncate(t.ErrorMsg, 200)
		}
	case "turn_aborted":
		reason, _ := lastPayload["reason"].(string)
		switch strings.ToLower(reason) {
		case "interrupted", "user_interrupt", "cancelled", "canceled":
			t.Reason = "用户手动中断，跳过"
		default:
			t.Status = "aborted"
			t.ErrorCode = "turn_aborted:" + reason
			t.Reason = "任务中断: " + reason
		}
	case "task_started":
		age := time.Since(rf.mtime)
		if age < activeGrace {
			t.Status = "running"
			t.Reason = fmt.Sprintf("回合进行中（文件 %ds 前还在写入）", int(age.Seconds()))
		} else {
			t.Status = "incomplete"
			t.ErrorCode = "turn_incomplete"
			t.Reason = "流处理失败: 回合未结束"
		}
	}
	t.Resumable = t.Status == "failed" || t.Status == "incomplete" || t.Status == "aborted"
	return t
}

type cachedAnalysis struct {
	mtime time.Time
	size  int64
	th    thread
}

var (
	analysisMu    sync.Mutex
	analysisCache = map[string]cachedAnalysis{}
)

func analyzeCached(rf rolloutFile) thread {
	analysisMu.Lock()
	c, ok := analysisCache[rf.path]
	analysisMu.Unlock()
	if ok && c.mtime.Equal(rf.mtime) && c.size == rf.size {
		return c.th
	}
	th := analyzeRollout(rf)
	analysisMu.Lock()
	analysisCache[rf.path] = cachedAnalysis{mtime: rf.mtime, size: rf.size, th: th}
	analysisMu.Unlock()
	return th
}

// loadThreadTitles 从 session_index.jsonl 读线程标题（同一 id 取最后一条）。
func loadThreadTitles() map[string]string {
	titles := map[string]string{}
	f, err := os.Open(indexFile)
	if err != nil {
		return titles
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<16), 4<<20)
	for sc.Scan() {
		var obj struct {
			ID         string `json:"id"`
			ThreadName string `json:"thread_name"`
		}
		if json.Unmarshal(sc.Bytes(), &obj) != nil || obj.ID == "" {
			continue
		}
		if obj.ThreadName != "" {
			titles[obj.ID] = obj.ThreadName
		}
	}
	return titles
}

// buildSnapshot 给界面用的快照：最近 limit 条线程 + 状态。
func buildSnapshot(limit int) snapshot {
	titles := loadThreadTitles()
	st := loadState()
	cfg := loadConfig()
	out := make([]thread, 0, limit)
	for _, rf := range listRollouts(time.Time{}, limit) {
		th := analyzeCached(rf)
		if th.ID == "" {
			continue
		}
		th.Title = titles[th.ID]
		th.Enabled = cfg.threadEnabled(th.ID)
		if e := st.Threads[th.ID]; e != nil {
			th.RetryAt = e.RetryAt
		}
		th.WriterBusy = writerBusy(th.ID)
		out = append(out, th)
	}
	return snapshot{
		Threads:     out,
		LastRun:     st.LastRun,
		GeneratedAt: time.Now().Format("2006-01-02 15:04:05"),
	}
}

// ---------- 会话输出 ----------

const (
	outputLimit           = 40
	outputMaxEntryRunes   = 20000
	outputMaxCommandRunes = 4000
)

// outputEntry 是会话输出里的一条：用户/助手消息、执行记录或回合事件。
type outputEntry struct {
	Key     string `json:"-"`
	Seq     int    `json:"-"`
	Time    string `json:"time,omitempty"`
	Kind    string `json:"kind"` // user / assistant / command / event
	Role    string `json:"role"` // 用户 / 助手 / 执行 / 回合
	Text    string `json:"text"`
	Command string `json:"command,omitempty"`
	Status  string `json:"status,omitempty"`
	Meta    string `json:"meta,omitempty"`
	Output  string `json:"output,omitempty"`
}

type threadOutput struct {
	ThreadID string        `json:"thread_id"`
	Path     string        `json:"path"`
	Entries  []outputEntry `json:"entries"`
	Total    int           `json:"total"`
}

// findRolloutFile 找线程最新的 rollout 文件。
func findRolloutFile(threadID string) string {
	matches, _ := filepath.Glob(filepath.Join(sessionsDir, "*", "*", "*", "rollout-*"+threadID+"*.jsonl"))
	best := ""
	var bestM time.Time
	for _, p := range matches {
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		if best == "" || fi.ModTime().After(bestM) {
			best, bestM = p, fi.ModTime()
		}
	}
	return best
}

func outputTime(ts string) string {
	if ts == "" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
		return t.Local().Format("01-02 15:04:05")
	}
	return ts
}

// parseOutputLine 解析 rollout 里的一行；不是要显示的消息/回合事件时 ok 为 false。
func parseOutputLine(line []byte) (outputEntry, bool) {
	if !bytes.Contains(line, []byte(`"response_item"`)) && !bytes.Contains(line, []byte(`"event_msg"`)) {
		return outputEntry{}, false
	}
	var obj struct {
		Timestamp string          `json:"timestamp"`
		Type      string          `json:"type"`
		Payload   json.RawMessage `json:"payload"`
	}
	if json.Unmarshal(line, &obj) != nil {
		return outputEntry{}, false
	}
	switch obj.Type {
	case "response_item":
		var p struct {
			Type    string `json:"type"`
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if json.Unmarshal(obj.Payload, &p) != nil || p.Type != "message" {
			return outputEntry{}, false
		}
		if p.Role != "user" && p.Role != "assistant" {
			return outputEntry{}, false
		}
		var b strings.Builder
		for _, c := range p.Content {
			if c.Text == "" || (c.Type != "input_text" && c.Type != "output_text" && c.Type != "text") {
				continue
			}
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString(c.Text)
		}
		text := strings.TrimSpace(b.String())
		if text == "" {
			return outputEntry{}, false
		}
		if p.Role == "user" && (strings.HasPrefix(text, "<environment_context>") || strings.HasPrefix(text, "<user_instructions>")) {
			return outputEntry{}, false
		}
		role := "用户"
		if p.Role == "assistant" {
			role = "助手"
		}
		return outputEntry{Time: outputTime(obj.Timestamp), Kind: p.Role, Role: role, Text: truncate(text, outputMaxEntryRunes)}, true
	case "event_msg":
		var p struct {
			Type   string `json:"type"`
			Reason string `json:"reason"`
			Error  *struct {
				Message        string `json:"message"`
				CodexErrorInfo string `json:"codex_error_info"`
			} `json:"error"`
			Item json.RawMessage `json:"item"`
		}
		if json.Unmarshal(obj.Payload, &p) != nil {
			return outputEntry{}, false
		}
		if p.Type == "item_completed" {
			var item commandExecutionItem
			if json.Unmarshal(p.Item, &item) != nil || item.Type != "CommandExecution" {
				return outputEntry{}, false
			}
			return commandOutputEntry(item, obj.Timestamp), true
		}
		var text string
		switch p.Type {
		case "task_started":
			text = "回合开始"
		case "task_complete":
			if p.Error != nil {
				msg := strings.TrimSpace(p.Error.Message)
				code := strings.TrimSpace(p.Error.CodexErrorInfo)
				switch {
				case msg != "":
					text = "回合失败: " + msg
				case code != "":
					text = "回合失败: " + code
				default:
					text = "回合失败"
				}
			} else {
				text = "回合完成"
			}
		case "turn_aborted":
			reason := strings.TrimSpace(p.Reason)
			if reason == "" {
				reason = "unknown"
			}
			text = "回合中断: " + reason
		default:
			return outputEntry{}, false
		}
		return outputEntry{Time: outputTime(obj.Timestamp), Kind: "event", Role: "回合", Text: truncate(text, outputMaxEntryRunes)}, true
	}
	return outputEntry{}, false
}

type commandExecutionItem struct {
	Type      string   `json:"type"`
	Command   []string `json:"command"`
	ParsedCmd []struct {
		Cmd string `json:"cmd"`
	} `json:"parsed_cmd"`
	Status   string `json:"status"`
	ExitCode *int   `json:"exit_code"`
	Duration *struct {
		Secs  float64 `json:"secs"`
		Nanos float64 `json:"nanos"`
	} `json:"duration"`
	AggregatedOutput string `json:"aggregated_output"`
}

// commandOutputEntry 把一条 CommandExecution 记录转成输出条目：命令、状态、退出码、用时和输出。
func commandOutputEntry(item commandExecutionItem, ts string) outputEntry {
	cmd := ""
	for _, pc := range item.ParsedCmd {
		if c := strings.TrimSpace(pc.Cmd); c != "" {
			cmd = c
			break
		}
	}
	if cmd == "" {
		if len(item.Command) >= 3 && (strings.HasSuffix(item.Command[0], "sh") || strings.HasSuffix(item.Command[0], "zsh") || strings.HasSuffix(item.Command[0], "bash")) {
			cmd = item.Command[2]
		} else {
			cmd = strings.Join(item.Command, " ")
		}
	}
	cmd = strings.TrimSpace(cmd)
	status := item.Status
	switch status {
	case "completed":
		status = "已完成"
	case "failed":
		status = "失败"
	case "in_progress":
		status = "进行中"
	case "":
		status = "已记录"
	}
	metaParts := []string{status}
	if item.ExitCode != nil {
		metaParts = append(metaParts, fmt.Sprintf("退出码 %d", *item.ExitCode))
	}
	if item.Duration != nil {
		secs := item.Duration.Secs + item.Duration.Nanos/1e9
		if secs >= 0.05 {
			metaParts = append(metaParts, fmt.Sprintf("用时 %.1fs", secs))
		}
	}
	meta := strings.Join(metaParts, " · ")
	out := truncate(strings.TrimSpace(item.AggregatedOutput), outputMaxCommandRunes)
	var b strings.Builder
	b.WriteString("$ ")
	b.WriteString(cmd)
	b.WriteString("\n")
	b.WriteString(meta)
	if out != "" {
		b.WriteString("\n")
		b.WriteString(out)
	}
	return outputEntry{
		Time:    outputTime(ts),
		Kind:    "command",
		Role:    "执行",
		Text:    truncate(b.String(), outputMaxEntryRunes),
		Command: cmd,
		Status:  status,
		Meta:    meta,
		Output:  out,
	}
}

type cachedThreadOutput struct {
	offset  int64
	modTime time.Time
	entries []outputEntry // 按时间顺序，保留最近若干条
	total   int
}

var (
	outputCacheMu sync.Mutex
	outputCache   = map[string]cachedThreadOutput{}
)

func buildThreadOutput(out threadOutput, entries []outputEntry, total, limit int) threadOutput {
	if limit > 0 && len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}
	res := make([]outputEntry, len(entries))
	for i := range entries {
		e := entries[len(entries)-1-i]
		if e.Seq > 0 {
			e.Key = strconv.Itoa(e.Seq)
		} else {
			e.Key = strconv.Itoa(i)
		}
		res[i] = e
	}
	out.Entries = res
	out.Total = total
	return out
}

// loadThreadOutput 从 rollout 文件里读最近 limit 条用户/助手消息和回合事件，新的在前。
// 文件只追加时按上次读完的偏移增量解析，避免定时刷新反复扫描整个大文件。
func loadThreadOutput(threadID string, limit int) (threadOutput, error) {
	outputCacheMu.Lock()
	defer outputCacheMu.Unlock()

	path := findRolloutFile(threadID)
	out := threadOutput{ThreadID: threadID, Path: path}
	if path == "" {
		return out, fmt.Errorf("找不到这个会话的 rollout 文件")
	}
	f, err := os.Open(path)
	if err != nil {
		return out, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return out, err
	}

	keep := outputLimit
	if limit > keep {
		keep = limit
	}
	c, ok := outputCache[path]
	if ok && c.offset == fi.Size() && c.modTime.Equal(fi.ModTime()) {
		return buildThreadOutput(out, c.entries, c.total, limit), nil
	}

	var entries []outputEntry
	total := 0
	start := int64(0)
	if ok && c.offset > 0 && c.offset <= fi.Size() {
		start = c.offset
		entries = append([]outputEntry(nil), c.entries...)
		total = c.total
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return out, err
	}
	r := bufio.NewReaderSize(f, 1<<20)
	offset := start
	for {
		line, rerr := r.ReadBytes('\n')
		if len(line) > 0 {
			if line[len(line)-1] != '\n' {
				// 末尾还没写完的半行，等下次刷新再读。
				break
			}
			offset += int64(len(line))
			if e, ok := parseOutputLine(line); ok {
				total++
				e.Seq = total
				entries = append(entries, e)
				if len(entries) > keep {
					entries = entries[len(entries)-keep:]
				}
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return out, rerr
		}
	}
	outputCache[path] = cachedThreadOutput{offset: offset, modTime: fi.ModTime(), entries: entries, total: total}
	return buildThreadOutput(out, entries, total, limit), nil
}

// ---------- 报错提示解析 ----------

const (
	// retryBuffer 让额度重置后的重试晚一分钟执行，避开重置瞬间仍被判定超限。
	retryBuffer = time.Minute
	// retryJustPassed 重置时间刚过这么久时，下一分钟再试，而不是跳到明天。
	retryJustPassed = 5 * time.Minute
)

var retryRe = regexp.MustCompile(`(?i)try again at\s+(([A-Za-z]{3})[a-z]*\s+(\d{1,2})(?:st|nd|rd|th)?,?\s+(\d{4})\s+)?(\d{1,2}):(\d{2})\s*(AM|PM)`)

// parseRetryTime 从报错文案里解析下一次执行时间，比如：
// "try again at Dec 27th, 2026 1:20 AM" → 1:21 AM；
// "try again at 6:42 PM" → 以 ref（通常是报错时间）为基准算当天/次日，再加一分钟。
func parseRetryTime(msg string) (time.Time, bool) {
	return parseRetryTimeAt(msg, time.Now())
}

func parseRetryTimeAt(msg string, ref time.Time) (time.Time, bool) {
	m := retryRe.FindStringSubmatch(msg)
	if m == nil {
		return time.Time{}, false
	}
	hour, err1 := strconv.Atoi(m[5])
	min, err2 := strconv.Atoi(m[6])
	if err1 != nil || err2 != nil {
		return time.Time{}, false
	}
	hour %= 12
	if strings.EqualFold(m[7], "PM") {
		hour += 12
	}
	if m[1] != "" {
		monStr := strings.ToUpper(m[2][:1]) + strings.ToLower(m[2][1:])
		mon, err := time.Parse("Jan", monStr)
		if err != nil {
			return time.Time{}, false
		}
		day, _ := strconv.Atoi(m[3])
		year, _ := strconv.Atoi(m[4])
		return time.Date(year, mon.Month(), day, hour, min, 0, 0, time.Local).Add(retryBuffer), true
	}
	t := time.Date(ref.Year(), ref.Month(), ref.Day(), hour, min, 0, 0, time.Local).Add(retryBuffer)
	if !t.After(ref) {
		if ref.Sub(t) <= retryJustPassed {
			// 重置时间刚过（比如 00:01 重试仍失败，提示 12:00 AM）：下一分钟再试，不要跳到明天。
			t = ref.Truncate(time.Minute).Add(time.Minute)
		} else {
			t = t.AddDate(0, 0, 1)
		}
	}
	return t, true
}

// ---------- resume ----------

func runResume(t thread, cfg config) (int, string) {
	timeout := time.Duration(cfg.ResumeTimeoutMinutes * float64(time.Minute))
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, codexBin(), "exec", "resume", t.ID, cfg.Prompt, "--all", "--skip-git-repo-check")
	if t.Cwd != "" {
		if st, err := os.Stat(t.Cwd); err == nil && st.IsDir() {
			cmd.Dir = t.Cwd
		}
	}
	out, err := cmd.CombinedOutput()
	rc := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			rc = ee.ExitCode()
		} else {
			rc = -1
		}
	}
	return rc, string(out)
}

// ---------- 巡检引擎 ----------

type engine struct {
	mu      sync.Mutex
	running bool
	lastRun time.Time
}

var eng = &engine{}

// loop 按配置的间隔巡检；排定的重试时间到了就提前醒来只跑那个线程。
func (e *engine) loop(stop <-chan struct{}) {
	for {
		wait, only := e.nextWake()
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
			e.runOnce(only, only != "")
		case <-stop:
			timer.Stop()
			return
		}
	}
}

func (e *engine) nextWake() (time.Duration, string) {
	cfg := loadConfig()
	st := loadState()
	now := time.Now()
	interval := time.Duration(cfg.IntervalMinutes * float64(time.Minute))
	e.mu.Lock()
	next := now // 刚启动先跑一轮
	if !e.lastRun.IsZero() {
		next = e.lastRun.Add(interval)
	}
	e.mu.Unlock()
	only := ""
	for tid, ts := range st.Threads {
		if ts.RetryAt == "" || !cfg.threadEnabled(tid) {
			continue
		}
		t, err := time.ParseInLocation("2006-01-02T15:04", ts.RetryAt, time.Local)
		if err != nil {
			continue
		}
		if t.Before(next) {
			next = t
			only = tid
		}
	}
	if next.Before(now) {
		next = now
	}
	return time.Until(next), only
}

// runOnce 巡检一轮：只传了 only 就只处理那个线程。
func (e *engine) runOnce(only string, force bool) {
	e.mu.Lock()
	if e.running {
		e.mu.Unlock()
		return
	}
	e.running = true
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		e.running = false
		e.lastRun = time.Now()
		e.mu.Unlock()
	}()

	st := loadState()
	day := time.Now().Format("2006-01-02")

	var files []rolloutFile
	if only != "" {
		files = listRollouts(time.Time{}, 0)
	} else {
		files = listRollouts(time.Now().Add(-watchWindow), 0)
	}
	logLine(fmt.Sprintf("开始巡检：%d 个线程%s", len(files), map[bool]string{true: "（仅 " + shortID(only) + "）", false: ""}[only != ""]))

	acted := 0
	matched := false
	for _, rf := range files {
		if only != "" && !strings.Contains(filepath.Base(rf.path), only) {
			continue
		}
		th := analyzeCached(rf)
		if th.ID == "" {
			continue
		}
		matched = true
		cfg := loadConfig()
		if !cfg.threadEnabled(th.ID) {
			if entry := st.Threads[th.ID]; entry != nil && entry.RetryAt != "" {
				entry.RetryAt = ""
				st.Threads[th.ID] = entry
				saveState(st)
				logLine(fmt.Sprintf("  [%s] %s 自动守护已关闭，清除排定的重试", th.Status, th.ID))
			} else {
				logLine(fmt.Sprintf("  [%s] %s 自动守护已关闭，跳过", th.Status, th.ID))
			}
			continue
		}
		entry := threadStateForDay(st.Threads[th.ID], day)

		if th.Status == "ok" {
			if entry.RetryAt != "" {
				entry.RetryAt = ""
				st.Threads[th.ID] = entry
				saveState(st)
				logLine(fmt.Sprintf("  [ok] %s 已恢复，清除排定的重试", th.ID))
			}
			continue
		}
		if th.Status == "running" || th.Status == "unreadable" {
			// 正在跑 / 读不了：清掉到期的 retry_at，免得 nextWake 原地空转
			if entry.RetryAt != "" {
				entry.RetryAt = ""
				st.Threads[th.ID] = entry
				saveState(st)
			}
			continue
		}
		logLine(fmt.Sprintf("  [%s] %s %s", th.Status, th.ID, th.Reason))

		// 报错文案里带重试时间（如用量上限）→ 记下来，到点再试，中间不白费
		if th.Status == "failed" {
			ref := time.Now()
			if th.Mtime > 0 {
				ref = time.Unix(int64(th.Mtime), 0)
			}
			if when, ok := parseRetryTimeAt(th.ErrorMsg, ref); ok && when.After(time.Now()) {
				iso := when.Format("2006-01-02T15:04")
				if entry.RetryAt != iso {
					entry.RetryAt = iso
					st.Threads[th.ID] = entry
					saveState(st)
					logLine("    -> 按报错提示排定重试: " + when.Format("01-02 15:04"))
				}
				logLine("    -> 报错提示要到 " + when.Format("01-02 15:04") + " 才能重试，本轮跳过")
				continue
			}
			if entry.RetryAt != "" {
				entry.RetryAt = ""
				st.Threads[th.ID] = entry
			}
		}

		if writerBusy(th.ID) {
			logLine("    -> 线程被 Codex 客户端占用（writer lock），本轮跳过")
			continue
		}
		if entry.Attempts >= cfg.MaxAttemptsPerDay {
			logLine(fmt.Sprintf("    -> 今日已 resume %d 次，达到上限", entry.Attempts))
			continue
		}
		cooldown := time.Duration(cfg.CooldownMinutes * float64(time.Minute))
		if entry.LastAttempt > 0 && !force && time.Since(time.Unix(int64(entry.LastAttempt), 0)) < cooldown {
			logLine(fmt.Sprintf("    -> 距上次 resume %d 分钟，冷却中，跳过", int(time.Since(time.Unix(int64(entry.LastAttempt), 0)).Minutes())))
			continue
		}

		rc, out := runResume(th, cfg)
		if strings.Contains(out, "already has an active writer") {
			logLine("    -> 线程被 Codex 客户端占用，本轮跳过")
			continue
		}
		entry.Attempts++
		entry.LastAttempt = float64(time.Now().Unix())
		entry.LastRC = rc
		entry.LastStatus = th.Status
		entry.LastReason = truncate(th.Reason, 200)
		st.Threads[th.ID] = entry
		acted++
		logLine(fmt.Sprintf("    -> resume 退出码 %d%s", rc, detailSuffix(out)))
	}

	if only != "" && !matched {
		if e := st.Threads[only]; e != nil && e.RetryAt != "" {
			e.RetryAt = ""
			saveState(st)
			logLine("  [" + shortID(only) + "] 找不到 rollout 文件，清除排定的重试")
		}
	}

	st.LastRun = time.Now().Format("2006-01-02 15:04:05")
	st.LastChecked = len(files)
	st.LastActed = acted
	saveState(st)
	logLine(fmt.Sprintf("巡检结束：处理 %d 个失败线程", acted))
}

func detailSuffix(out string) string {
	if d := resumeErrorDetail(out); d != "" {
		return " — " + d
	}
	return ""
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

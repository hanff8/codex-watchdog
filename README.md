# Codex 守护

一个 Go 程序（[MyGo](https://github.com/egoist/mygo) 原生 UI），界面和巡检引擎在同一个二进制里：
打开窗口就按设定的间隔自动巡检 Codex 线程，发现失败就 `codex exec resume` 续跑。没有 Python、没有 launchd。

## 判定规则

数据来自每个线程的 rollout 文件（`~/.codex/sessions/YYYY/MM/DD/rollout-*.jsonl`）里最后一个回合事件
（`task_started` / `task_complete` / `turn_aborted`）：

| 情况 | 判定 | 处理 |
| --- | --- | --- |
| `task_complete` 且 `error` 非空（如 `usage_limit_exceeded`、`response_stream_disconnected`） | 任务失败 | resume |
| `task_started` 之后没有 `task_complete` / `turn_aborted`，且文件 3 分钟没再写入 | 流处理失败 | resume |
| `turn_aborted` 且 `reason=interrupted` | 用户手动中断 | 跳过 |
| 其他 | 正常 | 跳过 |

自动巡检只看最近 24 小时更新过的线程；界面列表显示最近 30 条（不限于今天）。

## 续跑与重试

- 续跑执行 `codex exec resume <thread-id> "继续" --all --skip-git-repo-check`，工作目录用线程自己的 cwd。
- 报错文案里带重试时间（如用量上限的 `try again at Dec 27th, 2026 1:20 AM`，或同日的 `try again at 6:42 PM`），
  引擎会解析出那个时间并**往后推一分钟**记在 `retry_at`（例如提示 `6:20 AM` 就在 `6:21` 再试，避开额度重置瞬间），到点自动再试一轮；提示时间没到之前不白费额度。
- 线程被 Codex 客户端持有 writer lock（`~/.codex/thread-writer-locks/<id>.lock`）时跳过，
  等客户端放锁后的下一轮再续。

## 保护与约束

- **活动线程不碰**：rollout 文件 3 分钟内还在写入 → 认为正在跑，跳过。
- **冷却**：同一线程两次 resume 至少间隔 `cooldown_minutes`（默认 = 巡检间隔，每轮最多试一次）。
- **上限**：同一线程每天最多 resume `max_attempts_per_day` 次。
- **超时**：单次 resume 最多跑 `resume_timeout_minutes` 分钟。
- **单轮不重入**：上一轮 resume 没跑完，下一轮直接跳过。

## 配置

`~/.codex/watchdog/config.json`，不写就用默认值：

```json
{
  "interval_minutes": 30,
  "cooldown_minutes": 30,
  "max_attempts_per_day": 24,
  "prompt": "继续",
  "resume_timeout_minutes": 20,
  "open_at_login": false,
  "run_in_background": false,
  "disabled_threads": {}
}
```

界面右上角「巡检间隔」下拉框直接改（5 分钟 ~ 2 小时），写回 config.json；`cooldown_minutes` 不写时跟随间隔。

- **每个会话的自动守护开关**：卡片上的「自动守护」开关。关闭后线程 ID 记进 `disabled_threads`，daemon 不会自动巡检/续跑它，也不会为它排定或唤醒重试；手动「继续」按钮仍然可用。
- **开机自启**：界面上的「开机自启」勾选框，通过系统登录项注册（macOS 登录项、Linux XDG autostart、Windows Run 项），写入 `open_at_login`。macOS 需要打包后的 `.app`。
- **后台执行**：界面上的「后台执行」勾选框，写入 `run_in_background`。开启后关闭窗口只是隐藏，程序继续在后台巡检，菜单栏/托盘图标可重新打开主窗口或退出；开机自启拉起且开启后台执行时，启动不弹窗口。关闭该选项后，关闭窗口会退出程序。

## 文件

- `client/` — Go 源码（`main.go` 界面，`watchdog.go` 巡检引擎）与打包产物
- `~/.codex/watchdog/config.json` — 配置
- `~/.codex/watchdog/state.json` — 每个线程的尝试次数、上次尝试时间、排定的重试时间
- `~/.codex/watchdog/watchdog.log` — 巡检日志

## 开发与打包

```bash
cd ~/Projects/DailySpark/codex-watchdog/client
go test ./...        # 无窗口测试
go tool mygo dev     # 开发（热重载）
go tool mygo build   # 打包 → build/darwin-arm64/Codex 守护.app + dmg
```

## 界面

- 每 15 秒静默刷新快照；有失败线程被客户端占锁时 5 秒一次。
- 每条线程一张卡片：标题、状态（正常 / 任务失败 / 流处理失败 / 中断 / 运行中）、线程 ID、
  更新时间、cwd、失败原因（已知错误换成中文描述）、「自动守护」开关。
- 卡片上的「查看输出」按钮：不用打开 Codex 客户端，直接读取该线程的 rollout 文件，在弹窗里显示最近 40 条用户/助手消息、命令执行记录（`CommandExecution`：命令、状态、退出码、用时和输出）和回合事件（`task_started` / `task_complete` / `turn_aborted`），文本可选中复制。执行记录默认折叠成「已运行 …」一行，点击展开查看完整命令、状态、用时和输出；自动刷新不会折叠已展开的记录。弹窗打开时每 3 秒自动增量刷新，也可以手动点「刷新」。
- 可续跑的线程有「继续」按钮，点击即执行 resume，完成后自动刷新并弹 toast。
- 排定了重试的线程会显示「已按报错提示排定 12-27 01:20 自动重试」；自动守护关闭时不显示。
- 顶部有「开机自启」「后台执行」两个全局选项。
- 只允许运行一个实例：再次打开应用会显示已有主窗口，避免两个 daemon 同时续跑。

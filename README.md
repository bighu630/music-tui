# 🎵 music-tui

一个基于 YouTube 的终端音乐播放器：搜索即播、同步歌词、播放队列、播放列表与历史，全部在一个 TUI 里完成。播放列表也支持添加本地音频（文件/目录扫描，mpv 直接播放）。

> A terminal music player for YouTube, built with Go & Bubble Tea — search, queue, synced lyrics, playlists and history, all in one TUI. Local audio files can be added to playlists (file/directory scan) and played directly via mpv.

https://github.com/user-attachments/assets/16f24f0f-6a86-4493-9ecd-60b59ad62277

## 📦 依赖

| 依赖                                       | 用途                 | 安装                                                                                                        |
| ------------------------------------------ | -------------------- | ----------------------------------------------------------------------------------------------------------- |
| [mpv](https://mpv.io/)                     | 播放后端（音频输出） | Linux：`sudo apt install mpv`（dnf/pacman 同理）· macOS：`brew install mpv` · Windows：`winget install mpv` |
| [yt-dlp](https://github.com/yt-dlp/yt-dlp) | YouTube 搜索与取流   | Linux：`sudo apt install yt-dlp` · macOS：`brew install yt-dlp` · Windows：`pip install yt-dlp`             |

启动时自动检测，缺失会报错并提示对应平台的安装命令。

**可选**：OpenAI API key（启用 AI 歌词增强）、Chrome/Edge 等浏览器 cookie（用于 YT Music 歌单同步）。

## 🔨 构建与安装

需要 Go 1.25+：

```bash
go build -o music-tui .
./music-tui
```

## ⚙️ 配置

配置文件在首次运行时自动生成：`~/.config/music-tui/config.json`（macOS 为 `~/Library/Application Support/music-tui/`，Windows 为 `%AppData%`）。

```json
{
  "cache": {
    "enabled": true,
    "max_entries": 100,
    "dir": "/home/you/.cache/music-tui"
  },
  "openai": {
    "api_key": "",
    "model": "gpt-4o-mini",
    "base_url": ""
  },
  "ytdlp": {
    "headers": {},
    "path": "",
    "proxy": ""
  },
  "log": {
    "level": "info"
  }
}
```

| 配置项              | 说明                                                                                                                                  |
| ------------------- | ------------------------------------------------------------------------------------------------------------------------------------- |
| `cache.enabled`     | 音频缓存总开关（默认开）                                                                                                              |
| `cache.max_entries` | 缓存歌曲数上限，超出按 LRU 淘汰（默认 100）                                                                                           |
| `cache.dir`         | 缓存目录（默认 `~/.cache/music-tui`，删掉即清空缓存）                                                                                 |
| `openai.api_key`    | OpenAI 协议兼容服务的 API key；**留空 = 禁用 AI 歌词增强**（仍会用 lrclib + 网易云/QQ/酷狗/咪咕并发匹配，未命中再以 lyrics.ovh 纯文本兜底） |
| `openai.model`      | 模型名（默认 `gpt-4o-mini`）                                                                                                          |
| `openai.base_url`   | 兼容服务地址，可填 DeepSeek（`https://api.deepseek.com/v1`）等任何 OpenAI 协议兼容服务                                                |
| `ytdlp.headers`     | 附加到每次 yt-dlp 调用的 HTTP 头（可选）                                                                                              |
| `ytdlp.path`        | yt-dlp 可执行文件路径；**空 = 用 PATH 查找 `yt-dlp`**（默认）；配置了则只检测/使用该路径（如 `/usr/local/bin/yt-dlp`）                |
| `ytdlp.proxy`       | 代理 URL（`http://` / `https://` / `socks5://` 等，如 `http://127.0.0.1:7890`、`socks5://127.0.0.1:1080`）；**空 = 不走代理**（默认） |
| `log.level`         | 日志级别：`debug` / `info` / `warn` / `error`                                                                                         |

`ytdlp.path` 与 `ytdlp.proxy` 生效范围：搜索、歌单拉取、缓存下载、mpv 播放取流，以及启动时的依赖检测（path 配置了但路径无效会在启动时报错；移除该配置项即回落到 PATH 查找）。

歌词匹配为多源并发：`lrclib`（同步 LRC）与网易云、QQ 音乐、酷狗、咪咕（匿名接口，同步 LRC）同时查询，候选歌名/歌手需与曲目相关且时长差 ≤3s，首个命中即用；全部未命中时用 `lyrics.ovh` 的纯文本歌词兜底（无时间轴，静态展示、不参与高亮）。纯文本歌词不写入本地 LRC 缓存，因此不支持歌词时间偏移。

## 🖼️ 封面渲染

首页封面把高清源图（YouTube `maxresdefault` / 本地内嵌封面）以**等比例缩放**适配固定
30×17 的封面框：不超出、不裁切、不畸变。渲染方式按终端能力自动选择，也可用环境变量强制：

| 终端                          | 默认渲染           | 说明                                                                |
| ----------------------------- | ------------------ | ------------------------------------------------------------------- |
| kitty（及 ghostty / wezterm / rio） | 真图（协议内联） | 自动启用：封面按像素等比例显示，最清晰                              |
| foot / konsole / 其它         | 像素风（半块自绘） | 任何终端稳定；256 色 SGR，等比例居中，不依赖终端图形协议            |

**环境变量**（优先级最高，覆盖自动探测）：

| 变量                | 取值                        | 说明                                              |
| ------------------- | --------------------------- | ------------------------------------------------- |
| `MUSIC_TUI_COVER`   | `kitty` / `halfblocks` | 强制使用 Kitty 真图或半块字符马赛克 |
| `MUSIC_TUI_CELL_W`  | 正整数（像素）              | 覆盖终端字符格宽度（协议真图尺寸换算用）          |
| `MUSIC_TUI_CELL_H`  | 正整数（像素）              | 覆盖终端字符格高度                                  |

示例：

```bash
MUSIC_TUI_COVER=halfblocks music-tui  # 强制像素风（任何终端）
```

旧配置 `MUSIC_TUI_COVER=sixel` 会显示半块字符马赛克。

## 🚀 使用方法

启动后进入首页。顶部为页面标签，底部常驻状态栏（歌曲名 + 当前歌词行 + 播放状态）。

### 后台守护进程与 MPRIS（Linux）

Linux 版采用类似 mpd/mpc 的结构：**后台 daemon 持有 mpv、播放队列、播放状态、
会话、历史、歌单、YT Music 同步与 MPRIS 服务**；TUI 只是前端（`--daemon` 模式则
完全无界面）。

- 直接运行 `music-tui`：优先连接已存在的后台；没有则自动拉起一个。
  TUI 退出时只结束**自己拉起**的后台；独立启动的后台继续常驻播放。
- 独立常驻：`music-tui --daemon`（可配合 systemd/`nohup` 等）。它忽略 SIGHUP，
  `SIGINT`/`SIGTERM` 正常退出；期间 MPRIS 服务名
  `org.mpris.MediaPlayer2.music-tui` 对系统媒体控件可用。
- daemon 启动时默认暂停：mpv 启动即置暂停，恢复的会话也以暂停态加载；
  MPRIS `PlaybackStatus` 会报告 `Paused`（无曲目空闲时为 `Stopped`），
  此时媒体键/`PlayPause` 可正常恢复播放。
- 歌词获取（多源确定性匹配 + 可选 AI 增强识别）、歌词缓存与 AI/手动标题
  覆盖也在后台：多个 TUI 不会各自重复调用 AI，TUI 不在时 MPRIS 标题仍能
  更新。TUI 负责歌词展示/滚动/偏移，`Ctrl+Shift+I/O/P` 等操作经 IPC 交给后台。
- 允许多个 TUI 同时连接同一后台（Linux 下 TUI 不再持单实例锁），队列/进度/
  歌单/历史同步显示；任意客户端的操作对所有客户端生效。
- 若后台是由某个 TUI 自动拉起的，该 TUI 退出仍会结束后台（其他已连接客户端
  会显示「后台已退出」并退出）；需要长期常驻请独立运行 `music-tui --daemon`。
- Linux 下这些数据由后台持有，TUI 不再写本地会话文件；后台启动时自动恢复会话。
- macOS / Windows 不拆分进程，保持单进程运行（也没有 MPRIS）。

### 全局键位

| 键                                       | 功能                                       |
| ---------------------------------------- | ------------------------------------------ |
| `Tab` / `Shift+Tab`                     | 切换页面（循环）                           |
| `Ctrl+←` / `Ctrl+→`                     | 上一首 / 下一首（全局，任意页面生效）     |
| `Ctrl+Shift+←` / `Ctrl+Shift+→`         | 歌词时间 -0.5s / +0.5s（全局；同步改写本地 LRC 缓存，下次播放同一首生效） |
| `1` ~ `5`                                | 直达首页 / 队列 / 播放列表 / 搜索 / 历史   |
| `空格`                                   | 播放 / 暂停                                |
| `a`                                      | 把选中歌曲加入队列或播放列表（弹出选择器） |
| `q` / `Ctrl+C`                           | 退出（自动保存队列与进度）                 |

### 首页

| 键        | 功能                                       |
| --------- | ------------------------------------------ |
| `←` / `→` | 快退 / 快进 5 秒（也可点击进度条）         |
| `,` / `.`（也支持中文 `，` / `。`）   | 上一首 / 下一首                            |
| `m`       | 切换播放模式（列表循环 / 随机 / 单曲循环） |
| `Ctrl+Shift+I` | 重新获取当前歌曲歌词：清除该曲缓存，从 AI 重新分析标题开始 |
| `Ctrl+Shift+O` | 弹窗手动输入歌手和歌名后获取歌词（跳过 AI；手动结果会记住，下次同曲直接复用） |
| `Ctrl+Shift+P` | 删除当前歌曲的歌词缓存并清空歌词展示 |

### 搜索页

搜索结果按「歌曲 / 播放列表 / 歌手」分类展示：默认歌曲；平台返回播放列表或歌手时
才出现对应分类。播放列表与歌手默认收起，展开后子歌曲缩进显示。

| 键                | 功能                                   |
| ----------------- | -------------------------------------- |
| `Enter`           | 搜索；播放选中歌曲；展开/收起选中分组  |
| `p`               | 播放选中项；选中播放列表/歌手时播放整个列表 |
| `a`               | 添加选中项到队列/播放列表，或新建列表；选中播放列表/歌手时整列表添加 |
| `Tab` / `Shift+Tab` | 结果分类间切换（输入框失焦时）；否则切页 |
| `Esc`             | 聚焦输入框                             |

选中播放列表/歌手条目时，`p` 播放整个列表，`a` 把整个列表加入已有或新建的本地播放列表；
选中分组下的单曲时，`p`/`a` 只作用于该曲。

### 队列页

| 键            | 功能                                                     |
| ------------- | -------------------------------------------------------- |
| `Enter` / `p` | 跳转播放选中曲目（保留队列）                             |
| `d` / `c`     | 删除选中曲目 / 清空队列                                  |
| `s`           | 切换顺序 / 随机 / 单曲循环                               |
| `/`           | 过滤（实时筛选，`Enter` 确认，`Esc` 退出）               |
| `m`           | 移动模式：`↑↓←→` / `hjkl` 移动歌曲，`Enter` / `Esc` 结束 |

### 历史页

| 键            | 功能                |
| ------------- | ------------------- |
| `Enter` / `p` | 重播选中记录        |
| `d` / `c`     | 删除单条 / 清空历史 |
| `/`           | 过滤                |

### 播放列表页

| 键              | 功能                                                            |
| --------------- | --------------------------------------------------------------- |
| `Enter`         | 概览：进入列表详情；详情：从选中曲播放整个列表                  |
| `p`             | 概览：播放整个列表；详情：同 `Enter`                            |
| `l`             | 添加本地音乐目录：自动新建「本地-<目录名>」列表并导入（仅目录） |
| `n` / `r` / `d` | 新建 / 重命名 / 删除列表（详情页 `d` 为移除歌曲）               |
| `Esc` / `←`     | 详情页返回概览                                                  |
| `s` / `y` / `u` | YT Music：登录设置 / 同步全部歌单 / 导入歌单链接（概览页）      |
| `r`             | 刷新当前列表（详情页，仅 YT Music 同步列表）                    |

## 📂 数据与日志

| 内容                                       | 位置                                                                                      |
| ------------------------------------------ | ----------------------------------------------------------------------------------------- |
| 配置文件                                   | `~/.config/music-tui/config.json`                                                         |
| 播放历史 / 会话 / 播放列表 / YT Music 登录 | `~/.config/music-tui/`（`history.json` / `session.json` / `playlists.json` / `ytm.json`） |
| 音频缓存（含封面、歌词/AI 识别缓存）       | `~/.cache/music-tui/`                                                                     |
| 日志                                       | `/tmp/music-tui.log`（自动轮转）                                                          |
| Linux 后台运行目录                         | `$XDG_RUNTIME_DIR/music-tui/`（未设置时 `/tmp/music-tui-<uid>/`）：`daemon.sock` / `daemon.lock` / `daemon-start.log` |

## 进阶

歌词识别错误： 修改~/.cache/music-tui/lyrics/ai.jsonl 中对应的条目
ai.jsonl 中没有问题，修改~/.cache/music-tui/lyrics/lrc 目录下吗对应的lrc文件， 文件名为ai.jsonl 中对应的 title-歌手名.lrc

## ⚠️ 免责声明

本项目为个人自用工具，仅供学习交流。所有音乐、歌词与封面内容版权归原平台及权利人所有。

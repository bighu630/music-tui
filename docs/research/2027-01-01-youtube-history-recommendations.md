# YouTube / YouTube Music 历史记录与推荐列表可行性调研

> 调研日期：2027-01-01  
> 调研范围：YouTube 观看历史、YouTube Music 听歌历史、YouTube Music 首页 / 接下来播放 / 相关推荐 / 电台 Mix、YouTube 首页推荐与相关视频。  
> 结论依据：官方文档、官方 discovery 文档、ytmusicapi / yt-dlp 源码与项目 issue；不写业务代码，不依赖本地是否安装 yt-dlp 来下结论。

**证据等级约定**

- **官方**：Google / YouTube 官方文档、帮助中心、官方 API discovery 文档。
- **项目源码**：ytmusicapi / yt-dlp 当前源码或测试；属于非官方社区实现，但能准确说明“这个库能做什么”。
- **维护者答复 / 项目 issue**：ytmusicapi 维护者在 issue 中的明确回复。
- **社区逆向**：只在第三方代码中观察到、官方没有公开文档的接口或标识。
- **推测 / 待验证**：没有找到足够一手证据，不能当作确定事实。

**本次检索覆盖的版本（用于判断时效性）**

- YouTube Data API v3 discovery 文档 revision `20261222`（2027-01-01 读取）。
- ytmusicapi `master` commit `7ae8f3f36bf75d2b98e404a741833ed01b385843`（2026-12-25）。
- yt-dlp `master` commit `526601c4a3910b18638c9def33cb677dfa901317`（2026-12-26）。
- 本地环境另有 yt-dlp `2026.12.14`；本文结论以 master 源码为准，不以本机安装为前提。

---

## 1. 结论速览

| 能力 | 官方 API | 可落地路径 | 需要登录 | 复杂度 | 主要风险 / 硬限制 |
|---|---|---|---|---|---|
| YouTube 观看历史 | **不可用**。`watchHistory` / `watchLater` 播放列表已不可读，`playlistItems.list` 返回空 | yt-dlp `:ythistory`（cookies）；Google Takeout（手动导出） | 需要 cookies | 中 | 非官方接口、ToS 风险；网页结构变化；无精确时间戳保证 |
| YouTube Music 听歌历史 | **无官方 YouTube Music API**；Data API 也不提供 | ytmusicapi `get_history()`，InnerTube `FEmusic_history` | 需要浏览器 cookie 登录 | 中 | 约 200 条、无分页；无精确时间；关闭 watch history 时服务端直接报错；接口非官方 |
| YTM 首页推荐 | 无 | ytmusicapi `get_home()`，`FEmusic_home` | 个性化内容需登录；匿名可拿部分通用内容 | 中高 | 分区、结构、内容每天变化；解析易随页面改版失效 |
| YTM 接下来播放 | 无 | ytmusicapi `get_watch_playlist()`，InnerTube `next` | 视内容而定；个性化电台建议登录 | 中 | 队列是动态的；radio 每次调用都不同；需处理不可播放条目 |
| YTM 相关推荐 | 无 | ytmusicapi `get_song_related()`，使用 watch playlist 返回的 `related` browseId | 实现不强制登录；匿名是否稳定待验证 | 中 | browseId 不是固定常量；分区内容随版本变化 |
| YTM 电台 / Mix | 无 | `get_watch_playlist(..., radio=True)`；默认 `RDAMVM<videoId>` | 登录更稳定 | 中高 | 结果不可复现；Mix 可能发生变化；yt-dlp 对 YTM 电台支持未文档化 |
| YouTube 首页推荐 | **不可用**。`activities.list?home=true` 自 2016 年起失效 | 无可靠官方库。yt-dlp `:ytrec` 的测试结果是“重定向到首页、默认 0 条” | cookies + visitorData | 高 | 不建议作为数据源；不可复现、受登录与反自动化影响 |
| YouTube 相关视频 | **不可用**。`search.list.relatedToVideoId` 已于 2023-08-07 停止支持 | 无官方替代；网页 InnerTube `next` 未由 yt-dlp 暴露为“相关视频列表” | cookies | 高 | 未找到稳定、受支持的一手路径；不建议投入 |
| 公共搜索 / 热门图表 | 可用 | Data API `search.list`、`videos.list`、`videoCategories.list` | 公开数据用 API key 即可；个人数据要 OAuth | 低 | 有配额；`mostPopular` 不是个性化推荐；2025-07-21 起内容已调整 |

**一句话结论**

1. **YouTube 官方 Data API 不提供观看历史，也不提供个性化推荐或相关视频。** 这不是“没找到正确 scope”，而是官方明确移除 / 未开放的能力。
2. **YouTube Music 没有官方 API。** 目前最可行的“可编程”路径是仿照 ytmusicapi 的 InnerTube 请求，沿用 music-tui 现有的 cookie + SAPISIDHASH 鉴权。
3. **YTM 历史、首页、接下来播放、相关推荐、电台都能通过 InnerTube 拿到**，但都属于社区逆向、无官方契约，且受登录、cookie 有效期和页面改版影响。
4. **YouTube 首页推荐和相关视频不建议走 InnerTube / yt-dlp。** yt-dlp 明确支持 `:ythistory`，但 `:ytrec` 的说明是“Recommended - redirects to home page”，测试甚至预期为空；没有稳定可依赖的实现。
5. **YouTube 与 YouTube Music 历史不是两套互不相干的数据。** 官方明确 watch history 设置在两个服务间同步，YTM 统计与推荐也使用“跨 YouTube 服务”的观看历史；YTM 历史页是音乐场景的视图。至于哪些具体条目会在两个页面完整出现，官方没有逐条文档化，需实测确认。

---

## 2. YouTube 观看历史

### 2.1 官方 Data API：明确不可读

结论：**YouTube Data API v3 不能读取用户的观看历史，也没有可授予的 OAuth scope 可以开放它。**

证据来自官方 API revision history：

- 2016-09-12 起，`channel.contentDetails.relatedPlaylists.watchHistory` 和 `watchLater` 对任何频道都只返回 `HL` / `WL`，即使请求者是频道所有者；  
  `playlists.list` / `playlistItems.list` 对这两个播放列表返回空列表。
- 官方同时还删除了 `playlistItems.list` 的 `watchHistoryNotAccessible`、`watchLaterNotAccessible` 错误文档，并说明“watch history 和 watch later 列表确实无法通过 API 访问”。

来源：

- [YouTube Data API Revision History](https://developers.google.com/youtube/v3/revision_history?hl=en)（检索 “watch history”）
- [YouTube Data API v3 discovery document](https://www.googleapis.com/discovery/v1/apis/youtube/v3/rest)

因此，以下做法都拿不到观看历史：

| 方法 | 能做什么 | 是否有观看历史 |
|---|---|---|
| `activities.list` | 拉取某个频道的公开活动；`mine=true` 拉取已认证用户自己频道的活动。当前要求 `channelId` 或 `mine` 二选一 | **没有**。活动资源描述的是上传、订阅、播放列表等频道行为；不是“用户观看过什么” |
| `activities.list?home=true` | 历史上用于获取“当前用户首页推荐活动” | **没有，且已废弃**。当前 discovery 文档写明：Home activity feeds are no longer supported；`home=true` 返回空响应 |
| `videos.list` | 按 ID 查视频元数据；`chart=mostPopular` 查地区/分类热门；`myRating` 查当前用户点赞/点踩的视频 | 没有观看历史；`myRating` 是用户信号，不是历史 |
| `search.list` | 关键词/频道/时间/分类/时长等过滤搜索 | 没有观看历史；`forMine` 只搜索自己的私有视频 |
| `playlists.list` / `playlistItems.list` | 查普通播放列表，包括 `mine=true` 的自己的播放列表 | `watchHistory` 对应的 `HL` 列表不可读，返回空 |

补充要点：

- 观看历史实际在 **My Activity / YouTube History** 中管理，不是某个公开 API 资源。[YouTube 帮助：查看、删除或关闭观看记录](https://support.google.com/youtube/answer/95725?hl=en)
- 活动资源的 `snippet.type` 在 schema 中仍能看到 `recommendation` 枚举，但官方提供推荐的 `home` 入口已经失效；不能把这一枚举当作“现在还能拿到推荐”的依据。
- YouTube Data API 的 v2 → v3 迁移说明也写过：v3 **不提供**“只包含当前 API 用户推荐视频的列表”；历史上唯一的替代方式是 `activities.list` 的 `home=true`，而该参数已经废弃。
- `search.list` 的 `relatedToVideoId` 参数于 **2023-06-12** 宣布弃用，**2023-08-07** 起不再支持，文档中的相关说明和示例已移除。当前 discovery 文档中确实没有该参数。
- `videos.list` 的 `chart=mostPopular` 仍在，但官方 2025-07-10 公告说明：自 **2025-07-21** 起，该 chart 展示的是 Trending Music、Movies、Gaming 榜的内容，而非旧的 Trending Now 总榜；它也不是个性化推荐。

官方来源：

- [Method: activities.list](https://developers.google.com/youtube/data/reference/rest/v3/activities/list)
- [Method: search.list](https://developers.google.com/youtube/data/reference/rest/v3/search/list)
- [Method: videos.list](https://developers.google.com/youtube/data/reference/rest/v3/videos/list)
- [YouTube Data API Revision History](https://developers.google.com/youtube/v3/revision_history?hl=en)

### 2.2 yt-dlp：有 `:ythistory`，但仍是网页 feed 提取

yt-dlp 当前支持：

- `:ythistory` / `:ythis` 关键字，映射到 `https://www.youtube.com/feed/history`，要求 cookies。
- 对应的 extractor 说明为 “Youtube watch history; ‘:ythis’ keyword (requires cookies)”。
- 通用 tab/feed 提取链路中处理了 feed 的 continuation；`:ythistory` 不是独立解析器，而是 feed URL 的重定向 + 通用视频 tab 解析。

来源：

- [yt-dlp `_redirect.py`：YoutubeHistoryIE](https://github.com/yt-dlp/yt-dlp/blob/526601c4a3910b18638c9def33cb677dfa901317/yt_dlp/extractor/youtube/_redirect.py#L170-L177)
- [yt-dlp 支持列表：youtube:history](https://github.com/yt-dlp/yt-dlp/blob/526601c4a3910b18638c9def33cb677dfa901317/supportedsites.md)
- [yt-dlp README：Feeds (`:ytfav`, ...)](https://github.com/yt-dlp/yt-dlp/blob/526601c4a3910b18638c9def33cb677dfa901317/README.md#L2284)

注意事项：

- yt-dlp 的 `:ythistory` 对应的是 **YouTube 的 `feed/history`**，不是 YouTube Music 的 `music.youtube.com/history`。yt-dlp 支持列表里没有 YouTube Music 历史 / 首页 / 电台专用 extractor。
- yt-dlp 的测试用例对 `feed/history` 只有 `only_matching`（验证 URL 匹配），没有稳定的功能性断言；因此不能把“支持”理解成“任何账号、任何时间都能完整列出历史”。
- 需要登录态：`--cookies <file>` 或 `--cookies-from-browser BROWSER[:PROFILE]`。后者从本地浏览器读取 cookies；README 说明支持所有主流浏览器。

### 2.3 Google Takeout：完整备份的官方出口

如果目标不是实时读取，而是获取完整观看历史，Google Takeout 是官方数据导出路径：

- 在 [Google Takeout](https://takeout.google.com/) 选择 **YouTube and YouTube Music**；
- 导出项中可选择 history；
- 输出通常是 `Takeout/YouTube and YouTube Music/history/watch-history.json` 或 `.html`（文件路径来自社区解析器，待以实际导出为准）。

优点：官方出口、可拿到比接口更完整的历史；缺点：手动、异步、不适合作为播放器的实时数据源。当前没有任何官方 API 提供这一能力。

### 2.4 YouTube 观看历史结论

- **实时/编程读取：官方 Data API 不可行。**
- **可编程替代：yt-dlp `:ythistory` + cookies，属于非官方网页提取。**
- **完整备份：Google Takeout。**
- 如果 music-tui 想要“带精确时间戳的播放历史”，上述外部来源都不保证；最可靠的方案仍是在播放器内本地记录播放事件。

---

## 3. YouTube Music 听歌历史

### 3.1 官方口径：与 YouTube 历史的关联

官方帮助中心给出的关键事实：

1. **YouTube 和 YouTube Music 共享 watch history 设置。**  
   “Watch history settings are shared between YouTube and YouTube Music. If you pause your watch history while signed in to YouTube, it will also be paused on YouTube Music when signed in with the same account.”
2. **YTM 的 Top stats / personal mix 基于“所有 YouTube 服务”的 watch history。**  
   例如“在 YouTube 上经常看喜欢的音乐视频，也会影响 YTM 频道页的 On repeat 统计”。
3. **YTM 的推荐和搜索结果**可能基于用户在 YTM 和 YouTube 上“看过、点赞过、订阅过”的内容。
4. 观看历史暂停后，YTM 首页的一些个性化电台可能不显示；暂停期间观看的内容不会进入历史。

来源：

- [YouTube Music 帮助：View, delete, or pause watch history](https://support.google.com/youtubemusic/answer/6364666?hl=en)
- [YouTube Music 帮助：Manage your top stats or personal mix](https://support.google.com/youtubemusic/answer/13407991?hl=en)
- [YouTube Music 帮助：Customize your music & podcasts](https://support.google.com/youtubemusic/answer/6313542?hl=en)
- [YouTube 帮助：View, delete, or turn on or off watch history](https://support.google.com/youtube/answer/95725?hl=en)

**结论与边界：**

- 可以按“**同一套 watch history 开关 / 数据源，YouTube Music 是音乐场景的视图**”来理解，而不是两套完全独立的数据库。
- ytmusicapi 的 issue 也提供了直接证据：watch history 关闭时，调用 YTM 历史接口会得到服务端提示 **“Turn on your YouTube watch history to keep personalized music up to date.”**
- 但官方文档没有逐条说明“普通 YouTube 视频是否全部出现在 YTM 历史页、YTM 播放是否全部进入 YouTube 历史页”。**精确的条目包含关系属待验证**；如果产品上要严格区分，需要用自己的账号做实测并保留本地播放记录。

### 3.2 ytmusicapi 的 `get_history()`

当前 ytmusicapi 的公共方法中没有 `get_related` 或 `get_song_up_next`。与历史/推荐对应的实际方法如下：

| 需求 | 当前方法 | InnerTube endpoint | 说明 |
|---|---|---|---|
| 听歌历史 | `get_history()` | `browse`，`browseId: FEmusic_history` | 需要认证 |
| 首页 | `get_home(limit=3)` | `browse`，`browseId: FEmusic_home` | `limit` 是首页行数，不是歌曲数 |
| 接下来播放 | `get_watch_playlist(videoId=..., playlistId=..., limit=25, radio=False, shuffle=False)` | `next` | 播放歌曲时出现的队列 |
| 歌曲相关 | `get_song_related(browseId)` | `browse` | `browseId` 来自 `get_watch_playlist()` 返回的 `related` |
| 歌单相关 | `get_playlist(..., related=True)` | `browse` | 可额外取 10 个相关歌单；`suggestions_limit` 可取播放列表建议 |
| 探索 | `get_explore()` | `browse`，`browseId: FEmusic_explore` | 新发行、趋势、Moods & Genres 等；Top Songs 需要 Premium |
| 榜单 | `get_charts(country="ZZ")` | `browse`，`browseId: FEmusic_charts` | 按国家；部分日榜/周榜需 Premium |

来源（当前 master 固定 commit）：

- [ytmusicapi `library.py`：`get_history` / `FEmusic_history`](https://github.com/sigma67/ytmusicapi/blob/7ae8f3f36bf75d2b98e404a741833ed01b385843/ytmusicapi/mixins/library.py#L297-L333)
- [ytmusicapi `browsing.py`：`get_home` / `FEmusic_home`](https://github.com/sigma67/ytmusicapi/blob/7ae8f3f36bf75d2b98e404a741833ed01b385843/ytmusicapi/mixins/browsing.py#L30-L139)
- [ytmusicapi `watch.py`：`get_watch_playlist` / `next`](https://github.com/sigma67/ytmusicapi/blob/7ae8f3f36bf75d2b98e404a741833ed01b385843/ytmusicapi/mixins/watch.py#L10-L183)
- [ytmusicapi `browsing.py`：`get_song_related`](https://github.com/sigma67/ytmusicapi/blob/7ae8f3f36bf75d2b98e404a741833ed01b385843/ytmusicapi/mixins/browsing.py#L890-L961)

`get_history()` 的具体行为：

- 要求认证（`_check_auth()`）。
- 返回“reverse chronological order”的播放历史条目；条目结构类似 `get_playlist` 中的 playlistItem，额外包含：
  - `played`：页面上时间段分组的标题，例如 Today / Yesterday 等（具体值取决于页面）；
  - `feedbackToken`：可用于 `remove_history_items()` 删除条目。
- **没有精确时间戳。** 维护者在 issue 中明确说过“YouTube 不提供精确 timestamp，目前解析的是页面上的 section headings”。
- **没有 `limit` 参数，也没有 continuation 分页。** 当前源码直接请求 `FEmusic_history` 后解析所有可见 shelf，不再翻页。
- 维护者在 2023-02-14 的 issue #352 中回答“Can't, that's all there is”，并指向 `https://music.youtube.com/history`；issue 标题提到 200 条。该数字是项目答复中的现状，不是官方文档承诺。
- watch history 关闭时，响应包含 `musicNotifierShelfRenderer`，当前代码会抛出 `YTMusicServerError`，错误文案包含 “Turn on your YouTube watch history...”。
- 0.24.0 曾修复 `get_history` 中不可播放条目（unplayable items）的问题；但调用方仍应过滤私密、下架、不可播放或纯占位条目。

来源：

- [ytmusicapi issue #352：只能拿到约 200 条，无分页](https://github.com/sigma67/ytmusicapi/issues/352)
- [ytmusicapi issue #245：watch history 关闭时 `get_history` 报错](https://github.com/sigma67/ytmusicapi/issues/245)
- [ytmusicapi issue #14：历史没有精确时间戳](https://github.com/sigma67/ytmusicapi/issues/14)
- [ytmusicapi 0.24.0 release notes](https://github.com/sigma67/ytmusicapi/releases/tag/0.24.0)

### 3.3 鉴权：浏览器 cookie 是目前的关键路径

ytmusicapi 支持两种登录方式：

1. **Browser authentication**：从浏览器复制 `music.youtube.com` 的认证请求头（包含 cookies 与 SAPISIDHASH 所需 cookie），保存为 `browser.json`。文档称该凭据在 YTM 浏览器会话有效期内可用，通常约 2 年（除非登出），但实际可能因服务端会话失效而更早需要重新导出。
2. **OAuth**：使用 Google Cloud 项目 + OAuth client ID / secret，TV & Limited Input 设备流。

**重要现状（2025-08-29 起）：** ytmusicapi 的 OAuth 路径出现大量 `HTTP 400 Request contains an invalid argument`，issue #813 仍处于 open，维护者在 2025-10-02 明确回复 **“You must use the browser based auth variant.”** 讨论中有 TVHTML5 / 不同 clientVersion 的变通，但返回格式不同、需要另一套 parser，未成为受支持方案。

这对 music-tui 的含义：

- 现有 `ytm` 包用 cookies + SAPISIDHASH，正是当前 ytmusicapi 推荐/可用的路径；**不要为了这些能力改用 OAuth**。
- 浏览器 cookie 的 0600 存储、浏览器导出、cookies.txt、粘贴 Cookie 等既有能力可直接复用。
- 需要接受 cookie 会过期、需要重新导出；UI 应能把 `ErrNotLoggedIn` / `ErrSessionInvalid` 区分提示。

来源：

- [ytmusicapi 文档：Browser authentication](https://github.com/sigma67/ytmusicapi/blob/7ae8f3f36bf75d2b98e404a741833ed01b385843/docs/source/setup/browser.rst#L69-L73)
- [ytmusicapi 文档：OAuth authentication](https://github.com/sigma67/ytmusicapi/blob/7ae8f3f36bf75d2b98e404a741833ed01b385843/docs/source/setup/oauth.rst)
- [ytmusicapi issue #813：OAuth 400，推荐 browser auth](https://github.com/sigma67/ytmusicapi/issues/813)

### 3.4 历史写入与删除（附带能力）

ytmusicapi 也提供：

- `add_history_item(song)`：用 `get_song()` 返回的 `playbackTracking.videostatsPlaybackUrl.baseUrl` 发 GET，204 表示成功；
- `remove_history_items(feedbackTokens)`：调用 `feedback` endpoint，用历史条目中的 `feedbackToken` 删除。
- `remove_history_items` 当前方法文档注明 **不支持 brand accounts**。
- 对 brand account 使用 YTM 需要传 brand account ID；历史读取、删除、上传等能力对 brand account 的支持并不完全一致，需单独验证。

来源：

- [ytmusicapi `library.py`：`add_history_item` / `remove_history_items`](https://github.com/sigma67/ytmusicapi/blob/7ae8f3f36bf75d2b98e404a741833ed01b385843/ytmusicapi/mixins/library.py#L335-L364)

---

## 4. 推荐列表

### 4.1 YouTube Music 首页

- InnerTube：`POST https://music.youtube.com/youtubei/v1/browse`，body 中 `browseId: FEmusic_home`。
- ytmusicapi：`get_home(limit=3)`，`limit` 是要返回的首页行数，默认 3。
- 需要登录才有真正的个性化内容；匿名请求也能拿到部分通用行。ytmusicapi 测试同时覆盖了未登录 `yt.get_home()` 和已登录 `yt_auth.get_home()`。
- 分页由 `sectionListContinuation` 处理，ytmusicapi 会按行数继续拉取。
- 内容按标题行组织，可能包含歌曲、专辑、歌手、歌单、Mix、Quick picks、Listen again 等；行的数量和内容都是动态的。
- 首页的 “taste profile” 也可通过 `get_tasteprofile()` / `set_tasteprofile()` 影响推荐，它们也使用 `FEmusic_home`。

官方背景：

- YTM 推荐可以基于用户在 YTM 和 YouTube 上的观看、点赞、订阅。
- 关闭/暂停 watch history 后，个性化电台可能不在首页显示。

来源：

- [ytmusicapi `browsing.py`：`get_home`](https://github.com/sigma67/ytmusicapi/blob/7ae8f3f36bf75d2b98e404a741833ed01b385843/ytmusicapi/mixins/browsing.py#L30-L139)
- [ytmusicapi 测试：`test_get_home`](https://github.com/sigma67/ytmusicapi/blob/7ae8f3f36bf75d2b98e404a741833ed01b385843/tests/mixins/test_browsing.py#L13-L32)
- [YTM 帮助：Customize your music & podcasts](https://support.google.com/youtubemusic/answer/6313542?hl=en)

### 4.2 YouTube Music “接下来播放”

ytmusicapi 中不存在 `get_song_up_next`；对应能力是 `get_watch_playlist()`：

- InnerTube：`POST https://music.youtube.com/youtubei/v1/next`。
- 输入：
  - `videoId`：以某首歌为种子；
  - `playlistId`：以歌单/专辑为种子；
  - `limit`：至少返回多少条，实际可能多于 limit；
  - `radio=True`：生成电台队列（每次调用都会变化）；
  - `shuffle=True`：只对传入的 `playlistId` 生效，不能与 `radio=True` 同时用。
- 如果只传 `videoId` 且未传 `playlistId`，代码默认使用 `RDAMVM` + `videoId` 作为 playlistId。
- 返回 `tracks`、`playlistId`、`lyrics`、`related`；分页 token 在 `playlistPanelContinuation`。
- 测试中使用已登录账号请求 radio、以及 anonymous/授权账号请求 album/playlist shuffle；私密曲可返回。电台的“个性化”效果依赖账号，匿名结果可能只是通用队列。

来源：

- [ytmusicapi `watch.py`：`get_watch_playlist`](https://github.com/sigma67/ytmusicapi/blob/7ae8f3f36bf75d2b98e404a741833ed01b385843/ytmusicapi/mixins/watch.py#L10-L183)
- [ytmusicapi 测试：`test_get_watch_playlist`](https://github.com/sigma67/ytmusicapi/blob/7ae8f3f36bf75d2b98e404a741833ed01b385843/tests/mixins/test_watch.py)

### 4.3 YouTube Music 相关推荐

- ytmusicapi 当前没有 `get_related()`；实际方法是 `get_song_related(browseId)`。
- 先调用 `get_watch_playlist(videoId)`，从响应中取 `related` 字段（实现上来自 `MUSIC_PAGE_TYPE_TRACK_RELATED` 对应的 browseId）；
- 再 `browse` 这个 browseId，解析为“相关”页的分区；示例包括：
  - “You might also like”
  - “Recommended playlists”
  - “Similar artists”
  - 其他相关专辑/内容
- 这个 browseId 是动态的，不能硬编码成固定常量。
- ytmusicapi 的 `get_song_related` 实现不调用 `_check_auth`，但测试用已登录账号；匿名是否始终可用、是否返回完整分区，需要实测（待验证）。

来源：

- [ytmusicapi `watch.py`：从 watch playlist 取 `related`](https://github.com/sigma67/ytmusicapi/blob/7ae8f3f36bf75d2b98e404a741833ed01b385843/ytmusicapi/mixins/watch.py#L146-L160)
- [ytmusicapi `browsing.py`：`get_song_related`](https://github.com/sigma67/ytmusicapi/blob/7ae8f3f36bf75d2b98e404a741833ed01b385843/ytmusicapi/mixins/browsing.py#L890-L961)

### 4.4 电台 / Mix

- 在 ytmusicapi 语义中，`radio=True` 是“电台”模式；`get_watch_playlist` 会稳定地把 `params` 设为 `wAEB`，结果每次变化。
- 默认电台 playlistId 是 `RDAMVM<videoId>`。源码示例中也能看到 `RDAMVM...` 作为返回的 playlistId。
- 传入现成 playlistId 也可以生成 radio；ytmusicapi 测试曾用 `RDAMPLOLAK5uy_...` + `radio=True` + `limit=90` 验证可返回 90 条以上。
- 因此“电台/Mix”应被视为**动态队列**，不是可缓存后永远复现的静态推荐列表。
- yt-dlp README 声称支持 Mixes；其通用 inline playlist 逻辑会处理 YouTube Mix，但：
  - 没有文档化的 YouTube Music 电台 extractor；
  - 对 `music.youtube.com` 上的 `RDAMVM...` / YTM 电台是否可用，未找到测试或官方说明，标为**待验证**。

来源：

- [ytmusicapi `watch.py`：radio/shuffle 参数与 `wAEB`](https://github.com/sigma67/ytmusicapi/blob/7ae8f3f36bf75d2b98e404a741833ed01b385843/ytmusicapi/mixins/watch.py#L15-L31)
- [yt-dlp README：Mixes 支持](https://github.com/yt-dlp/yt-dlp/blob/526601c4a3910b18638c9def33cb677dfa901317/README.md#L2284)
- [yt-dlp `_tab.py`：Mix inline playlist 提取](https://github.com/yt-dlp/yt-dlp/blob/526601c4a3910b18638c9def33cb677dfa901317/yt_dlp/extractor/youtube/_tab.py#L820-L875)

### 4.5 YouTube Music 探索、Moods & Genres、榜单

这些更偏“编辑/榜单”而非个性化推荐，但可以作为“推荐内容”的补充来源：

| 能力 | browseId | 备注 |
|---|---|---|
| Explore | `FEmusic_explore` | 新发行、Top Songs、Trending、New music videos、Moods & Genres 等；Top Songs 仅 Premium 账号返回 |
| Moods & Genres | `FEmusic_moods_and_genres`；分类用 `FEmusic_moods_and_genres_category` + params | 参数由上层分类返回 |
| Charts | `FEmusic_charts` | 国家由 `formData.selectedValues` 传入；日榜/周榜需 Premium |

来源：

- [ytmusicapi `explore.py`](https://github.com/sigma67/ytmusicapi/blob/7ae8f3f36bf75d2b98e404a741833ed01b385843/ytmusicapi/mixins/explore.py#L95-L245)
- [ytmusicapi `charts.py`](https://github.com/sigma67/ytmusicapi/blob/7ae8f3f36bf75d2b98e404a741833ed01b385843/ytmusicapi/mixins/charts.py#L60-L110)

### 4.6 YouTube 首页推荐 / 相关视频

#### 官方 API

- 首页推荐：历史的 `activities.list?home=true` 自 2016-09-12 起返回空；当前 discovery 文档明确 “Home activity feeds are no longer supported”。
- 相关视频：`search.list.relatedToVideoId` 于 2023-08-07 停止支持；官方没有替代参数。
- `search.list` 的关键词搜索、`videos.list` 的 `chart=mostPopular` 都不是“基于当前用户的相关/首页推荐”。

#### yt-dlp

- yt-dlp 的 `:ytrec` 对应 `feed/recommended`。extractor 虽然未标记 `_LOGIN_REQUIRED`，但源码测试明确写着 **“Recommended - redirects to home page.”**
- API fallback 测试的注释也写着：**“API Fallback: Recommended - redirects to home page. Requires visitorData”**，并预期 `playlist_count: 0`。
- yt-dlp 源码中把 YouTube 首页 tab 识别为 `FEwhat_to_watch`，但这只是内部 tab 标识；yt-dlp 没有为首页推荐提供稳定、文档化的提取结果。
- 结论：**不要依赖 yt-dlp 获取 YouTube 首页推荐**。相关视频同理，没有受支持的列表接口。

来源：

- [yt-dlp `_redirect.py`：YoutubeRecommendedIE](https://github.com/yt-dlp/yt-dlp/blob/526601c4a3910b18638c9def33cb677dfa901317/yt_dlp/extractor/youtube/_redirect.py#L140-L155)
- [yt-dlp `_tab.py`：recommended 测试用例](https://github.com/yt-dlp/yt-dlp/blob/526601c4a3910b18638c9def33cb677dfa901317/yt_dlp/extractor/youtube/_tab.py#L1686-L1706)
- [yt-dlp `_tab.py`：首页 tab 标识 `FEwhat_to_watch`](https://github.com/yt-dlp/yt-dlp/blob/526601c4a3910b18638c9def33cb677dfa901317/yt_dlp/extractor/youtube/_tab.py#L1004-L1010)

#### 社区逆向（仅记录，不建议作为产品依赖）

- YouTube 网页首页通常走 InnerTube `browse`，社区代码里能观察到 tab 标识 `FEwhat_to_watch`；相关视频通常在播放页的 `next` 响应里。
- 本轮没有找到官方文档，也没有找到 ytmusicapi / yt-dlp 对外暴露的稳定“YouTube 相关视频列表”方法。具体请求体、字段、visitorData、PO token、登录要求都会随版本变化，**标为待验证 / 社区逆向**。

### 4.7 接口标识汇总（含准确性说明）

| 功能 | endpoint | browseId / 参数 | 登录 | 继续分页 | 证据性质 |
|---|---|---|---|---|---|
| YTM 听歌历史 | `browse` | `browseId: FEmusic_history` | 必须 | 无 | 项目源码；官方无文档 |
| YTM 首页 | `browse` | `browseId: FEmusic_home` | 个性化需登录 | `sectionListContinuation` | 项目源码 |
| YTM 探索 | `browse` | `browseId: FEmusic_explore` | 可匿名 | 未处理 | 项目源码 |
| YTM Moods & Genres | `browse` | `FEmusic_moods_and_genres` / `FEmusic_moods_and_genres_category` + params | 可匿名 | 未处理 | 项目源码 |
| YTM 榜单 | `browse` | `browseId: FEmusic_charts` + `formData` | 可匿名；部分内容需 Premium | 未处理 | 项目源码 |
| YTM 接下来播放 | `next` | `videoId` 或 `playlistId`；默认 `RDAMVM<videoId>` | 种子内容匿名可试；个性化建议登录 | `playlistPanelContinuation` | 项目源码 |
| YTM 电台 | `next` | 同上 + `params: wAEB`（radio=True） | 登录更稳定 | 同上 | 项目源码 |
| YTM 相关推荐 | `browse` | `get_watch_playlist()["related"]` 返回的动态 browseId | 实现不强制 | 未处理 | 项目源码 |
| YTM 歌单相关 | `browse` | `get_playlist(related=True)` 的内部相关请求 | 视歌单而定 | — | 项目源码 |
| YouTube 首页 | 网页 InnerTube `browse` | 社区观察：`FEwhat_to_watch`（非官方常量） | cookies + visitorData | — | 社区逆向 / yt-dlp 代码 |
| YouTube 相关视频 | 网页 InnerTube `next` | 无公开标准，未实现 | cookies | — | 待验证 |
| YouTube 历史 | yt-dlp 映射到 `feed/history` | `:ythistory` | cookies | 通用 feed continuation | 项目源码 |
| YouTube Mix | yt-dlp inline playlist | `list=RD...` | 视内容而定 | 通用 playlist 逻辑 | 项目源码 |

---

## 5. 官方 API vs 逆向 InnerTube vs yt-dlp 三种路径对比

### 5.1 能力对比

| 维度 | YouTube Data API v3 | InnerTube（ytmusicapi / 自研） | yt-dlp | Google Takeout |
|---|---|---|---|---|
| 鉴权 | API key（公开）；OAuth（私人） | 浏览器 cookie + SAPISIDHASH；ytmusicapi 现在推荐 browser auth | cookies.txt / `--cookies-from-browser` | Google 账号网页导出 |
| YouTube 观看历史 | **不可读** | 未针对 YouTube 历史；YTM `FEmusic_history` 是音乐视图 | 支持 `:ythistory`，需 cookies | 支持 history 导出 |
| YouTube Music 听歌历史 | 无 | 支持 `FEmusic_history`；约 200 条、无分页 | 无 YTM 专用历史 extractor | 包含在 YouTube and YouTube Music 导出中 |
| YTM 首页推荐 | 无 | 支持 `FEmusic_home` | 无 | 无 |
| YTM 接下来播放 / 电台 | 无 | 支持 `next`，radio 每次变化 | 对 YouTube Mix 有支持；YTM radio 待验证 | 无 |
| YTM 相关推荐 | 无 | 支持，但 browseId 动态 | 无专用能力 | 无 |
| YouTube 首页推荐 | **不可用** | 社区可能有入口，未找到稳定库 | `:ytrec` 不可靠，测试预期为空 | 无 |
| YouTube 相关视频 | **不可用**（2023 移除） | 网页有，但未找到稳定封装 | 无公开稳定能力 | 无 |
| 配额 | 官方配额：10,000 units/day（其他端点合并）；`search.list` 独立 100 calls/day；`videos.insert` 独立 100 calls/day | 无公开配额；受登录/反自动化/服务端限制 | 无公开配额；受网页风控 | 无 API 配额；手动操作 |
| 官方支持 / ToS | 官方 API，受 API ToS 约束 | 非官方；可能违反 YouTube ToS 的自动化访问限制 | 非官方；同样有 ToS 风险 | 官方用户数据导出 |
| 稳定性 | 高（有版本/弃用通知） | 低–中（改版、cookie 失效、clientVersion 变化） | 中（项目活跃，但网页改版会破） | 高（但非实时） |
| 最适合 | 公共搜索、频道/视频元数据、自己的频道活动、点赞列表等 | YTM 历史、首页、接下来播放、相关、电台 | YouTube 历史 feed、YouTube Mix、下载/搜索 | 完整观看历史备份、离线分析 |

官方 API 的来源：

- [YouTube Data API discovery](https://www.googleapis.com/discovery/v1/apis/youtube/v3/rest)
- [Quota Calculator](https://developers.google.com/youtube/v3/determine_quota_cost?hl=en)
- [YouTube Data API Revision History](https://developers.google.com/youtube/v3/revision_history?hl=en)

### 5.2 配额与 OAuth 细节

**配额（截至本次读取的官方 Quota Calculator）**

- 默认配额：所有其他端点合并 **10,000 units/day**。
- `search.list`：独立配额，默认 **100 calls/day**，每次 1 unit。
- `videos.insert`：独立配额，默认 **100 calls/day**，每次 1 unit。
- `activities.list`、`videos.list`、`playlists.list`、`playlistItems.list` 等读取方法通常为 **1 unit/次**。
- 配额每天太平洋时间午夜重置。

**OAuth scope（从官方 discovery 读取）**

| scope | 用途 |
|---|---|
| `https://www.googleapis.com/auth/youtube.readonly` | 读取账号数据；访问 `activities.list?mine=true`、`videos.list?myRating=...` 等私人读取的合适选择 |
| `https://www.googleapis.com/auth/youtube` | 管理账号（权限比只读大） |
| `https://www.googleapis.com/auth/youtube.force-ssl` | 更高权限，通常无需为只读场景申请 |
| `https://www.googleapis.com/auth/youtubepartner` | YouTube 合作伙伴 CMS 场景 |

补充：

- 私有数据（`mine`、`myRating` 等）必须 OAuth，不能只用 API key。
- OAuth 应用如为外部用户类型且发布状态为 Testing，refresh token 会在 **7 天后过期**；这也是官方 OAuth 文档明确写出的限制。
- 即使有了 OAuth 和所有 scope，**观看历史仍然不可读**；这不是权限问题，而是 API 未提供。

来源：

- [Google OAuth 2.0：Refresh token expiration](https://developers.google.com/identity/protocols/oauth2#expiration)
- [YouTube API Services Terms of Service](https://developers.google.com/youtube/terms/api-services-terms-of-service)

### 5.3 一点重要澄清

ytmusicapi 是一个“**非官方**”的 YouTube Music API。其 README 明确写的是 “Unofficial API for YouTube Music”，并说明通过模拟 web client 请求工作。它没有 Google 官方支持，也没有官方稳定性和配额承诺。

---

## 6. 对 music-tui 的接入建议

以下是方向性建议，不包含业务代码。

### 6.1 推荐优先级

1. **先做 YTM 听歌历史（`FEmusic_history`）**
   - 与现有登录体系最契合：已有 browser / cookies.txt / pasted cookie、SAPISIDHASH、`WEB_REMIX` InnerTube client。
   - 产品上要明确：最多拿到约 200 条、按时间段分组、无精确时间戳；超过部分不能按当前接口分页获取。
   - watch history 关闭时要给出明确引导，而不是泛化成“未登录”。
   - 如果产品需要完整历史或精确时间，考虑本地记录播放事件；完整旧历史只能考虑 Takeout 导入（手动、非实时）。

2. **再做 YTM 首页**
   - 复用同一个 browse 请求与 continuation 循环；新增 mixed content 解析。
   - UI 上建议按“行”展示，与 ytmusicapi 的 `get_home` 返回结构一致（title + contents）。
   - 首页是动态的：缓存到下一次用户主动刷新或短 TTL，不要做高频后台轮询。
   - 匿名时可展示通用首页；登录后展示个性化内容。不要把匿名首页误称为“个人推荐”。

3. **接下来播放 / 电台按需生成**
   - 需要在现有 `browse` 之外新增 `next` endpoint 调用能力；`browse` 目前只支持 `browseId` / `continuation`，而 `next` 需要 `videoId` / `playlistId` / `params` 等 body 字段。
   - 电台结果是每次变化的，建议按“会话内队列”缓存，不要期望刷新后复现。
   - 队列中可能包含不可播放、私密、下架歌曲；需要 skip 并记录原因。
   - 若产品要“稳定可复现的 Mix”，用固定歌单 / 榜单 / 用户歌单，而不是 radio 结果。

4. **相关推荐作为可选项**
   - 从 `get_watch_playlist` 响应中拿 `related` browseId，再 `browse` 解析；不要硬编码 browseId。
   - 相关页包含歌单、艺人、专辑等多种类型；不要假设全是歌曲。

5. **不要投入 YouTube 首页推荐 / 相关视频**
   - 官方 API 明确没有；yt-dlp `:ytrec` 不可靠且测试预期为空；网页 InnerTube 没有稳定库。
   - 如果产品需要“发现音乐”，优先使用 YTM 的 home / explore / charts / moods / related，而不是 YouTube 首页。

6. **暂不建议为了历史/推荐引入 Data API OAuth**
   - Data API 拿不到历史和推荐。
   - 官方 API 更适合公共搜索、视频元数据、自己频道活动等；但项目已有 yt-dlp 搜索/取流，新增 OAuth 的收益有限。
   - 如果将来需要“点赞过的视频”作为口味信号，可用 `videos.list?myRating`（需要 OAuth），但它不是历史。

### 6.2 可直接复用的现有模块

本仓库现有实现（只读参考）：

- [ytm/browse.go](../../ytm/browse.go)：`innerTube`、`browse()`、`WEB_REMIX` client、SAPISIDHASH 请求、logged_in 判定、continuation 循环。
- [ytm/sapisid.go](../../ytm/sapisid.go)：`__Secure-3PAPISID` / `SAPISID` 提取与签名。
- [ytm/config.go](../../ytm/config.go)：browser / cookies.txt / pasted 三种登录配置、cookie 文件 0600、原子写。
- [ytm/ytm.go](../../ytm/ytm.go)：`Client` 与登录态校验入口。
- [ytm/sync.go](../../ytm/sync.go)：现有歌单同步流程、continuation 上限与去重思路。
- [model/track.go](../../model/track.go)：`Track` 的 ID / Title / Artist / Duration / URL / CoverURL 映射。

可复用的点：

- SAPISIDHASH 与 cookie 读取完全复用，不需要重新实现鉴权。
- `WEB_REMIX`、动态 `clientVersion`、`Origin/Referer/X-Goog-AuthUser` 等请求头可复用。
- browse 的分页循环、令牌提取与去重逻辑可复用；但不同响应的 continuation 路径不同（例如 `sectionListContinuation`、`playlistPanelContinuation`、`musicShelfContinuation`），需要按功能扩展。
- 现有 `ErrNotLoggedIn` / `ErrSessionInvalid` 分类可复用于新增接口，但建议为“历史已关闭”增加独立错误语义，避免和未登录混淆。

建议补充的基础能力（方向）：

- 一个更通用的 InnerTube 请求函数：支持任意 endpoint（至少 `browse`、`next`）和任意 body（browseId / continuation / videoId / playlistId / params / formData）。
- 可选地补 X-Goog-Visitor-Id：ytmusicapi 在 headers 缺少时，会先请求 music.youtube.com 从 ytcfg 取 `VISITOR_DATA` 并加到 header。现有 music-tui 未发送该 header；用于首页/next 时是否必需需测试（待验证）。
- 解析层与 `browse` 的传输层解耦：每个功能单独解析，避免把动态响应结构塞进通用函数。
- 缓存层：首页/推荐短 TTL，radio/up next 会话级；历史可较长 TTL，但必须支持手动刷新。

### 6.3 数据与产品语义

- `FEmusic_history` 的条目可映射到 `model.Track`：`videoId` → `ID`，标题/艺术家/专辑/时长/缩略图直接映射；URL 用 `https://www.youtube.com/watch?v=...` 或 YTM URL。
- `played` 是分组标题，不是时间戳；如果 UI 显示“上次播放时间”，需要明确这是“时间段”而非精确时间，或由本地播放记录补充。
- `feedbackToken` 是敏感的操作令牌；仅用于删除/库操作，不应展示或导出。
- brand account：请求要带 brand account ID；`remove_history_items` 当前不支持 brand accounts。建议先把“个人账号”作为支持范围，brand account 明确标注限制。
- 建议将“YTM 历史”和本地“播放历史”分开展示：前者是账号同步数据（有限、无精确时间），后者是本地记录（完整、可控）。

### 6.4 错误与降级设计

- 未登录 / cookie 无效：提示重新登录；沿用现有错误分类。
- watch history 关闭：提示用户去 YTM 设置开启 watch history；不要显示为空列表了事。
- 接口返回 400/401/403：可能是 cookie 过期、接口变更、风控或 clientVersion 失效；需要记录响应体摘要（不含 cookie）并在 UI 给出“稍后重试 / 重新登录”的路径。
- 首页/推荐解析失败：降级为 YTM 搜索、固定歌单、本地历史，不要阻塞播放。
- 超过 200 条历史：显示“仅展示最近约 200 条”，并可提供 Takeout 导入说明（如以后实现）。

### 6.5 不要做的事

- 不要把 `FEmusic_history` 包装成“完整 YouTube 观看历史”。它只是 YTM 音乐历史视图，且有数量上限。
- 不要用 `activities.list?home=true` 取推荐；该参数已废弃。
- 不要用 `search.list` 的结果冒充“相关视频”；官方 related 参数已移除，搜索结果不是个性化相关推荐。
- 不要把 `:ytrec` / YouTube 首页抓取作为核心功能；yt-dlp 自己的测试都预期为空。
- 不要后台高频轮询同一个人账号的 InnerTube；没有公开配额，且有 ToS / 风控风险。

---

## 7. 风险与限制

### 7.1 官方 API 的硬限制

- **观看历史不可读**：`watchHistory` / `watchLater` 播放列表不可访问；即使 OAuth + 所有 scope 也不行。
- **首页推荐不可用**：`activities.list?home=true` 自 2016 年失效。
- **相关视频不可用**：`search.list.relatedToVideoId` 2023-08-07 停止支持。
- **配额有限**：10,000 units/day 总量；`search.list` 100 calls/day 独立桶；`videos.insert` 100 calls/day。
- **OAuth 应用发布状态风险**：Testing 状态 refresh token 7 天过期。
- **`mostPopular` 变化**：2025-07-21 起改为 Trending Music/Movies/Gaming 内容；不是个性化推荐，也不等同于历史。

### 7.2 InnerTube / ytmusicapi 的稳定性风险

- ytmusicapi 是**非官方**实现；接口、字段、clientVersion、cookie 要求均可随时变化。
- 2025-08-29 起 ytmusicapi 的 OAuth 路径出现大面积 HTTP 400，issue #813 仍 open；维护者明确建议 browser auth。若未来做“无浏览器 OAuth”方案，需要重新评估。
- Browser auth 依赖登录会话；文档称约 2 年，但实际可能因服务端会话失效而需要更早重新导出。
- 历史约 200 条上限；无分页；无精确时间戳。
- `get_home` / `get_watch_playlist` 等响应是嵌套 renderer 结构，改版后解析易失败。
- 不同账号类型（个人 / brand account）能力不一致；`remove_history_items` 明确不支持 brand accounts。

### 7.3 yt-dlp 的限制

- `:ythistory` 依赖 YouTube 网页 feed 和 cookies；不是官方 API。
- `:ytrec`（YouTube 推荐）测试预期为空；不能作为推荐来源。
- yt-dlp 没有 YouTube Music 的 home / history / radio 专用 extractor；只支持 YouTube Music search URL、以及 music.youtube.com 的通用 tab/playlist/album 等 URL。
- yt-dlp 对 Mix 有支持，但对 YTM 电台 `RDAMVM...` 的支持未文档化、未测试。
- 需要 cookies 的能力受浏览器 cookie 提取、加密、登录状态影响；本地已知 Windows 的 app-bound cookie 问题（项目自身在 `ytm` 包中已注明不支持 Windows 自动导出）。

### 7.4 ToS 与账号风险

- **YouTube Terms of Service** 明确禁止使用自动化方式（机器人、爬虫等）访问服务，除公开搜索引擎按 robots.txt 或事先书面许可外。  
  InnerTube 逆向、yt-dlp 抓取都属于此类自动化访问，存在 ToS 风险；个人使用也不当然豁免。
- YouTube API Services ToS 则禁止超过或规避 API 配额。
- 目前没有找到公开的“使用 InnerTube 读取历史会导致何种具体账号处罚”的官方说明；具体后果无法保证，应按**风险自担**处理，并在 UI/文档中提示。
- 上述内容不构成法律意见；若要公开发布/商业化，应另行做合规评估。

来源：

- [YouTube Terms of Service](https://www.youtube.com/t/terms)
- [YouTube API Services Terms of Service](https://developers.google.com/youtube/terms/api-services-terms-of-service)

### 7.5 个性化与不可复现

- YTM 首页、推荐、电台都依赖账号状态与实时行为；radio 每次调用都变化。
- 观看历史暂停/删除会改变推荐；删除 watch history 会影响未来的推荐。
- 关闭历史后，部分个性化电台可能不出现在首页。
- 新账号或没有足够历史时，推荐可能不显示或退化。
- 不能要求“同一账号、隔天、同设备得到完全相同列表”。

### 7.6 历史开关与删除

- YouTube 观看记录必须开启；关闭期间观看的内容不会进入历史。
- YTM 历史读取接口在关闭 watch history 时会报错（返回 notifier），不是返回空数组。
- 删除观看历史会影响推荐；使用 DELETE 删除观看历史时，还会删除所选时间范围内的搜索历史。
- YTM 和 YouTube 共享 watch history 设置，删除/暂停会跨服务生效。

### 7.7 特殊内容：Shorts、直播、不可播放条目

- Data API 没有独立的“Shorts 历史/推荐”或“直播历史/推荐”接口；Shorts 和直播都作为 video 资源出现。`search.list` 的 `videoDuration=short` 是时长过滤，不是 Shorts 专用过滤；`eventType` 可用于直播搜索；`videos.list` 可返回直播详情。它们都不能替代历史/推荐接口。
- yt-dlp 文档说明频道 URL 会包含 Shorts 和直播；`:ythistory` 的 feed 是否完整包含/如何过滤这些内容，没有稳定保证。
- ytmusicapi 历史条目可能包含不可播放项（0.24.0 曾专门修复 unplayable items）。调用方需要过滤、跳过或降级。
- YTM 历史中 Shorts、直播、播客的精确呈现规则没有官方逐条说明，**待验证**。

### 7.8 隐私与安全

- cookies（尤其 `SAPISID` / `__Secure-3PAPISID`）等同于账号会话凭据，泄露后可访问账号数据。
- 历史、推荐、播放数据高度敏感；如果 music-tui 处理这些数据，应默认仅本地存储、0600 权限、不向第三方上传。
- ytmusicapi 的 browser headers 包含完整 cookies；不要把 `browser.json` 或 request headers 日志化到 UI 或崩溃报告中。
- `feedbackToken` 可用于修改账号数据，不能当普通元数据展示。

---

## 8. 参考来源

### 8.1 官方文档与帮助中心

1. [YouTube Data API v3 discovery document（revision 20261222）](https://www.googleapis.com/discovery/v1/apis/youtube/v3/rest)
2. [YouTube Data API Revision History](https://developers.google.com/youtube/v3/revision_history?hl=en)
3. [Method: activities.list](https://developers.google.com/youtube/data/reference/rest/v3/activities/list)
4. [Method: search.list](https://developers.google.com/youtube/data/reference/rest/v3/search/list)
5. [Method: videos.list](https://developers.google.com/youtube/data/reference/rest/v3/videos/list)
6. [YouTube Data API Quota Calculator](https://developers.google.com/youtube/v3/determine_quota_cost?hl=en)
7. [Google OAuth 2.0：Refresh token expiration](https://developers.google.com/identity/protocols/oauth2#expiration)
8. [YouTube API Services Terms of Service](https://developers.google.com/youtube/terms/api-services-terms-of-service)
9. [YouTube Terms of Service](https://www.youtube.com/t/terms)
10. [YouTube 帮助：View, delete, or turn on or off watch history](https://support.google.com/youtube/answer/95725?hl=en)
11. [YouTube Music 帮助：View, delete, or pause watch history](https://support.google.com/youtubemusic/answer/6364666?hl=en)
12. [YouTube Music 帮助：Manage your top stats or personal mix](https://support.google.com/youtubemusic/answer/13407991?hl=en)
13. [YouTube Music 帮助：Customize your music & podcasts](https://support.google.com/youtubemusic/answer/6313542?hl=en)
14. [Google Takeout](https://takeout.google.com/)

### 8.2 ytmusicapi（非官方项目）

1. [ytmusicapi README](https://github.com/sigma67/ytmusicapi)
2. [ytmusicapi `get_history` 源码](https://github.com/sigma67/ytmusicapi/blob/7ae8f3f36bf75d2b98e404a741833ed01b385843/ytmusicapi/mixins/library.py#L297-L333)
3. [ytmusicapi `get_home` 源码](https://github.com/sigma67/ytmusicapi/blob/7ae8f3f36bf75d2b98e404a741833ed01b385843/ytmusicapi/mixins/browsing.py#L30-L139)
4. [ytmusicapi `get_watch_playlist` 源码](https://github.com/sigma67/ytmusicapi/blob/7ae8f3f36bf75d2b98e404a741833ed01b385843/ytmusicapi/mixins/watch.py#L10-L183)
5. [ytmusicapi `get_song_related` 源码](https://github.com/sigma67/ytmusicapi/blob/7ae8f3f36bf75d2b98e404a741833ed01b385843/ytmusicapi/mixins/browsing.py#L890-L961)
6. [ytmusicapi `get_explore` 源码](https://github.com/sigma67/ytmusicapi/blob/7ae8f3f36bf75d2b98e404a741833ed01b385843/ytmusicapi/mixins/explore.py#L95-L245)
7. [ytmusicapi `get_charts` 源码](https://github.com/sigma67/ytmusicapi/blob/7ae8f3f36bf75d2b98e404a741833ed01b385843/ytmusicapi/mixins/charts.py#L60-L110)
8. [ytmusicapi 鉴权文档：Browser authentication](https://github.com/sigma67/ytmusicapi/blob/7ae8f3f36bf75d2b98e404a741833ed01b385843/docs/source/setup/browser.rst)
9. [ytmusicapi 鉴权文档：OAuth authentication](https://github.com/sigma67/ytmusicapi/blob/7ae8f3f36bf75d2b98e404a741833ed01b385843/docs/source/setup/oauth.rst)
10. [issue #352：历史约 200 条、无分页](https://github.com/sigma67/ytmusicapi/issues/352)
11. [issue #245：watch history 关闭时历史接口报错](https://github.com/sigma67/ytmusicapi/issues/245)
12. [issue #14：历史没有精确时间戳](https://github.com/sigma67/ytmusicapi/issues/14)
13. [issue #813：OAuth 400，维护者建议 browser auth](https://github.com/sigma67/ytmusicapi/issues/813)
14. [ytmusicapi 0.24.0 release notes](https://github.com/sigma67/ytmusicapi/releases/tag/0.24.0)

### 8.3 yt-dlp（非官方项目）

1. [yt-dlp README](https://github.com/yt-dlp/yt-dlp)
2. [yt-dlp 支持列表支持项](https://github.com/yt-dlp/yt-dlp/blob/526601c4a3910b18638c9def33cb677dfa901317/supportedsites.md)
3. [yt-dlp `_redirect.py`：YoutubeHistoryIE / YoutubeRecommendedIE](https://github.com/yt-dlp/yt-dlp/blob/526601c4a3910b18638c9def33cb677dfa901317/yt_dlp/extractor/youtube/_redirect.py#L90-L177)
4. [yt-dlp `_tab.py`：feed / mix / 首页处理](https://github.com/yt-dlp/yt-dlp/blob/526601c4a3910b18638c9def33cb677dfa901317/yt_dlp/extractor/youtube/_tab.py)
5. [yt-dlp README：`--cookies-from-browser`](https://github.com/yt-dlp/yt-dlp/blob/526601c4a3910b18638c9def33cb677dfa901317/README.md#L726)
6. [yt-dlp README：YouTube 功能与 Feeds](https://github.com/yt-dlp/yt-dlp/blob/526601c4a3910b18638c9def33cb677dfa901317/README.md#L2284)

### 8.4 本仓库内可复用的现有实现（只读参考）

- [ytm/browse.go](../../ytm/browse.go)
- [ytm/sapisid.go](../../ytm/sapisid.go)
- [ytm/config.go](../../ytm/config.go)
- [ytm/ytm.go](../../ytm/ytm.go)
- [ytm/sync.go](../../ytm/sync.go)
- [model/track.go](../../model/track.go)

---

## 9. 附：待验证事项清单

以下内容在本次调研中没有足够一手证据，落地前应以真实账号和真实响应验证：

1. YTM 历史页显示的条目与 YouTube watch history 的精确包含关系（官方只明确共享开关、跨服务统计和错误提示）。
2. `get_history` 的实际上限是否仍为约 200 条；是否会因账号/地区/客户端变化。
3. `get_song_related` 匿名请求是否稳定可用、是否返回完整分区。
4. `get_watch_playlist` 匿名种子队列与登录后个性化队列的差异；哪些内容必须有登录。
5. `FEmusic_home` 在匿名与登录状态下的分区差异；X-Goog-Visitor-Id 是否为必要 header。
6. YouTube Music `RDAMVM...` 电台是否能通过 yt-dlp 的通用 Mix 提取逻辑稳定获取。
7. 首页、相关推荐、电台响应中 Shorts / 直播 / 不可播放条目的实际出现情况与过滤规则。
8. ytmusicapi 未来是否修复 OAuth 路径；当前维护者推荐 browser auth。
9. 高频调用 InnerTube 的实际限流阈值与账号风控表现（没有公开文档）。

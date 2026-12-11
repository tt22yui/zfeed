# zfeed · 竹简 — 实施方案

> 状态：**方案阶段，尚未动工**
> 一句话：竹简 · 一个极简的自托管 RSS 阅读器
> 定位（2026-12-09 定）：**只跑在局域网，不做登录**。在 Gist 上做减法，唯一加法是**每源文章缓存上限**。

---

## 0. 命名与标识（已定）

| 项 | 值 |
| --- | --- |
| 项目代号 | `zfeed` |
| 中文名 | 竹简 |
| 一句话介绍 | 竹简 · 一个极简的自托管 RSS 阅读器 |
| 镜像 | `ghcr.io/<owner>/zfeed` |
| 容器名 | `zfeed` |
| 默认端口 | `9080`（避开 8080 常见冲突） |
| 数据卷 | `./data` → `/data` |
| 数据库文件 | `/data/zfeed.db`（SQLite，WAL 模式） |
| 环境变量前缀 | `ZFEED_` |
| 许可证 | **Apache-2.0**（见 `LICENSE`；含专利授权条款，比 MIT 多一层保护） |
| 仓库 | `https://github.com/tt22yui/zfeed` |

---

## 0.5 技术栈与依赖（已定）

| 用途 | 选型 | 理由 |
| --- | --- | --- |
| 语言 / 运行时 | **Go**（纯 Go，无 cgo） | 单二进制、交叉编译简单、静态镜像易压 <40MB |
| HTTP | **stdlib `net/http`** | Go 1.22+ 自带 method+path 路由，零依赖 |
| 数据库 | **`modernc.org/sqlite`** + `database/sql` | 纯 Go，交叉编译 amd64/arm64 零成本 |
| Feed 解析 | **`github.com/mmcdole/gofeed`** | 一个库覆盖 RSS 2.0 / Atom / JSON Feed |
| 正文提取 | **`github.com/go-shiori/go-readability`** | Shiori 在用，成熟 |
| HTML 清洗 | **`github.com/microcosm-cc/bluemonday`** | 事实标准白名单 |
| 前端 | **Go `html/template` + 原生 JS** | 无 node、无构建链；首屏服务端渲染 |
| 图标 | 手写内联 SVG（1.5px 线性） | 不引图标库 |

**约束**：直接依赖控制在 5 个以内。**不引入任何 node/npm 构建阶段**。

---

## 1. 定位与边界

**给谁用**：一个人，自建、自用、**只在局域网内访问**，Docker 一条命令跑起来。

**参考对象**：Gist（`9bingyin/Gist`）只参考**信息架构**（三栏 + 未读计数 + 全文阅读），
不参考其代码、组件结构、图标、文案与截图。视觉上必须做出可辨识的差异（见 §3）。

**明确不做**（写在这里是为了防止范围膨胀，动工后任何一条想加回来都要先改这份文档）：

- AI 摘要 / 翻译（**判断标准：任何需要调外部模型或 API key 的能力，一律不做**）
- 登录、账号、密码、session、首次设置引导（**只有局域网访问，不设认证**）
- 多用户、注册、权限
- 对外公开 API、API Token
- **全文搜索 / FTS**（轻量阅读器，查旧文请回原站搜）
- 多语言（只做简体中文）
- article / picture / notification 内容类型分类
- 离线缓存、Service Worker、**PWA 安装**（PWA 需要 secure context，局域网 http 下不可用，见 §9）
- Swagger、主题系统、插件
- 原生移动端 App

> **边界说明**：§2 #8「全文抓取」不是 AI，是本地 Readability 式正文提取，保留。

---

## 2. MVP 功能与验收标准

| # | 功能 | 验收标准 |
| --- | --- | --- |
| 1 | 添加订阅源 | 粘贴站点首页 URL，能自动发现 feed 地址（HTML 中 `link rel=alternate`，页面里没有该 link 时按 `a[href]` 与 `/feed`、`/rss.xml` 等常见路径探测，每个候选都要真抓一次并按内容验证；`a[href]` 先按 `<base>` / 页面目录绝对化，`href="feed"` 这类相对写法也认，路径含 `/comments/` 的评论 feed 跳过）；粘贴 feed 直链也能识别；重复添加给出明确提示；**添加成功后立即抓一次** |
| 2 | 源管理 | 改标题、改分组、改缓存上限、删除（连带删文章）；源列表显示 favicon 与未读数 |
| 3 | 分组 | 单层文件夹，可增删改名、调整顺序；文章可按分组过滤 |
| 4 | 定时抓取 | 每源独立刷新间隔（默认 30 分钟，最小 5 分钟）；全局并发上限；失败按指数退避（5m→10m→30m→2h 封顶）；单源连续失败 10 次标记异常并在 UI 显示 |
| 5 | 条件请求 | 带 `If-None-Match` / `If-Modified-Since`；返回 304 时不解析、不入库 |
| 6 | 文章列表 | 按发布时间倒序；未读加粗；显示来源、时间、可选缩略图（16:9）；游标式「加载更多」（不做页码）；列表项由服务端渲染成 HTML 片段 |
| 7 | 阅读 | 三栏下右侧渲染清洗后的 HTML；移动端为「列表 → 详情」两屏；图片经代理加载；**无图模式（浏览器偏好，可关）**：正文图片与列表缩略图都不显示，且隐藏的图片不发起请求。<br>**「不下载」= `display:none` + ingest 注入的 `loading="lazy"` 两条叠加**：只删其中一条就退化成「藏了但仍下载」；改 `internal/ingest` 的 `rewriteHTML` 或 `internal/sanitize` 的 `loading` 白名单时必须回头看一眼这里 |
| 8 | 全文抓取 | 打开文章时自动展开（源只给摘要时本地抓取正文入库并缓存，可在设置里关掉）；失败回落摘要，工具条上的「抓取全文」按钮始终可手动重试 |
| 9 | 已读状态 | **打开文章即标已读（无开关），当前列表项保留到下次刷新**；单篇标记、按源/按组「全部已读」、左栏订阅源右键「全部已读」；未读计数实时正确 |
| 10 | 星标 | 单篇收藏 / 取消；星标视图可浏览；**星标文章永久豁免缓存裁剪** |
| 11 | **每源缓存上限** | 每源可设 `max_entries`（默认 500，范围 50–5000）；抓取入库后自动裁旧；星标豁免、未读不豁免 |
| 12 | OPML | 标准 OPML 2.0 导入（含分组）/ 导出（已实现：`GET` / `POST /api/opml`，设置页「订阅导入 / 导出」面板） |
| 13 | 响应式 | ≥900px 三栏；<900px 两屏；触屏可点区域 ≥44px |
| 14 | 部署 | 单镜像、单容器、单数据卷；`docker run` 一行可跑；`/healthz` 返回 200；amd64 + arm64 |
| 15 | **手动清理** | 设置页两个入口：清理已读（保留星标）/ 清空全部（含星标）；都先过二次确认且不可撤销；订阅源与分组不受影响；删完回收数据库空间（`incremental_vacuum`） |

> 与 Gist 的差异：#11 是 Gist 没有的。其余全是减法 —— 砍掉 AI、登录、搜索、PWA。

---

## 3. 页面结构

三个页面路由：

- `/` — 主界面（三栏）
- `/starred` — 星标视图（复用列表片段，加过滤）
- `/settings` — 抓取参数、源批量设置、OPML、外观

**没有 `/login`**，也没有首次设置引导：容器起来直接进主界面。

**三栏布局**

| 区 | 内容 |
| --- | --- |
| 左（240px） | 全部 / 未读 / 星标 → 分组树（可折叠）→ 源列表（favicon + 未读角标）；**订阅源右键 → 全部标为已读**（移动端走行尾勾按钮，不做长按）；底部入口进设置 |
| 中（380px） | 文章列表：标题两行截断、来源 + 相对时间、可选 16:9 缩略图、未读左侧色条；**列表区右键 → 刷新**（重取第一页，不改筛选、不动阅读区；空列表的空白区也认） |
| 右（自适应） | 阅读区：标题、来源、时间、正文（限宽 680px 居中）、顶部工具条（已读/星标/原文/全文抓取/删除） |

**渲染方式（定稿）**

- 首屏三栏全部由 `html/template` 服务端渲染，无 JS 白屏
- 列表「加载更多」请求 `/partials/entries`，**返回 HTML 片段**，前端 `insertAdjacentHTML('beforeend', html)` 追加
- 阅读区、左栏未读数走 `/partials/reader/:id`、`/partials/sidebar`，同样返回片段
- 理由：列表项 HTML 只在服务端模板里定义一份，不在 JS 里再写一遍

**视觉差异化（必须做，避免「一眼就是 Gist」）**

1. 左栏窄且**不画垂直分隔线**，用留白分栏
2. 层级只靠一档灰阶，不做多重边框与阴影
3. 列表去掉整行 hover 底色，只保留左侧 2px 强调色条
4. 正文标题用衬线字体，列表用无衬线，形成阅读/浏览两种节奏
5. 图标统一 1.5px 线性风格，不用彩色 emoji 或拟物图标

---

## 4. 数据模型（SQLite）

开启 `PRAGMA journal_mode=WAL`、`foreign_keys=ON`、`busy_timeout=5000`。

**建库时必须先设 `PRAGMA auto_vacuum=INCREMENTAL`**（必须在建表之前，之后改需整库 VACUUM），
否则 §5 的裁旧只是「逻辑删除」，db 文件只涨不缩。

**时间列格式（定稿）**：所有时间字段统一 **TEXT + RFC3339 秒级 UTC** 字符串。
入库前一律 `t.UTC().Truncate(time.Second).Format(time.RFC3339)`（形如 `2026-12-09T02:00:00Z`）。
排序直接靠字符串比较，格式不一致就会错序。**不额外存整数时间戳列。**

### folders

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| id | INTEGER PK | |
| name | TEXT NOT NULL | 分组名 |
| position | INTEGER NOT NULL | 排序 |

### feeds

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| id | INTEGER PK | |
| url | TEXT NOT NULL UNIQUE | feed 地址（规范化后） |
| site_url | TEXT | 站点首页 |
| title | TEXT NOT NULL | 显示名（可手改） |
| folder_id | INTEGER NULL | 所属分组，可空 |
| interval_min | INTEGER NOT NULL DEFAULT 30 | 独立刷新间隔 |
| **max_entries** | **INTEGER NOT NULL DEFAULT 500** | **缓存上限（不含星标）。范围 50–5000** |
| etag | TEXT | 条件请求 |
| last_modified | TEXT | 条件请求 |
| last_fetch_at | TEXT | UTC |
| next_fetch_at | TEXT | UTC，调度用 |
| error_count | INTEGER NOT NULL DEFAULT 0 | 连续失败次数 |
| last_error | TEXT | 最近错误（UI 展示，需脱敏） |
| icon_url | TEXT | 本地缓存路径 `/data/icons/{id}` 或远程地址 |

### entries

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| id | INTEGER PK | |
| feed_id | INTEGER NOT NULL | 外键，级联删除 |
| guid | TEXT NOT NULL | 源给的 id；缺失时用 `sha1(title+url)` 填充 |
| url | TEXT | 原文链接 |
| title | TEXT | |
| author | TEXT | |
| summary | TEXT | 源摘要（纯文本或已清洗 HTML） |
| content | TEXT | 全文（Readability 抓取结果，可空） |
| thumb_url | TEXT | 缩略图地址（来源见 §5.3，可空） |
| published_at | TEXT NOT NULL | UTC，源时间缺失时用抓取时间 |
| fetched_at | TEXT NOT NULL | UTC |
| is_read | INTEGER NOT NULL DEFAULT 0 | |
| is_starred | INTEGER NOT NULL DEFAULT 0 | |

**唯一约束**：`UNIQUE(feed_id, guid)` — 去重的唯一依据。

> **没有 `entries_fts`**，没有任何 FTS 表与触发器。搜索已明确不做。

### settings

`key TEXT PRIMARY KEY`、`value TEXT` — 存默认抓取参数、UI 偏好、可选的访问令牌。

> 不存密码 hash、不存 session secret（无登录、无签名密钥）。

### 索引

- `entries(feed_id, published_at DESC, id DESC)` — 按源列表（**同时供裁旧查询**）
- `entries(is_read, published_at DESC)` — 未读视图
- `entries(is_starred, published_at DESC)` — 星标视图
- `feeds(next_fetch_at)` — 调度扫描

### 迁移

用 `PRAGMA user_version` 做一个极简迁移器（数组 + 版本号，十几行），现在是 1。
虽然还没动工、可以直接建全量表，但这个机制现在搭成本最低，后期加字段不必手改库。

---

## 5. 抓取流水线

单次抓取一个源：

1. **条件请求**：带 ETag / Last-Modified + 超时（10s）+ 大小上限（5MB）；304 直接结束
2. **解析**：RSS 2.0 / Atom / JSON Feed 一把覆盖；非法 XML 容错（不整源失败）
3. **归一化**：时间统一转 UTC；相对链接按 feed 的 base 补全；正文与缩略图的图片地址改写为代理地址 `/api/proxy?url=<urlencoded>`
4. **清洗**：HTML 白名单（标签 + 属性），去掉 script/style/iframe/on* 事件
5. **去重入库**：`INSERT ... ON CONFLICT(feed_id, guid) DO NOTHING`；单次事务批量写
6. **裁旧**（见 §5.6）
7. **调度更新**：成功 → `error_count=0`、`next_fetch_at = now + interval`；失败 → 指数退避

**并发**：全局 worker 池（默认 4），按域名信号量限速（同域最多 1 并发），避免被站点封。

### 5.3 缩略图与 favicon（定稿）

**缩略图**（列表用，16:9，只存地址不落盘）优先级：
`<enclosure type="image/*">` → `<media:thumbnail>` → 正文第一张 `<img>` → 无。

**favicon**：抓首页 HTML 找 `<link rel="icon">` → 回落 `/favicon.ico` → 再失败用首字母色块占位。
成功则下载缓存到 `/data/icons/{feedID}`，`feeds.icon_url` 指向 `/api/icons/:id`，不每次现抓。

下载的四道硬约束（与图片代理同一套 SSRF 校验）：只走 http(s) 的 80/443、禁内网 IP、
超时 10s、大小上限 256KB。类型白名单 **只有** `image/png`、`image/x-icon`、
`image/vnd.microsoft.icon`、`image/jpeg`、`image/webp`、`image/gif`；
**`image/svg+xml` 一律拒绝** —— 同源返回 SVG 等于给自己开一个 XSS 口子（SVG 可内联脚本，
而 CSP 的 `img-src 'self'` 恰好放行它）。判定以文件头魔数为准，Content-Type 只当线索，
因为大量站点的 `.ico` 被标成 `application/octet-stream`。抓取失败静默，`icon_url` 留空。

### 5.6 裁旧规则（每源缓存上限）

抓取事务提交后，对当前源执行：

```sql
DELETE FROM entries
WHERE feed_id = ?1 AND is_starred = 0
  AND id IN (
    SELECT id FROM entries
    WHERE feed_id = ?1
    ORDER BY published_at DESC, id DESC
    LIMIT -1 OFFSET ?2   -- ?2 = feeds.max_entries
  );
```

三条硬要求：

1. **星标豁免**：`is_starred = 0` 不可省，否则用户的收藏会被删掉
2. **未读不保护**：按产品决策，未读文章同样会被裁（**这是已知取舍**，接受）
3. **排序键必须与列表页一致**：`published_at DESC, id DESC`，否则「保留最近 N 条」和用户看到的不一致

**第四条（第 3 步补）：入库前先按保留窗口过滤。**

入库前先取「当前保留窗口最旧一条的 `published_at`」当边界（`RetentionBoundary`），
只把边界及以后的文章交给 `INSERT`，严格早于边界的直接丢掉：

- **语义等价**：早于边界的文章就算插进去，也会被紧随的裁旧删掉，用户永远看不到；
  过滤只是省掉「插了又删」，可见结果完全一致。
- **为什么必须做**：裁旧是物理删除、没有 tombstone 表，源文档里那些旧文每轮都还在。
  不过滤的话每一轮轮询都会「重插 N 条 + 再裁 N 条」（WAL 涨、`incremental_vacuum` 追着跑），
  更严重的是 `inserted` 会把这 N 条报给前端，而列表页正是拿它弹「新增 N 篇」——
  一篇新的都没有，属于**用户可见的数据失真**。
- **边界规则**：只放行**严格新于**边界的条目。`published_at` **等于**边界的必须丢——
  保留窗口在边界那个时间戳上只有一个槽位（边界那一行自己占着），放行 k 条并列的，
  第 2 条起会在紧随的裁旧里被立刻删掉，源文档每轮又送来同样这几条，于是
  「插 k-1 条 + 删 k-1 条」永不收敛、`inserted` 每轮虚高、前端 toast 一直报新增而
  列表毫无变化。被丢的并列条原本也只能争那唯一一个槽位，可见结果一致。
- **304 分支也要裁旧**：源长期不变时 304 是唯一走得到的路径，不裁的话用户把上限
  调小之后可能永远等不到收敛。
- **窗口没满（行数 < `max_entries`）时不过滤**：正常站点的历史回填会一次性补几百篇旧文，
  这时过滤会误杀。
- **自愈**：用户把 `max_entries` 调大后边界自然下移，之前被丢的旧文下次抓取会重新通过
  过滤并入库，不需要任何迁移。
- **失败策略**：取边界失败时**不过滤**并继续入库——宁可多写一次，也不能漏掉新文章。

**分批删**：每批 500 行，避免单次大事务长时间锁库。无 FTS，删除就是单表操作。

**空间回收**：靠 `auto_vacuum=INCREMENTAL`，启动时与每 24h 各执行一次 `PRAGMA incremental_vacuum`。
**不做全库 `VACUUM`** —— 会整库重写，大库时卡住几秒到几十秒。

**全文抓取**（按需）：取 `entry.url` → 下载（10s 超时 / 5MB 上限 / 仅 http(s) 且禁内网 IP，
与图片代理共用同一套 SSRF 校验）→ go-readability 抽正文 → 白名单清洗（图片同样改写为
`/api/proxy` 地址，否则 CSP `img-src 'self'` 会把外链图拦掉）→ 写 `entries.content`。
同一篇结果永久缓存，不重复抓（`?refresh=1` 才重抓）；失败不写 `content`，保留源摘要可用。

> **全文抓取 ≠ AI**：整条链路都是本地字节处理（HTTP 下载 + 本地 HTML 解析 + 本地白名单过滤），
> 不调用任何外部模型、不需要 API key、不产生任何第三方请求（除了文章原站本身）。
> 这是 §1「不做 AI」边界之外唯一被保留的「看起来像智能」的能力，它不越界。

---

## 6. 路由与接口

**读接口返回 HTML 片段（`text/html`），写接口收发 JSON。** 错误返回 `{code, message}`。

### 页面

- `GET /` — 主界面（首屏三栏 SSR）
- `GET /starred` — 星标视图
- `GET /settings` — 设置页
- `GET /healthz` — 部署健康检查（无需任何校验）

### 片段（返回 HTML）

- `GET /partials/entries?feedId&folderId&unread&starred&cursor&limit` — 列表片段
- `GET /partials/reader/:id` — 阅读区片段
- `GET /partials/sidebar` — 左栏片段（**前端每 60s 轮询一次**刷新未读数，不上 SSE/WebSocket）

### 写接口（JSON）

**分组**
- `POST /api/folders`、`PATCH /api/folders/:id`、`DELETE /api/folders/:id`

**订阅源**
- `POST /api/feeds` — body 传 URL，服务端自动发现 feed，成功后立即抓一次
- `PATCH /api/feeds/:id` — 改标题 / 分组 / 间隔 / `max_entries`
- `DELETE /api/feeds/:id`
- `POST /api/feeds/:id/refresh` — 立即刷新单源
- `POST /api/refresh` — 刷新全部（异步）

**文章**
- `PATCH /api/entries/:id` — body `{"isRead":bool}` / `{"isStarred":bool}`（字段可缺省，缺省不改）；
  返回 `{id, feedId, isRead, isStarred, unreadCount}`，`unreadCount` 是该源剩余未读数，
  前端据此就地更新左栏角标。两个字段都不给 → 400 `empty_update`；文章不存在 → 404 `entry_not_found`
- `POST /api/entries/mark-read` — body `{feedId?, folderId?, ids?, starred?}`，批量已读。
  **范围优先级：`ids` > `feedId` > `folderId` > 全库（三者都不给 = 全部已读）**；
  `feedId` 与 `folderId` 同时给 → 400 `ambiguous_scope`（合并成并集会误标整个分组，且不可撤销）；
  `starred` 是可叠加的附加过滤。返回 `{updated:N}`，N 是**真正从 unread 变为 read 的行数**
- `POST /api/entries/:id/fetch-content` — 按需全文抓取，返回 `{content, cached}`（JSON，
  与「写接口收发 JSON」一致）；失败 502 `fetch_content_failed` 且不改 `content`；
  原文不是 http(s) → 400 `entry_url_invalid`
- `POST /api/entries/purge` — 手动清理，body `{"mode":"read"|"all"}`；其他值 → 400 `invalid_mode`；
  `read` 删「已读且未星标」（星标豁免，与裁旧同一条原则），`all` 清空全部（含星标）；
  返回 `{"deleted":N}`（真实删除行数，分批 5000 直到删空）；成功后顺带
  `PRAGMA incremental_vacuum` 回收空间（失败只记 Warn，不影响响应）；订阅源与分组不受影响

**其他**
- `GET /api/opml` — 导出（下载 XML，`Content-Disposition: attachment`）
- `POST /api/opml` — 导入（JSON，body `{"opml":"<xml…>"}`，5MB / 2000 源上限；**不同步抓取**，
  新源交给调度器）
- `GET /api/proxy?url=` — 图片代理（见下，**无签名**）
- `GET /api/icons/:feedId` — 本地 favicon

### CSRF 中间件（必须做，约 20 行）

所有写操作（POST / PATCH / DELETE）必须同时满足：
- `Content-Type: application/json`（跨站表单发不出这个类型，浏览器会强制预检）
- `Origin` 缺失或与 `Host` 同源；`Sec-Fetch-Site` 为 `same-origin` / `none`

理由：没有登录态不等于没有 CSRF —— 你浏览的外网页面仍可让浏览器向 `http://192.168.x.x:9080` 发请求删源、批量已读。

### 图片代理规则（极简版，无签名）

**为什么要它**：唯一理由是**防盗链** —— 微信、知乎、微博等站的图片校验 Referer，直连会 403 破图。
（隐私、混合内容、缓存这三条理由在本项目前提下都不成立，见 §9 说明。）

四道约束，缺一不可：
1. 只允许 `http` / `https`，只允许 80 / 443 端口
2. 解析 DNS 后校验目标 IP，**禁内网/保留地址**：`10/8`、`172.16/12`、`192.168/16`、`127/8`、`169.254/16`、`::1`、`fc00::/7`（防 SSRF）
3. 响应 content-type 必须匹配 `image/*` 白名单，大小上限 5MB，超时 10s
4. 转发时带上原站 `Referer`，`User-Agent` 用固定值

**不做**：不签名、不落盘缓存。局域网内无公网暴露，开放代理的风险不成立。

**这几条 SSRF 约束的边界**：只覆盖图片代理、favicon 抓取、全文抓取三条路径 —— 它们的共同点是**目标地址来自网页内容**，用户看不见也管不了。`feeds.url` 的抓取（含 OPML 导入进来的源）**刻意不校验私网**，因为自建 feed 常常就在局域网里（见 §9 对应条目）。不要给 feed 抓取补私网校验。

### 可选访问门槛（默认关闭）

`ZFEED_ACCESS_TOKEN`：不设 = 完全开放（默认体验）；设了 = 所有请求需带 `?token=xxx` 或 cookie 记住。
唯一用途：临时把端口开到公网、或家里有访客 Wi-Fi。**这不是登录系统** —— 无账号、无密码存储、无 session 表。

---

## 7. Docker 与部署形态

- **构建**：多阶段。Go 静态交叉编译 → `distroless/static`。**没有 node/npm 构建阶段**；模板与静态资源用 `embed` 打进二进制
- **架构**：`linux/amd64` + `linux/arm64`
- **运行**：单容器；仅暴露一个端口；`/data` 是唯一需要持久化的路径
- **配置**：`ZFEED_PORT`（默认 9080）、`ZFEED_DATA_DIR`（默认 `/data`）、`ZFEED_LOG_LEVEL`、`ZFEED_TZ`、`ZFEED_ACCESS_TOKEN`（可选）
- **密钥**：**无任何密钥/secret 文件**
- **单实例防护**：启动时对 `/data/zfeed.lock` 加 flock，防止两个容器同开一个 db 写坏
- **健康检查**：内置 `HEALTHCHECK` 打 `/healthz`；容器启动后 5s 内可用
- **启动日志**：打印 `listening on http://<本机局域网IP>:9080`，省得用户去查 IP
- **时区**：容器默认 UTC，显示层按浏览器时区转换（避免 `TZ` 依赖）

**前端标签**：不做 PWA，但保留 `<link rel="apple-touch-icon">`、`<link rel="icon">`、`<meta name="theme-color">` —— 手机端用浏览器自带「添加到主屏幕」也能有个像样的图标。

目标：用户复制一段 compose（镜像 + 端口 + 卷 + restart）即可跑，不需要读文档第二段。

---

## 8. 实施顺序

| 步骤 | 产出 | 验收 |
| --- | --- | --- |
| 1. 骨架 | Go 项目结构、Dockerfile、SQLite 初始化（`user_version` + `auto_vacuum`）、`html/template` 三栏空壳、`/healthz` | 容器能起，直接进空界面，`/healthz` 200 |
| 2. 订阅闭环 | 添加源（自动发现）+ 立即抓一次 + 列表片段 + 阅读区片段 | 粘一个真实 feed，能看到文章并阅读 |
| 3. 抓取工程化 | 调度器、条件请求、并发限速、退避、去重、**裁旧** | 挂 10 个源跑 24h，无重复、无内存增长、db 不无限膨胀 |
| 4. 阅读体验 | 已读/星标/未读计数、全部已读、滚动已读、全文抓取、图片代理、favicon | 日常使用顺手，手机能访问 |
| 5. 补齐 | OPML 导入导出、异常源提示、CSRF 中间件、缩略图 | 从别的阅读器迁入 100 个源不出错 |
| 6. 打磨发布 | 视觉差异化、双架构镜像、README、compose | `docker run` 一行起，镜像 <40MB |

每完成一步都可运行、可回滚；不允许「全部做完再联调」。

---

## 9. 风险与必踩的坑

| 风险 | 后果 | 对策 |
| --- | --- | --- |
| 正文 HTML 输出方式错 | 用 `html/template` 时若直接输出清洗结果会二次转义（显示成源码）；若绕过转义输出未清洗内容则 XSS | 清洗后转 `template.HTML` 输出，**这是全站唯一需要绕开自动转义的地方**，只许这一处 |
| 时间格式不统一 | 列表顺序错乱、新文章沉底 | 全库强制 RFC3339 秒级 UTC，单一格式化函数出口；解析失败用抓取时间兜底 |
| 无 guid 的源 | 每轮刷新重复入库，库迅速膨胀 | `UNIQUE(feed_id, guid)` + `sha1(title+url)` 兜底 |
| 抓取无超时/无大小限制 | 单个坏源拖死 worker | 10s 超时 + 5MB 上限 + 单源 panic 恢复 |
| 无认证 + CSRF | 你浏览的外网页面能替你删源、批量已读 | 写操作强制 JSON + 校验 `Origin`/`Sec-Fetch-Site` |
| 局域网暴露面 | 同一 Wi-Fi 下任何人可读你的全部订阅 | 默认认了（单人局域网）；开端口前用 `ZFEED_ACCESS_TOKEN` |
| 图片代理 SSRF | 被用来探测内网服务 | 解析后的 IP 必须在公网段；只允许 80/443；限 content-type 与大小 |
| **feed 抓取不做私网校验（已知取舍）** | 库里任何一条 `feeds.url`（含 OPML 导入进来的源）抓取时都不校验目标 IP，理论上可被用来打内网 | **刻意如此**：很多人自建的 feed 就在局域网里（NAS、树莓派、内网博客），拦私网等于禁掉一个真实场景。SSRF 约束因此只覆盖**图片代理、favicon 抓取、全文抓取**这三条「由网页内容而非用户指定」的路径；`feeds.url` 只有用户自己能写，攻击面等于「用户攻击自己」 |
| 裁旧误删 | 星标文章丢失（不可接受） | SQL 强制 `is_starred=0`，排序键与列表页一致 |
| 删行不缩文件 | db 只涨不缩，几个月后几个 G | 建库时 `auto_vacuum=INCREMENTAL` + 定期 `incremental_vacuum`，不做全库 VACUUM |
| PWA 在局域网不可用 | 白写 manifest + SW，手机装不上 | 直接不做 PWA，只留 icon / theme-color 声明 |
| 范围膨胀 | 永远做不完 | 想加功能先改 §1；AI、登录、搜索、多用户已在「不做」清单 |

---

## 10. 待决策项

1. **`ZFEED_ACCESS_TOKEN` 要不要留**：若确定这台机器永不开公网、永不加访客网络，可删掉（省一个中间件分支）；
   留着成本极低，作为保险丝。倾向**留**。

> 许可证已定 Apache-2.0（2026-12-09）；技术栈、前端形态、搜索、代理均已定稿，见 §11。

---

## 11. 变更记录

| 日期 | 变更 | 起因 |
| --- | --- | --- |
| 2026-12-09 | 砍掉全部 AI 功能；划清「全文抓取 ≠ AI」 | 在 Gist 上做减法的第 1 条 |
| 2026-12-09 | 砍掉登录/账号体系（只跑局域网），新增 CSRF 中间件；删除 `ZFEED_SECRET` | 第 2 条 |
| 2026-12-09 | 新增每源缓存上限 `feeds.max_entries`（默认 500）；**星标豁免、未读不豁免**；`auto_vacuum=INCREMENTAL` | 第 3 条，Gist 没有的能力 |
| 2026-12-09 | 砍掉 PWA 安装（secure context 限制），只保留 icon / theme-color 标签 | 局域网 http 下装不了，纯负债 |
| 2026-12-09 | **砍掉全文搜索**：删 `entries_fts`、全部 FTS 触发器、`q` 参数、modernc FTS5 那个坑 | 轻量阅读器，查旧文回原站 |
| 2026-12-09 | **前端定稿为 `html/template` + 原生 JS**，无 node 构建链；读接口返回 HTML 片段，写接口 JSON | 无复杂状态，省掉整套构建阶段 |
| 2026-12-09 | **图片代理降级为极简无签名版**：只保留防盗链作用，四道约束；连带删除 secret / `.secret` 文件 / 签名逻辑 | 局域网无公网暴露，签名属过度设计 |
| 2026-12-09 | 时间列统一 TEXT + RFC3339 秒级 UTC，不存整数时间戳 | 排序靠字符串比较，格式必须锁死 |
| 2026-12-09 | 补 §0.5 技术栈（net/http、modernc sqlite、gofeed、go-readability、bluemonday） | 库选型定稿 |
| 2026-12-09 | 许可证定为 **Apache-2.0**；仓库 `github.com/tt22yui/zfeed`；补 `LICENSE` 与 `.gitignore` | 主公指定 |
| 2026-12-09 | §5.6 补第四条：**入库前按保留窗口边界过滤旧文**（`RetentionBoundary`），窗口没满不过滤 | 第 3 步实测发现裁旧后每轮重插 N 条又删 N 条，`inserted` 虚高会让前端弹「新增 N 篇」而实际无新文，属用户可见失真 |
| 2026-12-09 | §5.6 第四条：过滤条件由 `>= boundary` 改为**严格大于**（并列时间戳只有 1 个槽位，放行会永不收敛）；304 分支也裁旧；`max_entries` 调小后 PATCH 立即裁旧；启动时补一次 `incremental_vacuum` | 第 3 步 QA 回归：边界并列场景 `inserted` 每轮虚高不收敛、调小上限后要等下一次抓取才收敛、启动不回收空闲页 |
| 2026-12-09 | §4 保留；§6 补文章写接口的 req/res 形状与 mark-read 范围优先级；§5 补全文抓取的四道边界与「全文抓取 ≠ AI」说明；§5.3 补 favicon 落盘与白名单（**拒 SVG**） | 第 4 步实现：已读/星标/全文抓取/favicon 落到接口层，写接口的返回形状与错误码需要固定下来 |
| 2026-12-10 | 版本真源改为仓库根 `VERSION` 文件（`release.yml` 校验 tag 与之一致，不一致拒绝构建）；Dockerfile 补 OCI LABEL，二进制 `-version` 与设置页页脚统一取该值 | 方案 B：只靠 tag 做真源，仓库里看不到当前版本，本地 `go build` 还会得到 `dev` |
| 2026-12-11 | §2 #1 自动发现补「页面没有 `link rel=alternate` 时按 `a[href]` 与常见路径探测，每个候选真抓一次并按内容验证，上限 6 个」；#8 改为「打开文章自动展开（可在设置关闭），失败回落摘要」；#12 OPML 标注已实现；§6 的 `POST /api/opml` 定为 JSON（`{"opml":"<xml…>"}`），不再考虑 multipart | 实测少数派这类首页 HTML 里一条 feed 声明都没有，只看 link 会让用户「粘了首页却被告知没找到」；OPML 与自动展开都是 §2 里长期挂着的两项 |
| 2026-12-11 | 自动发现的 `a[href]` 候选改为**先绝对化再判形状**（`feedAnchors` 收 `base`），并跳过路径含 `/comments/` 的锚点 | QA 回归：站点 `/blog/` 页面里 `<a href="feed">` 指向 `/blog/feed` 是合法 feed，却因为拿裸 href 判形状被丢掉，直接报「没找到订阅链接」；WordPress 首页常挂一堆 `…/comments/feed`，会把 6 个候选名额占满，最后把评论 feed 当成站点 feed 入库 |
| 2026-12-11 | 已读机制改为**打开即已读**（删掉「滚到底 70% + 停留 2s」整套逻辑与开关，当前列表项保留到下次刷新）；§2 #7 补**无图模式**（浏览器偏好，CSS 隐藏 + 图片懒加载，视口外的图不下载）；新增 §2 #15 **手动清理**与 `POST /api/entries/purge`；§3 左栏补**订阅源右键 → 全部已读**、中间栏补**列表右键 → 刷新**；设置页与添加订阅弹层的输入框统一加自动填充守卫（readonly + 非语义 name） | 滚动自动已读要求「停在底部」，与「打开扫一眼就走」的真实读法对不上，还留着一个定时器状态机；无图模式给流量/资费敏感场景一个开关；清理已读是缓存上限之外唯一能把库收小的手段 |

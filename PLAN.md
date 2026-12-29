# zfeed · 竹简 — 实施方案

> 状态：**方案阶段，尚未动工**
> 一句话：竹简 · 一个极简的自托管 RSS 阅读器
> 定位（2026-12-09 定）：**只跑在局域网，不做登录**。在 Gist 上做减法，加法只有两条：**每源文章缓存上限**与**全局关键字过滤**。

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
| 标题分词 | **`github.com/go-ego/gse`**（纯 Go，自带简体词典） | 右键「屏蔽关键词」的候选词；词典 gzip 后自行 embed（约 2MB），不走 gse 默认内嵌（会把日语/繁体词典一起打进去，二进制近 50MB） |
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
>
> **边界说明之二**：§2 #16「关键字过滤」也不是 AI，是本地字符串匹配（`strings.Contains`，
> ASCII 大小写不敏感）。不调外部服务、不需要 API key、不发请求，所以不违反上面第一条。
> 之所以写在这里，是因为「过滤掉不想要的文章」听起来很像模型分类，容易被下一轮误删。

---

## 2. MVP 功能与验收标准

| # | 功能 | 验收标准 |
| --- | --- | --- |
| 1 | 添加订阅源 | **入口在设置页「添加订阅」面板**（左栏顶上那颗「+」已换成设置图标）；粘贴站点首页 URL，能自动发现 feed 地址（HTML 中 `link rel=alternate`，页面里没有该 link 时按 `a[href]` 与 `/feed`、`/rss.xml` 等常见路径探测，每个候选都要真抓一次并按内容验证；`a[href]` 先按 `<base>` / 页面目录绝对化，`href="feed"` 这类相对写法也认，路径含 `/comments/` 的评论 feed 跳过）；粘贴 feed 直链也能识别；重复添加给出明确提示；**添加成功后立即抓一次** |
| 2 | 源管理 | 改标题、改缓存上限、删除（连带删文章）；源列表显示 favicon 与未读数 |
| 4 | 定时抓取 | 每源独立刷新间隔（默认 30 分钟，三档 10/30/60）；全局并发上限；失败按指数退避（5m→10m→30m→2h 封顶）；单源连续失败 10 次标记异常并在 UI 显示 |
| 5 | 条件请求 | 带 `If-None-Match` / `If-Modified-Since`；返回 304 时不解析、不入库 |
| 6 | 文章列表 | 按发布时间倒序；未读加粗；显示来源、时间、可选缩略图（16:9）；游标式「加载更多」（不做页码）；列表项由服务端渲染成 HTML 片段 |
| 7 | 阅读 | 三栏下右侧渲染清洗后的 HTML；移动端为「列表 → 详情」两屏；图片经代理加载；**无图模式（开关存服务端 settings 表，可关）**：正文图片与列表缩略图都不显示，且隐藏的图片不发起请求。<br>**「不下载」= `display:none` + ingest 注入的 `loading="lazy"` 两条叠加**：只删其中一条就退化成「藏了但仍下载」；改 `internal/ingest` 的 `rewriteHTML` 或 `internal/sanitize` 的 `loading` 白名单时必须回头看一眼这里 |
| 8 | 全文抓取 | 打开文章时自动展开（**固定行为，无开关**：源只给摘要时本地抓取正文入库并缓存）；失败回落摘要；工具条上不设「抓取全文」按钮（2026-12-18 删除，自动抓取已是唯一入口） |
| 9 | 已读状态 | **打开文章即标已读（无开关），当前列表项保留到下次刷新**；单篇标记、按源「全部已读」（入口是左栏订阅源右键菜单）；未读计数实时正确 |
| 10 | 星标 | 单篇收藏 / 取消；星标视图可浏览；**星标文章永久豁免缓存裁剪** |
| 11 | **每源缓存上限** | 每源可设 `max_entries`，**默认 50，只开放四档 20/50/100/200，单源硬顶 200**；抓取入库后自动裁旧；星标豁免、未读不豁免 |
| 12 | OPML | 标准 OPML 2.0 导入 / 导出（已实现：`GET` / `POST /api/opml`，设置页「订阅导入 / 导出」面板）；分组已删，导入时嵌套的 outline 拍平成普通源 |
| 13 | 响应式 | ≥900px 三栏；<900px 两屏；触屏可点区域 ≥44px |
| 14 | 部署 | 单镜像、单容器、单数据卷；`docker run` 一行可跑；`/healthz` 返回 200；amd64 + arm64 |
| 15 | **手动清理** | 设置页「存储」面板只有一颗「清空」：删除**除星标外**的全部文章（已读与未读一起删），文章内的全文缓存一并删除，订阅源与 favicon 不动；按钮文案带篇数、先过二次确认且不可撤销；删完回收数据库空间（`incremental_vacuum` + WAL checkpoint） |
| 16 | **关键字过滤** | 设置页维护一份全局关键字列表；**标题或正文命中任一条，该文章在入库前就被丢弃**；已入库的旧文章不回溯删除（改规则不会让文章突然消失，要清历史内容用手动清理）。<br>**第二个入口**：文章列表某篇文章上右键 →「屏蔽关键词」→ 服务端把标题拆成候选词，勾选（可手输补词）后追加进同一份全局列表；已在该列表里的词标「已屏蔽」不可再选；确认不刷新列表、不回溯 |

> 与 Gist 的差异：#11 与 #16 是 Gist 没有的。其余全是减法 —— 砍掉 AI、登录、搜索、PWA、分组。
>
> **编号刻意不重排。** 原 #3「分组」已删除，但 4–16 的编号保持原样：代码注释与其它文档里
> 有大量 `PLAN §2 #8`、`#11` 这类交叉引用，重排会让它们全部指向错误的功能。
> 引用时以「功能名」为准，编号只是索引。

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
| 左（240px） | 全部 / 未读 / 星标 → **订阅源列表（favicon + 未读角标）**；**订阅源右键 → 全部标为已读**；底部入口进设置。<br>触屏没有右键，所以触屏上没有「按源全部已读」的入口 —— **已知取舍**：行尾那颗勾按钮是上一轮为了触屏加的，随分组一起删掉了（它挤占了 240px 里本就紧张的行宽），要恢复就得重新设计行的命中区 |
| 中（380px） | 文章列表：标题两行截断、来源 + 相对时间、可选 16:9 缩略图、相邻条目间 1px 细横线分隔、未读加粗 + 墨色（不挂竖色条）；**列表区右键 → 屏蔽关键词（仅文章行可点，空白处置灰）/ 刷新**（刷新重取第一页，不改筛选、不动阅读区；空列表的空白区也认） |
| 右（自适应） | 阅读区：标题、来源、时间、正文（限宽 680px 居中）、顶部工具条（已读/星标/原文/全文抓取/删除） |

三栏之间以 1px 竖线分隔，竖线可左右拖拽（或聚焦后用左右方向键）调整左栏 / 中栏宽度：
左栏 200–420px、中栏 260–640px、右栏始终至少保留 260px。宽度存在浏览器
`localStorage["zfeed.layout"]`，刷新后保持；双击竖线恢复默认 240 / 380。窄屏（<900px）隐藏竖线。

**渲染方式（定稿）**

- 首屏三栏全部由 `html/template` 服务端渲染，无 JS 白屏
- 列表「加载更多」请求 `/partials/entries`，**返回 HTML 片段**，前端 `insertAdjacentHTML('beforeend', html)` 追加
- 阅读区、左栏未读数走 `/partials/reader/:id`、`/partials/sidebar`，同样返回片段
- 理由：列表项 HTML 只在服务端模板里定义一份，不在 JS 里再写一遍

**视觉差异化（必须做，避免「一眼就是 Gist」）**

1. 左栏窄；三栏之间只用 1px 细竖线分隔（竖线即拖拽手柄），其余靠留白分栏
2. 层级只靠一档灰阶，不做多重边框与阴影
3. 列表去掉整行 hover 底色，也不挂左侧未读色条：相邻条目用 1px 细横线分隔，未读只靠标题加粗 + 墨色，悬停时标题转强调色（纸刊目录式，见 §11 2026-12-22）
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

### feeds

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| id | INTEGER PK | |
| url | TEXT NOT NULL UNIQUE | feed 地址（规范化后） |
| site_url | TEXT | 站点首页 |
| title | TEXT NOT NULL | 显示名（可手改） |
| interval_min | INTEGER NOT NULL DEFAULT 30 | 独立刷新间隔，三档 10/30/60（`store.NormalizeInterval` 吸附） |
| **max_entries** | **INTEGER NOT NULL DEFAULT 50** | **缓存上限（不含星标）。只有 20/50/100/200 四档，单源硬顶 200** |
| etag | TEXT | 条件请求 |
| last_modified | TEXT | 条件请求 |
| last_fetch_at | TEXT | UTC |
| next_fetch_at | TEXT | UTC，调度用 |
| error_count | INTEGER NOT NULL DEFAULT 0 | 连续失败次数 |
| last_error | TEXT | 最近错误（UI 展示，需脱敏） |
| icon_url | TEXT | 本地缓存路径 `/data/icons/{id}` 或远程地址 |

> **没有 `folders` 表，也没有 `feeds.folder_id`**。分组整块删掉（见 §11 的 2026-12-11 记录），
> 侧栏只按「全部 / 未读 / 星标」+ 平铺的订阅源列表组织。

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

`key TEXT PRIMARY KEY`、`value TEXT` — 存默认抓取参数、UI 偏好、`filter_keywords`。

`filter_keywords` 的 value 是 **JSON 字符串数组**（如 `["广告","spam"]`），空列表存 `[]`。
一条 key-value 就够：这是「一个人几十条字符串」的配置，我们从来不需要按关键字检索，
建表 + 迁移换不来任何查询能力。归一化（去空白、丢空串、按小写去重保留原大小写、保持顺序）
由 `store.NormalizeKeywords` 负责，条数与单条长度上限分别是 200 条 / 64 个 rune。

> 不存密码 hash、不存 session secret、不存访问令牌（无登录、无签名密钥、无访问限制）。

### 索引

- `entries(feed_id, published_at DESC, id DESC)` — 按源列表（**同时供裁旧查询**）
- `entries(is_read, published_at DESC)` — 未读视图
- `entries(is_starred, published_at DESC)` — 星标视图
- `feeds(next_fetch_at)` — 调度扫描

### 迁移

用 `PRAGMA user_version` 做一个极简迁移器（数组 + 版本号，十几行），**现在是 3**。

- v1 = 初始形状（含 `folders` 表与 `feeds.folder_id`，`max_entries` 默认 500）
- v2 = 删分组 + 上限收成四档：建 `feeds_new` → 搬数据（`max_entries` 按 35/75/150 三条中位线吸附到 20/50/100/200）→ `DROP TABLE feeds` → 改名 → 重建索引 → `DROP TABLE folders`
- v3 = 间隔收成三档：一条 `UPDATE feeds SET interval_min = CASE …` 把老值按 20/45 两条中位线吸附到 10/30/60，不重建表、不动 `entries`（`CASE` 的分界与 `store.NormalizeInterval` 逐字对应）

v2 有两个必须记住的细节，改它之前先读 `internal/store/schema.go` 里 `migration.before` 的注释：
`DROP TABLE feeds` 会让 `entries.feed_id` 上的 `ON DELETE CASCADE` 把用户所有文章删光，
所以 `foreign_keys` 必须在**事务外**关掉（事务内改该 PRAGMA 会被静默忽略）；
另外 SQLite 3.25+ 的 `ALTER TABLE ... RENAME` 会重写其它表里的引用并校验 schema，
必须临时打开 `legacy_alter_table`，否则改名会因为「entries 引用了已删除的 feeds」而失败。

`TestMigrateV2DropsFoldersAndSnapsMaxEntries` 用代码构造一个 v1 库（走 `migrations[0]` 的语句）
再跑迁移，常驻盯着这条路径 —— 上一轮它只是手工验证，那是没人会重跑第二遍的验证方式。

---

## 5. 抓取流水线

单次抓取一个源：

1. **条件请求**：带 ETag / Last-Modified + 超时（10s）+ 大小上限（5MB）；304 直接结束
2. **解析**：RSS 2.0 / Atom / JSON Feed 一把覆盖；非法 XML 容错（不整源失败）
3. **归一化**：时间统一转 UTC；相对链接按 feed 的 base 补全；正文与缩略图的图片地址改写为代理地址 `/api/proxy?url=<urlencoded>`
4. **清洗**：HTML 白名单（标签 + 属性），去掉 script/style/iframe/on* 事件
5. **关键字过滤**（见 §5.7）：标题或正文命中全局关键字 → 整条丢弃，不入库
6. **去重入库**：`INSERT ... ON CONFLICT(feed_id, guid) DO NOTHING`；单次事务批量写
7. **裁旧**（见 §5.6）
8. **调度更新**：成功 → `error_count=0`、`next_fetch_at = now + interval`；失败 → 指数退避

> 第 5 步必须排在第 6 步之前、且排在保留窗口过滤之前：命中关键字的条目连
> 「写进库再删」都不该走到，否则 `inserted` 会把它算进去，前端据此弹「新增 N 篇」
> 而列表里一篇都没有 —— 与 §5.6 第四条要避免的是同一类用户可见失真。

**间隔只有三档：10 / 30 / 60 分钟**（默认 30）。任何写入路径（建源、改源、OPML 导入）
都会先过 `store.NormalizeInterval` 吸附到最近的档位：分界取相邻两档的中位线向下取整，
即 `<=20→10`、`<=45→30`、`其余→60`，非正数（含未填的零值）回落到默认档 30。
档位化的理由与上限相同：「5–1440 随便填」只是一个让人反复试「填多少合适」的数字框，
三档把它变成一次点击。**迁移 v3 里那段 `CASE` 与 `NormalizeInterval` 必须逐字对应**，
否则老库升级后的值与用户下一次保存得到的值会不一样。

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

**上限只有四档：20 / 50 / 100 / 200**（默认 50，单源硬顶 200）。任何写入路径
（建源、改源、OPML 导入）都会先过 `store.NormalizeMaxEntries` 吸附到最近的档位：
分界取相邻两档的中位线向下取整，即 `<=35→20`、`<=75→50`、`<=150→100`、`其余→200`，
非正数（含未填的零值）回落到默认档 50。

档位化的理由：「50–5000 随便填」只是一个让人反复试「填多少合适」的输入框，
四档把它变成一次点击。**迁移 v2 里那段 `CASE` 与 `NormalizeMaxEntries` 必须逐字对应**，
否则老库升级后的值与用户下一次保存得到的值会不一样。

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
只把**严格新于**边界的文章交给 `INSERT`，等于或早于边界的直接丢掉：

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

### 5.7 关键字过滤规则

一份**全局**列表（不是每源一份），存在 `settings.filter_keywords`。抓取时逐条比对：

- **匹配位置**：标题，或正文的**纯文本**形式（`ingest.PlainText` 去标签 + 反转义 + 折叠空白）。
  只比文本不比 HTML 源码 —— 拿源码匹配会被 `<a href>` 里的字母误伤，也会漏掉被标签拆开的关键字。
- **大小写**：ASCII 大小写不敏感（两边都过 `strings.ToLower`，中文与全角字符不受影响）。
- **空关键字绝不生效**：空串是「匹配任意内容」的恒真条件，一条就能丢光所有文章。
  `NormalizeKeywords` 会滤掉，`MatchKeywords` 与 `syncjob.matchedKeyword` 还各兜一层 ——
  这条规则的代价是丢文章，值得两道锁。
- **不回溯**：只拦**新入库**的文章。用户改了关键字之后，已经在库里的文章不会突然消失
  （那会让人以为「库坏了」）；要清历史内容请用手动清理（§2 #15）。
- **按需全文抓取不二次过滤**：那时文章已入库、用户已经点开在读它了，再拦一次等于「点开就消失」。
- **读配置失败 → 不过滤**：只 Warn 一笔并整轮放行。反过来（失败就全丢）会在磁盘瞬时抖动时
  静默吞掉新文章，而用户完全无法察觉。`TestDropFilteredIgnoresConfigError` 盯着这条。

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

- `GET /partials/entries?feedId&unread&starred&cursor&limit` — 列表片段
- `GET /partials/reader/:id` — 阅读区片段
- `GET /partials/sidebar` — 左栏片段（**前端每 60s 轮询一次**刷新未读数，不上 SSE/WebSocket）

### 写接口（JSON）

**订阅源**
- `POST /api/feeds` — body 传 URL，服务端自动发现 feed，成功后立即抓一次
- `PATCH /api/feeds/:id` — 改标题 / 间隔 / `max_entries`（两者都会被吸附到合法档位）
- `DELETE /api/feeds/:id`
- `POST /api/feeds/:id/refresh` — 立即刷新单源
- `POST /api/refresh` — 刷新全部（异步）

**文章**
- `PATCH /api/entries/:id` — body `{"isRead":bool}` / `{"isStarred":bool}`（字段可缺省，缺省不改）；
  返回 `{id, feedId, isRead, isStarred, unreadCount}`，`unreadCount` 是该源剩余未读数，
  前端据此就地更新左栏角标。两个字段都不给 → 400 `empty_update`；文章不存在 → 404 `entry_not_found`
- `POST /api/entries/mark-read` — body `{feedId?, ids?, starred?}`，批量已读。
  **范围优先级：`ids` > `feedId` > 全库（都不给 = 全部已读）**；
  显式给的 `feedId` 必须是正整数（0 或负数 → 400 `invalid_id`，否则会退化成全库已读，破坏性极强）；
  `starred` 是可叠加的附加过滤。返回 `{updated:N}`，N 是**真正从 unread 变为 read 的行数**
- `GET /api/entries/:id/keywords` — 把标题拆成候选屏蔽词，返回
  `{entryId, title, tokens:[...]}`（只读，给右键「屏蔽关键词」对话框；`tokens` 为空也是 `[]`
  不是 `null`；id 不合法 400 `invalid_id`、文章不存在 404 `entry_not_found`）；
  分词在服务端做（`internal/segment`），不信任前端传来的标题
- `POST /api/entries/:id/fetch-content` — 按需全文抓取，返回 `{content, cached}`（JSON，
  与「写接口收发 JSON」一致）；失败 502 `fetch_content_failed` 且不改 `content`；
  原文不是 http(s) → 400 `entry_url_invalid`
- `POST /api/entries/purge` — 手动清空，body `{"mode":"unstarred"}`；其他值（含合并前的
  `read` / `all`）一律 400 `invalid_mode`；删**除星标外**的全部文章（已读与未读都删），
  **星标豁免**（与裁旧同一条原则，收藏是用户唯一的显式表态）；
  返回 `{"deleted":N}`（真实删除行数，分批 5000 直到删空）；成功后顺带
  `PRAGMA incremental_vacuum` 回收空间并 `wal_checkpoint(TRUNCATE)`（失败只记 Warn，
  不影响响应）；订阅源与 favicon 不受影响

**设置**
- `GET /api/settings/keywords` — 读取全局关键字列表，返回 `{"keywords":[...]}`（没有时是 `[]`）；
  给首页右键「屏蔽关键词」对话框用（标记已屏蔽 + 合并后全量提交），设置页首屏仍由模板直出
- `POST /api/settings/keywords` — 保存全局关键字列表，body `{"keywords":[...]}`，
  返回 `{"keywords":[...]}`。**响应里是归一化之后的真值，前端必须以它为准重渲染标签**
  （用户可能粘进带空行/重复项的一段文本，归一化结果与他输入的不一样，不回显就会出现
  「保存成功」与「框里还是原文」同时成立）。单条 > 64 个 rune → 400 `keyword_too_long`；
  归一化后 > 200 条 → 400 `too_many_keywords`；空数组 = 清空规则。
  越界一律 400、不静默截断（截断会让用户以为规则都存上了，而实际过滤行为少了一半）。
- `GET /api/settings/no-images` — 读取无图模式开关，返回 `{"noImages":bool}`（默认 `false`）；
  给前端从 bfcache 恢复页面时对真值用，首屏仍由模板直接渲染 `<html class="no-images">`
- `POST /api/settings/no-images` — 保存无图模式开关，body `{"noImages":bool}`，响应 `{"noImages":bool}`。
  缺字段 / 非法 JSON → 400 `invalid_body`（不许把空请求静默当作关闭）；存库口径：开写一行
  `settings(key='no_images', value='on')`，关则删行（缺失 = 默认关）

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

### 访问控制：没有

**没有任何访问门槛**。不设令牌、不做 cookie、不校验 `?token=`。

唯一一道防线是 CSRF 中间件（见上）：它挡的是「你浏览的外网页面替你发请求」，
不是「同 Wi-Fi 下的别人来读」——后者明确接受（见 §9 风险表）。

> 上一版这里有一节「可选访问门槛」，用 `ZFEED_ACCESS_TOKEN` 当保险丝。已整块删除：
> 产品决策是「只做轻量化」，一个默认关闭、只在临时开端口时才有用的开关，
> 换来的是一个中间件分支、一条配置项、一类「为什么我打开是 401」的困惑。
> 真要对外暴露，请在前面挡一层反向代理做认证与 TLS。

---

## 7. Docker 与部署形态

- **构建**：多阶段。Go 静态交叉编译 → `distroless/static`。**没有 node/npm 构建阶段**；模板与静态资源用 `embed` 打进二进制
- **架构**：`linux/amd64` + `linux/arm64`
- **运行**：单容器；仅暴露一个端口；`/data` 是唯一需要持久化的路径
- **配置**：`ZFEED_PORT`（默认 9080）、`ZFEED_DATA_DIR`（默认 `/data`）、`ZFEED_LOG_LEVEL`、`ZFEED_TZ`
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
| 局域网暴露面 | 同一 Wi-Fi 下任何人可读你的全部订阅 | **接受**：只跑在局域网、只有一个用户，不再提供令牌保险丝（删了 `ZFEED_ACCESS_TOKEN`）。要对外暴露就在前面挡一层反向代理做认证与 TLS |
| 图片代理 SSRF | 被用来探测内网服务 | 解析后的 IP 必须在公网段；只允许 80/443；限 content-type 与大小 |
| **feed 抓取不做私网校验（已知取舍）** | 库里任何一条 `feeds.url`（含 OPML 导入进来的源）抓取时都不校验目标 IP，理论上可被用来打内网 | **刻意如此**：很多人自建的 feed 就在局域网里（NAS、树莓派、内网博客），拦私网等于禁掉一个真实场景。SSRF 约束因此只覆盖**图片代理、favicon 抓取、全文抓取**这三条「由网页内容而非用户指定」的路径；`feeds.url` 只有用户自己能写，攻击面等于「用户攻击自己」 |
| 裁旧误删 | 星标文章丢失（不可接受） | SQL 强制 `is_starred=0`，排序键与列表页一致 |
| 删行不缩文件 | db 只涨不缩，几个月后几个 G | 建库时 `auto_vacuum=INCREMENTAL` + 定期 `incremental_vacuum`，不做全库 VACUUM |
| PWA 在局域网不可用 | 白写 manifest + SW，手机装不上 | 直接不做 PWA，只留 icon / theme-color 声明 |
| 范围膨胀 | 永远做不完 | 想加功能先改 §1；AI、登录、搜索、多用户已在「不做」清单 |

---

## 10. 待决策项

（暂无。原「`ZFEED_ACCESS_TOKEN` 要不要留」已决：**删**，见 §11 的 2026-12-11 记录。）

> 许可证已定 Apache-2.0（2026-12-09）；技术栈、前端形态、搜索、代理、访问控制均已定稿，见 §11。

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
| 2026-12-11 | **本轮六件事**：① **分组整块删除**（`folders` 表、`feeds.folder_id`、5 个接口、侧栏分组树、mark-read 的 `folderId` 参数与 `ambiguous_scope` 全删，迁移 v2）；② **访问令牌整块删除**（`ZFEED_ACCESS_TOKEN`、tokenGate 中间件、cookie、`?token=`）；③ **上限收成四档** `20/50/100/200`（默认 50，硬顶 200，迁移时按 35/75/150 吸附）；④ **新增全局关键字过滤**（§2 #16、§5.7、`POST /api/settings/keywords`）；⑤ 设置页按钮统一为「实心主 + 幽灵次」两级；⑥ 新增品牌图标（双竹叶，`favicon.svg` + 侧栏内联 SVG） | **只做轻量化，减少负担**：分组带来的表/外键/接口/侧栏树/模板分支，与它实际提供的组织能力不成比例（一个人几十个源，平铺一眼看得完）；访问令牌是默认关闭的开关，却要维护一个中间件分支和一条「我为什么打不开」的困惑；上限的自由输入框只会让人反复试「填多少」；关键字过滤补上了「不想看某类内容」这个真实需求，且是纯本地字符串匹配（不属于 §1 排除的 AI） |
| 2026-12-14 | **本轮两处改动**：① 阅读区工具条新增**图片开关**（位于「抓取全文」之后、「原文」之前）：默认行为跟随设置页的「无图模式」(`localStorage.zfeed.noImages`)，点一下只改当前这一篇 —— 临时覆盖，不写 localStorage、不写库，换文章即复位；落地是 `.article.images-force-show / .images-force-hide` + `app.css` 两条带 `!important` 的覆盖规则，只作用于正文图片、不影响列表缩略图。② 设置页**手动清理合并成一颗「清空」**：删除**除星标外**的全部文章（含已读与未读）与 `entries.content` 全文缓存，订阅源与 favicon 不动；`PurgeScope` 收成单一的 `PurgeUnstarred`（`is_starred = 0`），`POST /api/entries/purge` 的 mode 只接受 `unstarred`，旧的「清理已读 / 清空全部」两个入口与 `PurgeRead` / `PurgeAll` 两个 scope 全删 | 无图模式是全局的浏览器偏好，但「这一篇我想看图」是很常见的临时诉求，为一篇去设置页来回切换不划算；清理的两个入口里，「清空全部」会连星标一起删（不可恢复的误操作面），而「清理已读」在小库上几乎删不掉东西 —— 保留星标、其余全清，是唯一既安全又真能把库收小的口径 |
| 2026-12-14 | **删除「打开文章时自动展开全文」开关**：设置页「阅读」面板只剩「无图模式」，`localStorage.zfeed.autoFullText` 与 `autoFullTextEnabled()` 一并删除，`armAutoFullText` 只看服务端给的 `data-auto-fulltext`；`.pref-row-next` 随之移除；§2 #8 改为「固定行为，无开关」 | 自动展开本来就是这个产品的应有行为（源只给两行摘要时不给正文等于没读到东西），留一个「关掉」的开关只会让人误点后以为是抓取坏了；判定是否该抓的依据本来就在服务端，前端多一把本地开关只是多一处可能与真值不一致的状态 |
| 2026-12-14 | **入口重排**：① 左栏 brand 行的「+ 添加订阅」换成**设置图标**（齿轮，`/settings`），原「设置」文字项从 `sidebar-foot` 移除（连同 `.sidebar-foot` 样式）；② **添加订阅搬进设置页**首个面板（`#add-feed`，输入框 + 添加，40px 对齐），走同一个 `POST /api/feeds`，成功后 `setFlash` + 整页重载，不在前端手拼表格行；③ 首页空态的「添加订阅」由按钮改成链接 `/settings#add-feed`（设置页按 hash 聚焦输入框）；④ `partials/dialog.html` 整个删除，`toast-wrap` 移到 `layout.html`；`app.js` 里的弹层开关与提交整段删除，`settings.js` 接管。§2 #1 补入口位置 | 加源是低频动作（一次装几十个源之后几乎不再用），占着一级界面的一格不划算；设置是随时会进的（改间隔、删源、导 OPML），把这一格让给它更值。弹层删掉而不是两处并存：同一件事两份 DOM + 两套提交逻辑，迟早漂 |
| 2026-12-18 | **删除工具条上的「抓取全文」按钮**：`partials/reader.html` 移除 `data-action="fetch-content"` 按钮，`app.js` 的 `fetchContent()` 收成无参的自动路径（不再改按钮状态、不再弹 toast，成功删 `data-auto-fulltext`，失败只 `console.warn`），点击分派的 `case "fetch-content"` 删除；§2 #8 同步去掉手动重试的说法；`TestQASrvReaderImagesTogglePlacementAndShape` 改为断言按钮已不存在、图片开关在「原文」之前 | 打开文章自动展开全文已是固定行为（无开关），手动按钮只是同一件事的第二个入口；它还会在「自动抓完」与「手动再点」之间维护一套多余的按钮态（disabled / is-on / 文案），删掉后状态只剩文章上的 `data-auto-fulltext` 一份 |
| 2026-12-22 | **文章列表去掉未读左侧 2px 色条**（方案 E「细横线 · 纸刊目录」）：`app.css` 删 `.item::before` 竖条与 `--accent-bar` 变量（浅/深两处、`theme_test.go` 清单同步），改为 `.item + .item` 1px `--rule` 横线分隔；`.item-hit` 改为 `13px 8px` 无圆角（对齐 `.stream-head` 的文字起点），新增 `.item:hover .item-title { color: var(--accent) }` 与标题颜色过渡；模板与 JS 零改动；§3 中栏描述与视觉差异化第 3 条同步 | 竖条起止跟着标题一行/两行伸缩，多条并排像一排高低不齐的小棍，半透明绿和纸面底色不搭；换成只靠字重 + 墨色区分未读、横线划清条目边界的更简约方案（原型对比 A 现状 / B 纯字重 / C 左圆点 / D 柔和底色 / E 细横线，主公选 E） |
| 2026-12-28 | **文章列表右键新增「屏蔽关键词」**（方案 B「词块选择」）：`layout.html` 的 `#list-ctx-menu` 在「刷新」上方加「屏蔽关键词」+ `.ctx-sep` 分隔线，空白处该项置灰（拿不到标题）；新增原生 `<dialog id="block-keyword-dialog">`：标题上下文（衬线）+ 候选词块（选中 ✓ + 强调描边；已在屏蔽词里的虚线置灰标「已屏蔽」）+ 手输补词行；确认后把「现有 + 新选」全量 `POST /api/settings/keywords`，toast 反馈、不刷新列表。新增 `GET /api/entries/:id/keywords`（`internal/segment` 用 gse 切词，保留英文原大小写，过滤单字/虚词/纯数字/标点，去重，最多 20 个）与 `GET /api/settings/keywords`（读现有词）。词典 gzip 后 `go:embed` 进 `internal/segment`（约 2MB），不走 gse 默认内嵌（含 23MB 日语词典，Linux 二进制会从 16.8MB 涨到 49.9MB，改用 `LoadDictStr` 自喂后为 19.5MB） | 在列表里看到不想看的文章时，希望能就地把标题里的词加进屏蔽词，不用去设置页手敲；原型三方案（A 原位点选 / B 词块+手输 / C 勾选列表）主公选 B，并指定引入分词库 |
| 2026-12-29 | **无图模式从 localStorage 改存服务端**：`settings` 表新增 `no_images` 键（`GetNoImages`/`SetNoImages`，开写 `"on"`、关删行）；新增 `GET/POST /api/settings/no-images`；`baseData` 读出 `.NoImages`，`layout.html` 与 `settings.html` 直接渲染 `<html class="no-images">` 与复选框 `checked`（首帧生效，不依赖 JS / 换地址访问）；`settings.js` 点击改 POST、成功才动页面状态并 toast；`theme.js` 删掉 `zfeedImages` 与 `applyNoImages`；`app.js` 的 `imagesHiddenByDefault` 改读 `<html>` class，并在 `pageshow(persisted)` 时向 `/api/settings/no-images` 对真值；§2 #7 与 §6 设置接口同步 | 原实现只存浏览器 localStorage，导致标签页/bfcache 恢复、换地址（localhost 与 IP 各一套存储）、隐私模式屏蔽存储等场景下「设置不生效」；单人自托管且多设备共用一份库，设置本来就该跟库走 |

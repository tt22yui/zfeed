# AGENTS.md

> **这是唯一的入口。** 项目知识以 `PLAN.md` 为准，本文件只放索引和最不能违反的几条铁律。
> 给所有 AI 编码工具（Claude Code / Codex / WorkBuddy / Cursor…）共用。

## 项目一句话

竹简（zfeed）：一个极简、单容器、自托管 RSS 阅读器。Go + SQLite + 嵌入式前端，
Docker 一条命令跑起来，**只服务一个人**，不做 AI、不做多用户。

## 先读哪篇

| 你要做的事 | 读这篇 |
| --- | --- |
| 了解范围、功能验收、数据模型、接口、部署形态 | [`PLAN.md`](PLAN.md) |
| 决定要不要加某个功能 | `PLAN.md` §1「明确不做」 |
| 发布 / 发版 / 定版 / 升版本号 | [`ai/skills/release.md`](ai/skills/release.md) |

## 铁律

1. **范围以 `PLAN.md` §1 为准**。想加「不做」清单里的东西（AI、登录/账号、多用户、公开 API、
   全文搜索、多语言、内容类型分类、离线缓存、PWA 安装），先让主公改文档，不许直接写代码。
2. **只参考 Gist 的信息架构，不参考它的代码与视觉资产**。不复制它的源码、组件结构、图标、
   文案、截图；三栏布局可以做，配色与排版必须自己设计（见 `PLAN.md` §3）。
3. **命名不可改**：仓库 `zfeed`、二进制 `zfeed`、数据文件 `zfeed.db`、环境变量前缀 `ZFEED_`、
   容器名 `zfeed`、默认端口 `9080`。改名会波及镜像与文档。
4. **单容器、单数据卷**是硬约束。除 `/data` 外不持久化任何东西；不引入需要另起服务的依赖
   （Postgres / Redis / 外部队列一律不要）。
5. **抓取必须有边界**：每个请求都要有超时和响应大小上限，单源失败不许拖垮 worker，
   连续失败走退避。不许写出「无超时 + 无上限」的下载逻辑。
6. **渲染前必须清洗**：源里的 HTML 一律服务端白名单过滤，前端不许直接注入未清洗内容。
7. **时间统一 UTC 存**，展示层才做时区转换；去重靠 `UNIQUE(feed_id, guid)`，无 guid 时用
   `sha1(title + url)` 兜底。
8. **每步都能跑**：按 `PLAN.md` §8 顺序推进，每完成一步都要能 `docker run` 起来验证，
   不允许「全部写完再联调」。
9. **发布 = 定版，不是打包/上传/推送**：版本真源是仓库根的 `VERSION` 文件（形如 `0.1.0`，
   不带 `v`）；定版 = 改 `VERSION` → 单独提交 → 打 annotated tag `vX.Y.Z`。tag 与 `VERSION`
   必须一致，`release.yml` 会校验，不一致直接失败。先过隐私检查与 `go test`。
   用户没说「推送」就不推；推 tag 会触发发版流水线。详见 `ai/skills/release.md`。

## 改数据库结构前必读

迁移代码在 `internal/store/schema.go`，一个版本一条，按 `PRAGMA user_version` 顺序执行。

**`DROP TABLE feeds` 会删掉用户所有文章。** `entries.feed_id` 上带着 `ON DELETE CASCADE`，
外键一旦真的开着，删父表就顺手把 entries 清空 —— 而这是不可恢复的。所以：

- `PRAGMA foreign_keys = OFF` 必须放在**事务之外**（`migration.before`）。放在 `BEGIN` 之后
  会被 SQLite **静默忽略**：不报错、不生效，看起来一切正常，直到数据没了；
- SQLite 3.25+ 的 `ALTER TABLE ... RENAME` 会重写其它表里的引用并校验整份 schema，
  删表后改名必须临时打开 `PRAGMA legacy_alter_table = ON`，否则报
  「error in table entries after rename」；
- 事务提交后必须把两个开关都恢复（`foreign_keys = ON`），否则后续所有删除都会留下孤儿行；
- 新增迁移时补一条测试：造老版本库 → `Open` → 断言版本号、表/列形状、**行数一条不少**、
  `PRAGMA foreign_key_check` 为空。`TestMigrateV2DropsFoldersAndSnapsMaxEntries` 是范本。

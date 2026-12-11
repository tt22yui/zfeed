# 竹简 zfeed

**简体中文** | [English](README.en.md)

一个极简、单容器、自托管的 RSS 阅读器。只服务一个人。

## 它是什么 / 不是什么

一个人用，跑在局域网里，不做多用户。后端是 Go 单二进制 + SQLite，前端是服务端渲染的
HTML 加一小段原生 JS —— 没有 node，没有构建链，没有前端框架。

不做 AI 摘要，不做登录账号，不做全文搜索。这些都写在这里，是为了让你一眼判断它合不合用。

## 特性

**订阅与源管理**

- 粘站点首页就行：自动从页面里的 `<link rel="alternate">` 找到 feed；直接粘 feed 地址同样认
- 添加后当场抓一次，加完立刻能看到文章
- 每个源可以改标题、单独设刷新间隔与缓存上限，都在设置页的订阅源表格里直接改
- 删除源会连带删掉它下面的文章
- 左栏源列表显示 favicon 与未读数
- 上次抓取时间与最近一次错误在设置页的订阅源表格里

**定时抓取**

- 每个源按自己的间隔刷新，默认 30 分钟，最小 5 分钟
- 全局并发有上限，一个慢源不会拖住别的源
- 失败后按 5 分钟 → 10 分钟 → 30 分钟 → 2 小时退避，且不短于该源自己的刷新间隔，
  不追着一个坏源猛打
- 条件请求：带 `If-None-Match` / `If-Modified-Since`，服务端返回 304 时直接跳过，不解析也不入库

**文章列表与阅读**

- 宽屏（≥900px）三栏：导航与源列表 / 文章列表 / 正文；窄屏（<900px）拆成列表与正文两屏
- 按发布时间倒序，未读加粗
- 列表用游标式「加载更多」，不是页码
- 有缩略图的文章在列表右侧显示预览图（固定 84px 宽、16:9），同样走本站代理
- 图片统一走本站代理加载，绕过外站防盗链
- 全文抓取：单篇按需点一下按钮，抽出正文并清洗后入库缓存；抓不到就保留原始摘要

**已读**

- 单篇标记已读 / 未读
- 滚动自动已读：正文滚过 70% 且停留满 2 秒才标记，可以关掉
- 未读计数实时更新

**星标与缓存**

- 单篇收藏，独立星标视图
- 星标文章永久豁免缓存裁剪，不会被源更新顶掉
- 每源缓存上限默认 500 篇，可设 50–5000；抓取后自动裁旧（星标豁免，未读不豁免）

**外观与访问**

- 浅色 / 深色 / 跟随系统三档，默认跟随系统
- favicon 在建立订阅时抓一次并落盘，只收 png / ico / jpeg / webp / gif，SVG 明确拒收
- 可选访问令牌，设了才启用

## 快速开始

### 方式一：本地构建（现在就能跑）

```bash
git clone https://github.com/tt22yui/zfeed.git
cd zfeed
docker build --build-arg VERSION="$(cat VERSION)" -t zfeed .
docker run -d --name zfeed -p 9080:9080 -v zfeed-data:/data --restart unless-stopped zfeed
```

`--build-arg VERSION="$(cat VERSION)"` 不能省。镜像里的版本号由构建参数传入，不传的话
编进去的是 `dev`，设置页页脚就会显示 `dev`。版本真源是仓库根的 `VERSION` 文件。

### 方式二：拉现成镜像（首次发版后可用）

```bash
docker run -d --name zfeed -p 9080:9080 -v zfeed-data:/data --restart unless-stopped ghcr.io/tt22yui/zfeed:latest
```

镜像由推送 tag 触发的流水线构建并推到 `ghcr.io/tt22yui/zfeed`，所以这个地址在第一个 tag
推上去之后才可用。在那之前请用方式一。

然后浏览器打开 <http://localhost:9080>。首次是空界面，粘一个 feed 地址进去即可。

## 从源码直接跑（不用 Docker）

```bash
go build -o zfeed .
ZFEED_DATA_DIR=./data ./zfeed
```

**`ZFEED_DATA_DIR` 必须显式设置。** 默认值是 `/data`，容器里没问题，但本机直接跑会往
文件系统根目录写 —— Windows 上就是跑到盘符根目录去。

两个辅助子命令：

- `./zfeed -version` 打印版本后退出
- `./zfeed -healthcheck` 探测本机 `/healthz`，供容器 HEALTHCHECK 使用（镜像里没有 shell 和 curl）

## 配置

全部通过环境变量，不读配置文件。

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `ZFEED_PORT` | `9080` | 监听端口 |
| `ZFEED_DATA_DIR` | `/data` | 唯一需要持久化的目录 |
| `ZFEED_ACCESS_TOKEN` | 空（不启用） | 设了就要求令牌：首次访问在地址后加 `?token=…`，之后靠 cookie 免输；`/healthz` 不受限制 |
| `ZFEED_LOG_LEVEL` | `info` | 可选 `debug` / `warn` / `error` |

## 数据与备份

所有状态都在 `/data` 一个卷里：`/data/zfeed.db`（SQLite，WAL 模式）和 `/data/icons/`
（落盘的 favicon）。备份就是把这个目录拷走；换机器就是把它挂回去。

挂载方式两种都行，属主来源不一样：

- **命名卷**：`-v zfeed-data:/data`，属主随镜像走；
- **宿主目录**（bind mount，群晖 / 极空间面板里的「文件夹映射」也是这一类）：
  `-v /srv/zfeed:/data`。它会整层遮住镜像里的 `/data`，目录属主由宿主决定 ——
  通常是 root 或 NAS 管理员账号。

**0.1.3 起属主会自动修正，不需要任何手工操作。** 容器以 root 启动，在写第一个文件
之前检查 `/data` 属主，不对就递归改成 `65532:65532`，然后立刻降权到 nonroot
（uid 65532）继续跑。root 只在启动那一瞬间存在，HTTP 服务本身始终是 nonroot。

日志里出现 `open /data/zfeed.lock: permission denied` 时：

- **0.1.3 及之后**：先确认宿主目录映射是「读写」而不是「只读」—— 只读挂载没法改属主，
  这是唯一需要用户动手的情况；
- **0.1.2 及更早**：宿主目录挂载要手工 `chown -R 65532:65532 <宿主目录>`；旧镜像建的
  命名卷则 `docker volume rm zfeed-data` 后重新 `docker run` 建卷。

还有一类挂载会让自愈直接失败：NFS / SMB 这类「能写但不允许改属主」的共享目录，0.1.3 会在
启动时明确报权限不足并退出。解决办法是换成命名卷或本地目录，**不是**去加权限。同理，compose
里如果写了 `user: "1000:1000"`，进程就不是以 root 起步，自愈完全不会执行 —— 把 `user:`
删掉即可，程序会自己降权到 65532，不需要你指定用户。

宿主目录挂载遇到这个错误时**不要删数据目录**：数据库和图标只在那一份里，删了就没了，
先备份再动手。

还要提醒一句：宿主目录挂载下，程序会把这个目录**及其内容的属主真的改成 65532**（不改就写不
进去）。所以这个目录不要和别的服务共用；非共用不可的话请改用命名卷，否则会把对方的文件属主
一起改掉。

## 安全提醒

默认**没有认证**，任何人都能读写你订阅的一切。它只适合局域网 / 内网。

要暴露到不可信网络，请在前面挡一层反向代理做 TLS 与访问控制，并设置 `ZFEED_ACCESS_TOKEN`。

### Kubernetes

镜像不再固定运行用户，所以 `securityContext.runAsNonRoot: true` 现在会被 kubelet 拒掉
（`image will run as root`），需要显式给 `runAsUser: 65532` / `runAsGroup: 65532` —— 但此时
程序不是 root、**自愈不生效**，属主仍要自己保证（初始化 Job 里 chown，或用带属主设置的存储类）；
或者不写 `runAsNonRoot`，让程序按设计以 root 起步、改完属主立刻降权。NFS / SMB 挂载同理改不了
属主，请改用命名卷。docker / 群晖 / 极空间这类单机部署不受影响。

## 技术栈

| 组件 | 选型理由 |
| --- | --- |
| Go 1.27 | 单二进制、交叉编译简单，静态链接后能塞进 distroless |
| `net/http` | 只用标准库路由，不背框架 |
| `modernc.org/sqlite` | 纯 Go 实现，`CGO_ENABLED=0` 也能编出静态二进制 |
| `gofeed` | RSS / Atom / JSON Feed 一个入口解析 |
| `go-readability` | 全文抓取时抽正文 |
| `bluemonday` | 正文 HTML 走白名单清洗，源里的内容不直接注入 |
| `html/template` + 原生 JS | 服务端渲染，不引 node 构建链 |

## 状态

早期版本。订阅 → 抓取 → 阅读这条主链路已经跑通，日常自用够。

还没做：

- 分组：单层文件夹的增删改名与按组过滤（表结构里已有 `folders`，但还没有接口和界面）
- 批量已读：按源 / 按组的「全部已读」（标记接口已就绪，界面上还没有入口）
- OPML 导入 / 导出
- 异常源的醒目提示（目前设置页只有一列状态）
- `docker compose` 文件

## 许可

[Apache-2.0](LICENSE)。

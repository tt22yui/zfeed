---
name: release
description: "zfeed 的发布流程（定版）：先过隐私与构建自检，按 patch 改 VERSION，打 annotated tag vX.Y.Z，默认不推送。版本真源是仓库根的 VERSION 文件，tag 必须与它一致；推 tag 会触发发版流水线。触发场景：发布 / 发版 / 出个版本 / release / 升版本号 / bump 版本 / 定版。"
---

# zfeed · 发布（定版）

把「当前 HEAD 已经是要发的东西」变成「一个新 tag」。**只做这一件事**：
除了 `VERSION` 这一个文件，不构建、不打包、不上传、不推送、不改任何文件。

构建与投递在 `.github/workflows/release.yml`：tag 被推到远端后自动构建双架构镜像、
推 GHCR、导 `docker load` 用的 tar.gz、挂 Release。所以**本地打 tag 是安全的，
只有 push tag 才真正发版**。

---

## 本仓库的版本真源：`VERSION` 文件

| 位置 | 角色 |
| --- | --- |
| `VERSION`（仓库根） | **唯一真源**，内容形如 `0.1.0`，不带 `v`、无多余字符 |
| `main.go` | `//go:embed VERSION` 作为兜底；`-ldflags "-X main.version="` 优先 |
| `Dockerfile` | `ARG VERSION=dev` + `LABEL org.opencontainers.image.version`（tar 包靠它带版本） |
| git tag `vX.Y.Z` | 只负责触发流水线；`release.yml` 断言去掉 `v` 后与 `VERSION` 相等 |
| 设置页页脚 | `竹简 zfeed · <version>`，来源是同一个值 |

两条推论：

1. **改版本号只改 `VERSION` 一个文件。** 二进制、镜像 label、设置页页脚都从它派生，
   没有第二处要同步。
2. **tag 与 `VERSION` 不一致时流水线会红**，这不是 bug 是闸门 —— 它挡的是
   「tag 说 v0.2.0、产物里却是 0.1.0」这种事后无法凭 tag 判断的静默错版。

---

## 硬规则

1. **默认 patch +1**（`v0.2.1 → v0.2.2`）。minor / major / 具体版本号必须由用户明确说。
2. **暂存区非空就停下**，列出明细让用户决定（一起发 / 先单独提交 / 先撤掉 / 取消）。
   工作区有未提交改动或未跟踪文件 → 不阻断，但报告里点名一句：tag 只包含已提交内容。
3. **tag 必须 annotated**：`git tag -a vX.Y.Z -m "vX.Y.Z · 一句话标题"`，且指向当前 HEAD。
4. 同名 tag 已存在 → 停，**不覆盖、不加 `-f`**。
5. **默认只打 tag，不推送**。用户没说「推送 / push」就停在这里，把命令写进报告。
   说了才推，且**分支与 tag 都要推**（只推 tag 会让远端 tag 指向分支上不存在的提交）。
6. **发版前必须过隐私检查**（见下节）。出现基线之外的敏感内容 → 停下报告，不提交不推。
7. 除 `VERSION` 外不改任何文件、不补 CHANGELOG（Release 正文由 `generate-notes` 生成）。
8. **流水线只接受 `vMAJOR.MINOR.PATCH`**。`v1.2.3-rc1` 会被 `release.yml` 的校验直接拒绝
   并让 workflow 变红 —— 现在不支持预发布 tag，别打。
9. **只 `git add VERSION`**，严禁 `git add -A` —— 定版提交必须只含版本号那一个文件的改动，
   混进别的改动就再也没法从提交里看出「这一版到底改了什么」。

---

## 流程

### 0 · 预检

```bash
git status --porcelain                 # 非空 → 按硬规则 2 停下
git diff --cached --name-only          # 暂存区明细（硬规则 2 的判据）
git log --oneline -5                   # 确认当前分支与最近改动
git tag --list "v*" --sort=-v:refname | head -5   # 已有 tag，避免撞号
git log -1 --format=%ae                # 必须是 noreply 邮箱
```

- 邮箱不是 `122593022+tt22yui@users.noreply.github.com` → **停**。
  换成 QQ 邮箱发版，等于把私人邮箱永久写进公开历史。
- 不在 `main` → 提一句，不阻断。

### 1 · 定版本号

```bash
git describe --tags --abbrev=0 2>/dev/null || echo "（还没有 tag）"
```

有 tag 就 patch +1；没有 tag 从 `v0.1.0` 起。用户给了具体版本号以用户为准。

### 2 · 改版本号

只改 `VERSION` 一个文件，内容是不带 `v` 的三段式版本号：

```bash
printf '%s\n' '0.2.2' > VERSION
git diff -- VERSION            # 自检：只有一行变化
git add VERSION                # 只加这一个文件，不用 -A
git commit -m "chore(release): v0.2.2"
```

写完立刻 `cat VERSION` 看一眼，确认没有误加 `v` 前缀或空行。

### 2.5 · 构建自检

tag 一旦推上去就直接发版，本地先红一次比等 CI 五分钟便宜：

```bash
go build ./... && go vet ./... && go test ./... -count=1
```

### 3 · 打 tag

先提炼一句话标题（取上一个 tag 到 HEAD 之间最要紧的改动）：

```bash
git log --oneline $(git describe --tags --abbrev=0 2>/dev/null || git rev-list --max-parents=0 HEAD)..HEAD
git tag -a vX.Y.Z -m "vX.Y.Z · 一句话标题"
git tag --points-at HEAD          # 自检：tag 确实落在 HEAD 上
```

### 4 · 报告

短文，按这个顺序：

- 版本：`v0.2.1 → v0.2.2`（`VERSION` 已改为 `0.2.2` 并单独提交 `<sha>`）
- tag：`v0.2.2`（annotated，指向 `<sha> <subject>`）
- 本次纳入的提交：`git log --oneline <上一个 tag>..HEAD` 的清单
- 未推送状态 + 下一步命令（**只写不执行**）：

```bash
git push origin main          # 只触发 CI（gofmt / vet / test）
git push origin v0.2.2        # 触发 release 流水线：双架构镜像 + GHCR + Release 附件
```

---

## 隐私检查（硬规则 6）

只扫「这次要发布的差异」，重点看新增文件与新增行：

```bash
BASE=$(git describe --tags --abbrev=0 2>/dev/null || git rev-list --max-parents=0 HEAD)
git diff --stat "$BASE"..HEAD
git diff "$BASE"..HEAD -- '*.go' '*.js' '*.css' '*.html' '*.yml' '*.yaml' '*.md' 'Dockerfile'
```

```bash
git grep -n -I -E "[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}" -- . ':!go.sum'
git grep -n -I -E "([A-Za-z]:\\\\|/Users/|/home/|AppData)" -- .
git grep -n -I -E "\b1[3-9][0-9]{9}\b|\b[0-9]{17}[0-9Xx]\b" -- . ':!go.sum'
git grep -n -I -i -E "(secret|password|passwd|api[_-]?key|access[_-]?key|private[_-]?key)[\"' ]*[:=][\"' ]*[A-Za-z0-9/+_-]{8,}" -- .
```

**已知可放行（2026-12-10 审计基线，不是问题）**

| 命中 | 位置 | 为什么放行 |
| --- | --- | --- |
| `Copyright 2026 tiantian` | `LICENSE` | Apache-2.0 要求的版权人；用昵称是刻意的 |
| `github.com/tt22yui/zfeed` | `go.mod`、`PLAN.md`、各 `import` | 仓库地址，改要动全部 import |
| 「主公」 | `AGENTS.md`、`PLAN.md` §11 | 称呼，不含身份信息 |
| `192.168.1.10` / `TOPSECRETVALUE` / `example.com` / `cover@2x.png` / `user:pass@example.com` | 测试文件 | 假数据 |
| `9223372036854775808`（超过 int64 的常量） | `internal/server/step4_qa_test.go` | 边界测试值，不是身份证号 |
| 上面这几条 grep 命令本身 | `ai/skills/release.md` | 扫描规则写在文档里，会命中自己 |

命中**基线之外**的邮箱、手机号、身份证、本机绝对路径、token/私钥 → **停**，
列文件与行号等用户处理。

`.workbuddy/`（记忆与演示数据）、`/data/`、`*.db`、`*.exe` 已在 `.gitignore` 里。
若 `git status` 里出现它们，说明 ignore 规则被改坏了，先修规则再发版。

---

## 失败处理

| 现场 | 做法 |
| --- | --- |
| tag 已存在 | 停，让用户选换版本号或删旧 tag；确认未推送才可 `git tag -d` |
| tag 打错 commit、未推送 | `git tag -d vX.Y.Z` 后重打 |
| tag 已推送但有问题 | **不改旧 tag、不 force push**；修完发下一个 patch |
| 隐私扫描命中 | 停下报告，不提交不推 |
| 提交邮箱是 QQ 邮箱 | 停，先 `git config user.email 122593022+tt22yui@users.noreply.github.com` |
| 流水线因 tag 格式变红 | tag 不是 `vX.Y.Z`；删本地 tag 重打（推送过的另说） |
| 用户要求「顺手打包/上传」 | 说明这是流水线下一段，本地不构建 |

---

## 边界

- 不构建、不打包、不上传、不推送（用户明说才算）。
- 除 `VERSION` 外不新增或修改任何版本文件；不改 `release.yml` 的触发与标签规则。
- 不为了让版本「看起来正式」而新建 CHANGELOG。
- 不 `git add -A`、不 `--amend` 已推送的提交、不 `--force`。

---

## 为什么放在这个路径

零配置的触发按 `ai/skills/<名字>.md` 找仓库技能；放进子目录（`ai/skills/release/SKILL.md`）
就找不到，会退回通用兜底 —— 兜底读不到本仓库三条关键差异：真源是 `VERSION` 文件、
tag 必须与它一致、推 tag 才会真正发版，只会照着 `package.json` 空找。
**别再挪回子目录。**

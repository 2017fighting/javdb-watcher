# javdb-watcher v1 规格

> 本文是 wayfinder 地图 [javdb-watcher v1](https://github.com/2017fighting/javdb-watcher/issues/1) 的终点产物：把八张已闭票据的裁决装配成一份**可直接 `/to-tickets`** 的构建规格。每节标注裁决来源（票号）。领域词汇以 [`GLOSSARY.md`](../GLOSSARY.md) 为准；与 mdc-ng 那条路径的实测在 [`docs/seam.md`](seam.md)。
>
> 没有一条「上游行为」是猜的：拿不到的一律写进 §11 已知缺口。

## 1. 产品概述

把 JavDB「想看」清单与女优订阅里的番号，变成 qBittorrent 里一条已经在下的种子——然后就不管了。

```
JavDB 想看清单（轮询）／女优订阅（只追新）
  → 定源（JavDB 磁力；有磁力才问 M-Team，M-Team 优先）
  → 加种（qBittorrent：category=jav，不传 savepath，不打 tag）
  → 删清单项（恒在加种成功之后）
  ─────────────────────────────── 交出去（本项目的最后一步）
qBittorrent：下到 incomplete/，完成时自己移到 completed/av/
mdc-ng：监控 completed/av/，刮削 + 硬链接进 Jellyfin 库
```

**边界**是文件系统里的一条路径，不是一次调用：本项目**从不碰文件**，也**不知道有没有下完**。它不知道文件在哪、多大、是否完整；它只知道「我把这条种子交给了 qBittorrent」。（#8、`docs/seam.md`）

两条循环（轮询 / 追新）+ 一个 HTTP 面的 `/metrics`。没有面板、没有鉴权、没有 `/healthz`。

## 2. 常设决策

| 项 | 裁决 | 来源 |
|---|---|---|
| 语言/形态 | Go 单二进制，无前端、无内嵌资产、无模板层 | #8 #10 |
| 存储 | **Postgres only**：`pgx/v5` + `goose/v3`（内嵌，启动 Up，只前进） | #8 |
| 配置 | 单个 `config.yaml`（`-config`，默认 `/etc/javdb-watcher/config.yaml`）+ 四个 `JW_*` 环境变量 | #10 |
| 秘密 | token / DSN / qbt 密码 / M-Team key **只在 env**；yaml 里出现这些键名即拒启动 | #10 |
| 热重载 | **没有 SIGHUP**：改配置 = 改 ConfigMap + 滚动重启 | #3 |
| 日志 | slog，**JSON**（`log.format` 可切 text） | #6 |
| 指标 | `/metrics` 于 `:9108`，前缀 `jw_` | #6 |
| 鉴权 | 无。唯一 HTTP 面是 `/metrics`，不做 HTTPRoute，集群内可达 | #3 #6 |
| 副本 | **恒为 1**，`strategy: Recreate`。因此**不引入 advisory lock**：两条循环不会有两个实例 | #8 |
| 依赖 | `pgx` + `goose` + Prometheus 客户端 + `gopkg.in/yaml.v3` + 标准库；不引 web 框架、不引 ORM | #8 |
| 迁移起点 | 从 `00001` 起，不接 oh-my-mdc 的编号 | #8 |

## 3. 领域模型

**待办**（两种来源，之后的走法完全一样）：

- **清单项**：「想看」那张清单里的一项。人亲手放的，**一律放行**，不筛（#4）。
- **订阅新作**：某位女优在起追日之后发行的作品。经过**筛子**（#4）。

**版本**是一条待办的一条下载候选，主键 `infohash`。v1 一件事只下一条版本：同一部作品后来出的中字版、破解版再进清单也不下（#8）。

**版本三态**（#8）：

```
pending ──加种成功／qbt 回「已存在」──→ handed_off  (+ list_removal_pending，仅清单来源)
pending ──永久错（磁力已从上游消失、qbt 拒收）──→ failed（永不自动重试）
pending ──瞬时错──→ 仍是 pending：attempts++ · last_error · next_attempt_at = now + 退避
```

**交出去**：加种成功且清单项删除完成。此后这一件不归本项目。

**本项目不存在的概念**（写下来是为了防止有人去找它们）：下载进度、下载完成、文件、刮削、NFO、图片、硬链接、媒体库、水位线、水位线回看窗口、回灌、收下、补录、手工登记、对账、tag 换装。

## 4. 数据模型

四张表，`00001_init.sql` 一次建成（#8）。

### `task`

| 列 | 类型 | 说明 |
|---|---|---|
| `movie_id` | `text PK` | 上游作品 id（`YwrO3B` 这类 6 字符 nanoid） |
| `number` | `text NOT NULL` | 番号，出现在日志与 qbt 里 |
| `subscription_id` | `bigint NULL REFERENCES subscription(id)` | 「为什么我有这一部」；清单来源为 NULL |
| `created_at` | `timestamptz NOT NULL DEFAULT now()` | |

**不存 `list_id`**：v1 只有一张清单，id 在配置里（#10）。一张清单之外没有第二个用途（「想看中文」在 v1 不在范围内）。

### `version`

| 列 | 类型 | 说明 |
|---|---|---|
| `infohash` | `text PK` | 40 位小写 hex |
| `movie_id` | `text NOT NULL REFERENCES task(movie_id)` | |
| `source` | `text NOT NULL CHECK (source IN ('javdb_magnet','mteam_torrent'))` | 定源结果 |
| `state` | `text NOT NULL CHECK (state IN ('pending','handed_off','failed'))` | §3 三态 |
| `attempts` | `int NOT NULL DEFAULT 0` | 加种尝试次数 |
| `last_error` | `text NOT NULL DEFAULT ''` | 最近一次失败原因（给人看） |
| `next_attempt_at` | `timestamptz NULL` | 退避；`NULL` = 立刻可试 |
| `list_removal_pending` | `bool NOT NULL DEFAULT false` | 清单项待删（只有清单来源会置） |
| `list_removal_attempts` | `int NOT NULL DEFAULT 0` | 删清单项尝试次数，与加种 `attempts` 分开；退避按它算 |
| `payload` | `bytea NULL` | **只有私种有**：`.torrent` 字节。磁力形态为 NULL |
| `created_at` / `updated_at` | `timestamptz NOT NULL DEFAULT now()` | |

- **没有 `claimed_at/claimed_by`**：claim 是给「三条触发通道抢同一条版本」用的；这里每条版本只被建它的那条循环碰，单副本（#8）。
- 索引：`version(state, next_attempt_at) WHERE state='pending'`、`version(list_removal_pending) WHERE list_removal_pending`。
- `payload` **加种成功后不删**：它是「重新加种」唯一需要的材料（#8）。

### `subscription`

| 列 | 类型 | 说明 |
|---|---|---|
| `id` | `bigint identity PK` | |
| `actress_actor_id` | `text NOT NULL UNIQUE` | 女优的上游 actor id（不是名字：改名不该断订阅） |
| `note` | `text NOT NULL DEFAULT ''` | 从 yaml 抄来的展示名，只给人看 |
| `floor_date` | `date NOT NULL` | 起追日：#5 —— 这条订阅第一次跑的那一天，**取数之前**写入 |
| `enabled` | `bool NOT NULL DEFAULT true` | 从 yaml 移除 = 停用，不删行（历史要留） |
| `created_at` | `timestamptz NOT NULL DEFAULT now()` | |

`floor_date` 的日期按 **Asia/Shanghai** 算（与上游 `release_date` 的日界一致，#5）。

### `subscription_skip`

| 列 | 类型 | 说明 |
|---|---|---|
| `id` | `bigint identity PK` | |
| `subscription_id` | `bigint NOT NULL REFERENCES subscription(id)` | |
| `movie_id` / `number` | `text NOT NULL` | |
| `title` | `text NOT NULL DEFAULT ''` | 详情里的标题，供日志与 SQL 认人 |
| `release_date` | `date NULL` | |
| `reason` | `text NOT NULL CHECK (reason IN ('compilation','long_form'))` | 两条判据（#4） |
| `skipped_at` | `timestamptz NOT NULL DEFAULT now()` | |

`UNIQUE (subscription_id, movie_id)`。**永不清理**：它是「这一部我排过」的记录，也是复盘判据的唯一凭据（#4）。

### 不建的表

`task_event`（事件流就是日志）、`side_effect`（只剩一种副作用，落在 `version.list_removal_pending`）、`actor` / `task_actor`、`version_file`、`list_registry`（清单 id 在配置里）、`app_config`（节奏在配置里）。（#8）

## 5. 集成契约

### 5.1 JavDB（App 私有 API）

传输层整包搬 `oh-my-mdc/internal/appapi`（X-JD v2：8 个公共参数 + `x-jd-ts`/`x-jd-nonce`/`x-jd-sign`，设备经 `POST /api/v2/devices` 登记，**设备凭据只存内存、进程重启换一台**）。签名错 `InvalidSignature`、协议换代 `UpgradeRequired`——两者都是 `permanent`，等于改代码。（#2 #8）

| 操作 | 端点 | 要点 |
|---|---|---|
| 清单列表（**启动探测**） | `GET /api/v1/lists/simple` | **要 token**（匿名 `JWTVerificationError`，2026-12-23 实测）；按 id 匹配；配置的 `list_id` 不在返回里 → **拒启动**（#3） |
| 读清单项 | `GET /api/v1/movies/tags?filter_by=0:l:{list_id}` | 匿名可读；每项只有 `{id, number}`，**没有时间戳**（#5）；空页即止；`limit` 服务端上限 50 |
| 删清单项 | `POST /api/v1/lists/{id}/movie_actions` | 要 token；form `name=remove` + `movie_id`。⚠️ `name` 取值**必须是代码常量**：未知/缺失**默认执行 remove**（规格里的头号地雷） |
| 磁力候选 | `GET /api/v1/movies/{movie_id}/magnets` | **要 token**（匿名 `JWTVerificationError`）。返回的是 **btih-only 投影**：`hash` 恒 40 位 hex，ed2k 被上游剥掉（#2） |
| 订阅取数 | `GET /api/v1/movies/tags?filter_by=0:a:{actor_id}&sort_by=release&order_by=desc&page=N` | 匿名可读；每页 50；取 3 页（#5） |
| 作品详情 | `GET /api/v4/movies/{id}?from_rankings=false` | **要 token**（匿名 `JWTVerificationError`，2026-12-23 实测）；只要 `tags`（类別判据）与 `title`（跳过行/日志）；`from_rankings=false` 照 oh-my-mdc 的请求形状 |
| 标签词表 | `GET /api/v2/tags?type=0` | 要 token；把类别名反查成 id；进程内缓存，重启重取 |

**磁力候选的形状**（#2 实测，22 部 / 141 行，2026-12-22）：

```
{name, hash, size(MiB), cnsub, hd, files_count, created_at("YYYY-MM-DD"), pikpak_url}
```

- **判据只有一条**：`hash` 匹配 `^[0-9a-f]{40}$`。没有 `magnet:` 前缀、没有类型字段。
- **不要**用「带 `pikpak_url`」「`size==0`」「`files_count==0`」过滤——这三样在合法 btih 行上都会出现（`pikpak_url` 是同一行的第二交付链接，不是第二种候选）。
- `created_at` 曾是 `09/27/2026`，现为 `YYYY-MM-DD`；两种写法都容忍。

**语言**：`lang` **钉死 `zh-CN`**，不做配置项——类別判据按中文名匹配，可配就等于送一条「改成 ja 就永远不筛」的静默路径（#10）。

**风控纪律**：并发自帽 8；**同一实例的每个 JavDB 请求（含设备登记与重试）间隔 ≥ 1s**（`appapi.DefaultMinInterval`，main 显式设到 Client；poll 与 subscription 两条循环共用一条队列；测试构建默认关掉，`JW_JAVDB_MIN_INTERVAL` 可覆盖）；只有确认要求登录态的端点带 token（清单列表、作品详情、磁力候选、标签词表、删清单项——2026-12-23 实测 `lists/simple` 与 `/api/v4/movies/{id}` 匿名即 `JWTVerificationError`），其余读匿名（清单项、女优取数匿名可读）——这是 oh-my-mdc 的既有纪律（javdb_rss 先例，~0.85s/req）。

### 5.2 M-Team（可选）

整包搬 `oh-my-mdc/internal/mteam`（#8）。

- 鉴权 `x-api-key`；失败是 HTTP 200 + 信封 `code`。UA 必须非空且不含 `curl`。
- 搜索 `POST /api/torrent/search`（JSON，`mode=adult`）；取种两步：`POST /api/torrent/genDlToken`（form）→ `GET` 跟到 CDN 拿私有 `.torrent` → **infohash 本地算**（原始 bencode `info` 字节 SHA-1）。
- **分片规则**：每条清单项**没有磁力就不问 M-Team**；有磁力才问；M-Team 取不到（未配置 / 搜索无果 / 取种失败）→ **同轮降级** JavDB 磁力（#2 #8 与地图裁决 5）。
- 限速意识：官方建议 100/h；只在真需要时才打。

### 5.3 qBittorrent

搬 `internal/qbittorrent` 的登录与加种，删掉 tag 换装、autorun 改写、收编（#8）。

- 登录拿会话 cookie（`SID` / 5.2 起 `QBT_SID_<port>`，名字与值都原样回发）。5.2.0 实测：成功是 **HTTP 204 空 body + Set-Cookie**（老版本是 200 `Ok.`），失败仍是 200 `Fails.`。
- 加种 `POST /api/v2/torrents/add`：磁力 `urls=`；私种 multipart（`Content-Type: application/x-bittorrent`）。
- 加种响应（5.2.0 实测，2026-12-23）：成功是 **HTTP 200 + JSON** `{"added_torrent_ids":[…],"failure_count":0,"pending_count":0,"success_count":1}`（老版本是 200 `Ok.`），判成功只能看计数（`added_torrent_ids` 非空或 `success_count > 0` / `pending_count > 0`），**不能对 body 做 `fail` 子串匹配**——成功体里就含 `failure_count`（v0.1.2 因此把加种成功误记成 permanent failure）。三个计数全零 = qbt 已持有该 infohash（按「已存在 = 加种成功」）；`failure_count > 0` 才是拒绝。
- **只传 `category=jav`**：不传 `savepath`、不打 tag、不设 autoTMM。
- **落点由 qbt 里 `jav` 这个 category 的 `save_path` 决定**，本项目不读、不写、不校验它（#10）。前置条件是它等于 `/media/downloads/completed/av`，由一次性运维动作建立（已完成，`docs/seam.md` 陷阱 1）。**这是本项目明知而不防的静默风险**。
- **qbt 回「这个 infohash 已经在了」= 加种成功**：不补 category、不改 savepath、不碰别人的种子，记一条 info（#8）。
- 加种前先查 `torrents/properties`；已存在即按上一条处理。做种、删种、限速一概不碰。

## 6. 循环与状态转移

### 6.1 两条循环

| 循环 | 默认间隔 | 一轮做什么 |
|---|---|---|
| **poll** | `loop.poll`（15m） | ① 先把 `list_removal_pending` 的版本跑一遍删清单项；② 读清单全量（空页即止）；③ 每件没有版本记录的待办：查磁力 → 定源 → 先落库 → 加种 → 置待删 |
| **subscription** | `loop.subscription`（15m） | 对每条启用的订阅：定/查 `floor_date` → 取最近 3 页 → 过滤（`release_date >= floor_date`、已有 task/version 的跳过）→ 筛子 → 入队（走与 poll 同一段定源/加种） |

两条循环**各自一份预算**（`loop.max_per_round`，默认 10，#5）。

### 6.2 每轮上限：数什么

`max_per_round` 数的是**这一轮真的交出去的件数**（建了版本 → 加种成功）。无磁力、已有记录、被筛掉的都**不占名额**——否则一轮会被「没有磁力的老项」吃满，后面的永远轮不到（#5）。

清单按上游返回顺序处理（顶部的先做），不做排序。所以「首次上线全收 50 项」= 5 轮 × 15 分钟，期间没轮到的项原样留着（#5）。

### 6.3 定源

```
清单项 / 订阅新作
  → GET magnets（要 token）
     ├─ 空 → 不落任何行，下一轮重查（**不告警**）
     └─ 非空 → 候选过滤：只留 hash 匹配 ^[0-9a-f]{40}$
         → 查 M-Team（若配置且启用）：命中就用私种（source=mteam_torrent）
         → 未命中 / 未配置 / 出错 → 降级 JavDB 磁力（source=javdb_magnet）
            → 选一条：cnsub 降序 → hd 降序 → 体积降序 → created_at 降序
```

- 「磁力为空不落行」是**故意的**：清单里还在就是信号（地图裁决 11、#3）。`jw_list_items_waiting_for_magnet` 每轮末尾置数，**永不告警**（#6）。
- 选磁力的策略整包搬 `internal/pin/policy.go`（#8）。

### 6.4 加种与重试

- 顺序**先落库后加种**：版本行先以 `pending` 落库，qbt 成功才置 `handed_off`。任何中断都能下一轮接着走。
- 瞬时错（连不上 / 5xx / 超时）：`attempts++`、`last_error`、`next_attempt_at = now + backoff`（1m 起、翻倍、封顶 30m），**不限次**（#13）。
- 永久错（磁力已从上游消失、qbt 明确拒收）：`state='failed'`，一条 error 日志（每版一次），不自动重试。
- 加种成功 → `state='handed_off'`；清单来源的版本同时 `list_removal_pending = true`。

### 6.5 删清单项

- 由 **poll 循环每轮开头**执行（不再有独立的副作用循环，#8）。
- `POST /api/v1/lists/{list_id}/movie_actions`，form `name=remove`（**代码常量**）+ `movie_id`。
- 失败：退避重试，不限次；`jw_list_removals_pending` 反映积压。
- 删除成功即清标记。**删除恒在加种之后**，顺序不可颠倒。

### 6.6 停摆（#3）

| | 触发 | 表现 | 恢复 |
|---|---|---|---|
| **终态停摆** | JavDB token 失效（`JWTVerificationError`）；清单在上游消失 | 循环停、不再打上游、**进程不退**、一条 error 只打一次、`jw_paused{reason}=1` | 改 env/yaml，重启 |
| **暂态停摆** | Postgres 连不上；qbt 登录失败；一整轮详情全挂 | 本轮跳过、下一轮照探 | 自愈即恢复，靠 `jw_loop_last_success_timestamp_seconds` 自证 |

- 停摆**不落库**：重启时启动自检重新回答「token 还好吗」。
- 为什么必须有终态停摆：token 不按时间过期，但清单列表、作品详情、磁力候选、标签词表都要它。**坏 token 的默认表现是「清单照读、每件待办都像没磁力」**（清单项读取匿名可读），叠上「无磁力不告警」就是一条永久静默的死循环，而且看起来跟「今天没有新片」一模一样。

### 6.7 启动自检（#3）

```
config 解析与校验
  → JavDB：token 可用 + 清单探测（配置的 list_id 必须在返回里）
  → Postgres：有界重试 ~60s
  → 迁移（goose Up；失败不重试，直接 exit 1）
  → qBittorrent：验登录
  → 起两条循环
```

任一步失败 **exit 1**，每个坏项一条结构化日志 `{"level":"error","field":"…","reason":"…"}`，最后一条汇总 `{"invalid": N}`。顺序的理由：token 坏时不必先烧掉 DB 的等待窗口，报错也更快更准。

## 7. 配置

（#10 定 schema，#6 定三个默认值）完整 schema：

```yaml
javdb:
  list_id: k4EVE4        # 必填  ^[A-Za-z0-9_-]{1,32}$

subscriptions: []        # 可空
  # - id: EvkJ           # 必填  ^[A-Za-z0-9_-]{1,32}$，表内不得重复
  #   note: 佳苗るか      # 只给人看

qbt:
  url: http://qbittorrent.qbittorrent.svc.cluster.local:8082   # 必填，不带路径与 query
  username: ""           # 可空
  category: jav          # 默认 jav

mteam:
  enabled: true          # 仅在 JW_MTEAM_API_KEY 存在时有意义

loop:
  poll: 15m              # 默认 15m；0 = 关掉这条循环
  subscription: 15m      # 默认 15m；0 = 关
  max_per_round: 10      # 默认 10；两条循环各自一份

http:
  metrics_listen: ":9108"   # 默认 :9108

log:
  level: info               # info|debug|warn|error
  format: json              # json|text
```

| 环境变量 | 必填 | 用途 |
|---|---|---|
| `JW_JAVDB_TOKEN` | 是 | JavDB App JWT（单会话；被挤掉只能人工重导） |
| `JW_DATABASE_URL` | 是 | Postgres DSN（含密码，整个算秘密） |
| `JW_QBT_PASSWORD` | 否 | qbt 密码（`username` 在 yaml） |
| `JW_MTEAM_API_KEY` | 否 | 缺它 = M-Team 恒关（一条 warn，JavDB 磁力兜底照跑） |

**取值约束**：只拦必然错，**不 stat 文件系统**（本项目不挂 media 卷）。`qbt.url` 必须是 `http(s)://host[:port]`、不带路径；`category` `^[A-Za-z0-9 _-]{1,32}$`；两个间隔 `0` 或 `[1m,24h]`；`max_per_round` `[1,500]`；枚举项严格。**未知键（含拼错）→ 拒启动**，消息 `unknown field: qbt.savepat`。yaml 里出现 `token`/`password`/`api_key`/`database_url`/`dsn` 任一键名 → 拒启动（这些键本来就不存在，拒掉零代价）。

**不出现在配置里的东西**：`savepath`（归 qbt 的 category）、`lang`（钉死 zh-CN）、`pin_file`（选过的候选进库）、`webhook_base_url`（接缝不需要回调），以及 jellyfin / telegram / ai_translation 三整节。

## 8. 可观测性

（#6）`/metrics` 于 `:9108`，无鉴权，**没有 `/healthz`、没有 `/readyz`**：进程活着只为暴露指标与响应 SIGTERM。**k8s 探针走 TCP 9108**。

| 指标 | 类型 | 标签 |
|---|---|---|
| `jw_mteam_configured` | gauge 0/1 | — | M-Team 是否配了 key 且启用；未配时一条 warn（#3） |
| `jw_loop_last_success_timestamp_seconds` | gauge | `loop∈{poll,subscription}` |
| `jw_loop_iterations_total` | counter | `loop`, `result∈{ok,error}` |
| `jw_paused` | gauge 0/1 | `reason∈{token_invalid,list_gone}` |
| `jw_dry_run` | gauge 0/1 | — |
| `jw_upstream_requests_total` | counter | `upstream∈{javdb,mteam,qbittorrent}`, `result∈{ok,transient,permanent}` |
| `jw_add_pending_count` | gauge | — |
| `jw_add_pending_oldest_age_seconds` | gauge | — |
| `jw_handoffs_total` | counter | `loop` |
| `jw_skipped_total` | counter | `reason∈{compilation,long_form}` |
| `jw_screen_vocabulary_ok` | gauge 0/1 | — |
| `jw_list_items_waiting_for_magnet` | gauge | — |
| `jw_list_removals_pending` | gauge | — |

**三条 VMRule**（都 `warning`，落 Slack `#homelab-alerts`）：

| 规则 | 表达式 | for |
|---|---|---|
| `JavdbWatcherPaused` | `max by (reason) (jw_paused) > 0` | 5m |
| `JavdbWatcherAddFailing` | `jw_add_pending_oldest_age_seconds > 1800` | 10m |
| `JavdbWatcherLoopStalled` | `time() - jw_loop_last_success_timestamp_seconds > 2700` **and** `jw_paused == 0` | 5m |

- Stalled **必须**排除 `paused`，否则一次终态停摆报两条。
- 阈值写成 `max(30m, 2×interval)` 与 `max(3×interval, 45m)` 的部署值（15m 间隔 → `1800` / `2700`）。
- **两处一致**：PromQL 引不到配置，`interval` 是抄进规则的字面量。改间隔 = 同时改两处。
- **明确不报**：无磁力、M-Team 降级、词表读不到（后两者有指标可看）。

**日志**：JSON；固定字段 `loop` / `movie_id` / `number` / `infohash` / `source` / `category` / `attempt` / `error_code` / `dry_run`。每轮一条 info 汇总（`见 N 项 · 交出去 M 件 · 等磁力 K 件 · 筛掉 J 件`），逐件 debug；`--dry-run` 下逐件升 info。秘密永不进日志。

## 9. 部署

- 镜像 `ghcr.io/2017fighting/javdb-watcher`，`linux/amd64`，alpine 基础，非 root。发版 = 人工推 `vX.Y.Z` tag（照 javdb_rss ADR-0001：全量精度 tag、正式版另加 `latest`、发布链路自带 fmt/vet/race）。
- home-ops：新 ns，app-template HelmRelease，**无 PVC**、**无 HTTPRoute**、无 Ingress；数据库用共享 pg-cluster 的 Database CR + reflector 镜像 SOPS 密码。
- `strategy: Recreate`，副本 1。
- 容器端口 `metrics` **必须命名**（`VMPodScrape` 的 `port: metrics` 找命名 containerPort，裸端口号静默找不到目标）。
- 探针：liveness/readiness 都走 `tcpSocket: 9108`。
- `VMPodScrape`（`port: metrics`、`path: /metrics`、`interval: 30s`、`scrapeTimeout: 10s`）+ `VMRule`（§8 三条），都在应用自己的 ns 里；vmagent `selectAllByDefault`，监控侧零改动。
- 配置走 ConfigMap；四个秘密走 Secret + env。
- 不挂 media 卷：本项目不碰文件。

## 10. 上线

1. 建 `jav` category 并把 `save_path` 设成 `/media/downloads/completed/av`（**已完成**，`docs/seam.md` 陷阱 1）。
2. 确认 `docs/seam.md` 三处与现状一致（陷阱 1/2/3）。
3. 部署。启动自检会当场回答三件事：token 行不行、清单 id 认不认、qbt 连不连得上。
4. **清单会被全收**（#5）：如果清单里有几十项历史遗留，第一轮起每 15 分钟交出去 10 件，5 轮消化完。想先看一眼就 `--dry-run`（零写入，逐项打日志），但它**不是强制的**。
5. 回滚：`kubectl rollout undo`（无状态、无 PVC；库里的行留着无害——重跑是幂等的）。
6. 订阅名单是 yaml：**加人 = 改一行 + 重启**。她的 `floor_date` 是加入那天，此后永不后退（v1 没有回灌，#5）。

## 11. 已知缺口与实现期探针

| 缺口 | 影响 | 打算 |
|---|---|---|
| 候选顺序**跨小时/跨天**的稳定性未验证（#2 §8） | 上一轮选中的磁力，下一轮可能不是同一条 | 去重以 `infohash` 为键，所以**不会重复下载**；影响仅限于「同一部作品换了候选」的观感。不阻塞 |
| API 在**含 ed2k 的作品上**是否真的零 ed2k 行未验证（#2，token 中途失效） | 防御性规则是否够严 | 规则「只认 40 位 hex」已经覆盖两种结果；不阻塞 |
| **运行时如何区分「清单为空」与「清单已消失」**未验证（#3） | 终态停摆的触发判据 | v1 按「连续 3 轮读清单失败」判 `list_gone`；一次真流量复核后可收窄 |
| **category 的 `save_path` 无人看守**（#10） | 被改/被删 → 文件落别处，这边只表现为「今天没有新片」 | 明知不防。发现手段：人看 `completed/av` 有没有新东西 |
| **mdc-ng 停机期间落盘的文件永远不刮**（`docs/seam.md` 陷阱 2） | 那段时间交出去的种子不会进媒体库，而本项目不知道 | 接缝的代价。恢复手段在上游（mdc-ng 的补刮），本项目不碰文件所以也修不了 |
| VMRule 里的 `interval` 与配置是**两处手抄** | 改间隔忘改规则 → 误报或迟报 | 认了，写进 §8 的「两处一致」 |

## 12. 验收（可 `/to-tickets`）

**A. 配置与启动**

- A1 全新部署、`JW_JAVDB_TOKEN` 缺失 → exit 1，一条 `field=JW_JAVDB_TOKEN` 的 error，循环一个都不跑。
- A2 `list_id` 不在上游清单列表里 → exit 1，日志点名该 id 与「上游看到 N 张清单」。
- A3 yaml 里写 `qbt.savepath` → exit 1，`unknown field: qbt.savepath`。
- A4 四个秘密里任何一个被写进 yaml → exit 1。
- A5 Postgres 暂时不可达（60s 内恢复）→ 仍能起来；60s 内不恢复 → exit 1。
- A6 M-Team 未配 → 一条 warn、`jw_mteam_configured=0`、poll 照跑。

**B. 清单轮询**

- B1 清单项有磁力 → 先落 `pending` 版本行，再调 qbt；成功后 `state=handed_off` + `list_removal_pending=true`。
- B2 加种请求只带 `category=jav`，**不带 savepath**、不打 tag（抓请求体断言）。
- B3 清单项无磁力 → 零行落库，`jw_list_items_waiting_for_magnet` 加 1，**无告警**。
- B4 删除清单项发生在加种成功之后；删除失败退避重试且不限次；`name=remove` 是常量（有一条测试钉住它不被用户输入污染）。
- B5 `max_per_round=10` 时，一轮最多交出去 10 件；无磁力项不占名额（有一轮 50 项全无磁力的测试，断言下一轮仍然全查）。
- B6 qbt 回「已存在」→ 视为成功、不补 category、不删别人的 savepath、照常置待删。

**C. 订阅**

- C1 一条新订阅第一次跑：`floor_date` 在取数**之前**写入，且等于当天（Asia/Shanghai）。
- C2 起追日之前的作品一条都不取；已有 task 的作品不重复取数。
- C3 类別带「精选综合」或「4小时以上作品」/「16小时以上作品」→ 落 `subscription_skip`（reason=`compilation` / `long_form`），`jw_skipped_total{reason}` 加 1，不建 task。名字是词表 `?type=0` 在 lang=zh-CN 下的实测值（简化字、无空格；id 8 / 10 / 161，2026-12-23）——繁体或带空格的写法一条也对不上。
- C4 单人作品（1 位演员）**不因演员数被跳**（这是旧版的 bug，必须有一条测试钉住）。
- C5 词表读不到 → 这一轮不筛（照常收下），一条 warn，`jw_screen_vocabulary_ok=0`，**不告警**。
- C6 清单里的作品不受筛子影响（同一部作品两头都出现时，订阅那侧排掉、清单那侧照下）。

**D. 定源**

- D1 JavDB 无磁力 → **不调 M-Team**（断言零 M-Team 请求）。
- D2 JavDB 有磁力且 M-Team 命中 → 版本 `source=mteam_torrent`、`payload` 非空、加种走 multipart。
- D3 M-Team 出错 → 同轮降级 JavDB 磁力，`source=javdb_magnet`，`payload` 为 NULL。
- D4 候选里混入非 40 位 hex 的 hash（含 ed2k 形状）→ 被过滤掉，不产生版本。

**E. 停摆**

- E1 token 在运行中失效 → 循环停、进程不退、一条 error、`jw_paused{reason="token_invalid"}=1`，且 `JavdbWatcherLoopStalled` 不随之再报一条。
- E2 恢复方式只有重启；重启后 `jw_paused` 归 0。
- E3 Postgres 短暂不可达 → 本轮跳过、下一轮恢复，**不进** `jw_paused`。

**F. 可观测与干跑**

- F1 `/metrics` 在 9108 上可抓，13 个指标名齐全。
- F2 `--dry-run`：零写入——不加种、不删清单项、不写库（含 `floor_date`），`jw_dry_run=1`，逐件 info。
- F3 `jw_add_pending_oldest_age_seconds` 在一件版本首次加种失败后开始增长，成功即归 0。

**G. 发布**

- G1 `make check-local`（gofmt / vet / test -race）绿。
- G2 镜像起容器，`/metrics` 可抓、进程非 root。

## 附录：与 oh-my-mdc 的差异——每一层删掉了什么，换来了什么

（#8 的交付物之一）

| 删掉的层 | 换来了什么 |
|---|---|
| `settings` 域（六张表 + 向导 + revision 指纹 + 敏感列掩码） | 没有「yaml 与库谁是真相」的双头船。配置只有一个来源，坏配置 = 起不来 |
| `sidefx` 出箱表 + 独立循环 | 一种副作用不需要一张表和一个循环；删清单项变成版本行上一个标记，轮询顺带重试 |
| `material` 包 + `/tmp` emptyDir + ADR-0011 的重取路径 | 私种字节进库，「备份丢了回 M-Team 重取、且只认 infohash 相符」这条难测的分支整个不存在 |
| `subscription` 的水位线 / 回看窗口 / 回灌 | 固定窗口 + 去重不会丢作品，也不需要「水位线由见过还是由入队推进」这条边界 |
| 「想看中文」清单 / 中字版本追补 | 一件待办一条版本；两级模型只用来留位 |
| 刮削、NFO、图片、硬链接、媒体库刷新、通知 | 都是 mdc-ng 的事。删掉它们同时删掉了它们的每一层重试与对账 |
| 面板、向导、REST、应用层鉴权、`/healthz` | 唯一的 HTTP 面是 `/metrics`；没有界面就没有需要被保护的界面 |
| qbt tag 换装、autorun 改写、对账循环 | 接缝是一条路径而不是一次回调；收编也一并删掉（不动别人的种子） |

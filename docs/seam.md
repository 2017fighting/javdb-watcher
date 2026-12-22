# 接缝：qBittorrent ↔ mdc-ng

本项目与 mdc-ng 之间**没有调用**，只有一条路径。这份文件是那条路径的实测记录：
两边各自的真实配置、采集日期、以及怎么查的。缝那头改了，先改这里再改规格。

采集于 **2026-12-22**，集群 `home`，两个应用都在跑。

## 结论

```
qBittorrent  Session\TempPath         = /media/downloads/incomplete   (TempPathEnabled=true)
             Session\DefaultSavePath  = /media/downloads/completed
             完成时：把文件从 incomplete/ 移到 completed/（qbt 自己的动作）

本项目       加种时只传 category = jav，**不传 savepath**
             —— 落点由 qbt 里 `jav` 这个 category 的 save_path 决定，
                它被设为 /media/downloads/completed/av（2026-12-22 建好并实测）

mdc-ng       common.watch_dirs    = [ /media/downloads/completed/av ]
             common.target_folder = /media/jellyfin/jav
             common.watcher_enabled = true
             common.link_mode = 0            (硬链接)
             common.file_size_filter = 104857600   (100 MiB，小于它的文件不看)
```

所以：**本项目的最后一步是「加种 + 删清单项」，mdc-ng 的第一步是「看见 completed/av 里出现新文件」**。
两者之间不需要回调、不需要 tag、不需要对账——qbt 负责「下完才出现在那里」，mdc-ng 负责之后的一切。

## 怎么查的

```bash
# qbt 的真实设置（不是猜的）
kubectl -n qbittorrent exec deploy/qbittorrent -c app -- \
  curl -s http://127.0.0.1:8082/api/v2/app/preferences
kubectl -n qbittorrent exec deploy/qbittorrent -c app -- \
  curl -s http://127.0.0.1:8082/api/v2/torrents/categories

# mdc-ng 的真实监控配置（WebUI 写进 /config/config.json 的那份）
kubectl -n mdcng exec deploy/mdcng -c app -- cat /config/config.json
```

## 陷阱 1：落点归 qbt 的 category 管，本项目不传也不看

`GET /api/v2/torrents/categories`（2026-12-22）返回 `av -> {savePath: ""}`、
`av_pack -> {savePath: ""}`，而 `Session\DefaultSavePath` 是 `/media/downloads/completed`。
空串的 `savePath` 等于「跟默认走」，所以**光加 category 会落到 `completed/` 根目录**，
不是 mdc-ng 监控的 `completed/av/`。历史那些 av 种子落在 `completed/av/` 里，是因为当初
加种时**显式给了 savepath**。

本项目的裁决（「config.yaml 的全貌」）：**加种只传 `category=jav`，不传 `savepath`，
也不校验它的落点。** 代价写清：落点由一个本项目不读、不写、不检查的 qbt 设置决定，
谁改了它、删了它，文件就落到别处，而这边看起来只是「今天没有新片」。

因此这条接缝有一个**前置条件**，它是一次性的运维动作（票据「qbt 侧就位」，2026-12-22 **已完成**）：

```
qbt 里存在 category `jav`，且它的 save_path = /media/downloads/completed/av
```

实测（2026-12-22，建好之后）：加一条 paused 种子、只传 `category=jav`、**不传 savepath**，
`torrents/info` 回 `save_path = /media/downloads/completed/av`、`state = stoppedDL`，
且监控目录里没有留下空壳（无元数据 = 不建目录）。

## 陷阱 2：mdc-ng 不刮存量

mdc-ng 的目录监控**只对新文件的创建做出响应**，监控开启前就在目录里的文件它不碰
（上游 README 与社区文档都这么写，2026-12 复核）。由此两条推论：

1. 本项目**不需要**做任何「唤醒 mdc-ng」的动作——qbt 把文件放进 `completed/av/` 那一刻
   就是它要的信号。
2. mdc-ng 停机期间落盘的文件**永远不会被刮**。这是接缝的已知代价，不是本项目的 bug：
   它写进规格的 Known limitations，恢复手段是上游 mdc-ng 的「补刮」。本项目不碰文件，
   所以也修不了——要修就是改变这一刀的位置。

## 陷阱 3：autorun 里曾经挂着一条死链（2026-12-22 已清理）

`app/preferences` 的历史值里，`autorun_program` 是两条命令拼成的：

```
/bin/sh -c "curl '<moviepilot 的 transfer/now>' ; curl -fsS -m 10 'http://oh-my-mdc.oh-my-mdc.svc:8080/api/hooks/qbt?ih=%I'"
```

第二条指向 **`oh-my-mdc` 命名空间——那个 ns 早就没了**（oh-my-mdc 已不在生产）。
它对本项目没有用处：本项目的接缝不需要完成通知。

处置（票据「qbt 侧就位」）：**删掉第二条，moviepilot 那半句逐字保留**，现在是
`/bin/sh -c "curl '<moviepilot 的 transfer/now>'"`（196 → 120 字符，`oh-my-mdc` 零命中）。
`autorun_enabled` 与 `autorun_on_torrent_added_enabled` 未动。

**绝不**把它换成对本项目的调用——那是把「接缝是路径」改成「接缝是回调」，
而 mdc-ng 已经在看目录了。

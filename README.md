# javdb-watcher

把 JavDB「想看」清单与女优订阅里的番号，变成 qBittorrent 里一条已经在下的种子——然后就不管了。

v1 已按 [`docs/spec.md`](docs/spec.md) 实现：单二进制、Postgres、两条循环与 `/metrics`。规格里每条裁决都标了来源票，测试按 §12 的验收清单钉住行为。地图本身在 `wayfinder:map` 那张 issue 上——它是进度真相，规格是终点产物。

## 本地检查

```sh
make check-local   # gofmt + go vet + go test -race
```

测试连真实 Postgres，不 mock 数据库。默认 DSN 是 `postgres://postgres@127.0.0.1:5433/app?sslmode=disable`；要么在 5433 起一个库，要么设置 `JW_TEST_DATABASE_URL`。例如：

```sh
docker run -d --name javdb-watcher-test-pg -p 127.0.0.1:5433:5432 \
  -e POSTGRES_DB=app -e POSTGRES_USER=postgres -e POSTGRES_HOST_AUTH_METHOD=trust postgres:18-alpine
```

配置示例见 [`config.example.yaml`](config.example.yaml)；秘密只走环境变量。

## 这一刀切在哪

```
JavDB 想看清单（轮询）／女优订阅（只追新）
  → 定源（M-Team 私种优先，JavDB 磁力兜底）
  → 加种（qBittorrent：category=jav，不传 savepath，不打 tag）
  → 删清单项（恒在加种成功之后）
  ────────────────────────────── 交出去，本项目到此为止
qBittorrent：下到 incomplete/，完成时自己移到 completed/av/
mdc-ng：监控 completed/av/，刮削 + 硬链接进 Jellyfin 库
```

两半的分界是**文件系统里的一条路径**，不是一次调用：本项目从不碰文件，也不知道有没有下完。`docs/seam.md` 是这条接缝的实测记录，`GLOSSARY.md` 是本项目的词汇。

## 形态

无面板、无 HTTP 路由：`config.yaml` + 秘密走环境变量 + 结构化日志 + Prometheus `/metrics`（报警由集群的 VMRule 触发，落 Slack）。状态存 Postgres。

## 参考仓

- `/root/clone/oh-my-mdc`：同一条链的**整条**实现（poll → 定源 → 加种 → 刮削 → 硬链接 → 刷库 → 通知），51 张票据、`docs/spec.md` 473 行、17 份 ADR。已不在生产，当参考读。
- `/root/clone/javdb_rss`：已退役。上游契约实测最全的一份，女优订阅那套参数表就在这里。

## 许可

[MIT](LICENSE)
